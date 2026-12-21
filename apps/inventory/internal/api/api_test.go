package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"infrascope/inventory/internal/stock"
)

func newAPI(t *testing.T, logs io.Writer) (http.Handler, *stock.Table, *Faults) {
	t.Helper()
	table, err := stock.New(10, 5)
	if err != nil {
		t.Fatal(err)
	}
	faults := &Faults{}
	if logs == nil {
		logs = io.Discard
	}
	return NewHandler(table, faults, slog.New(slog.NewTextHandler(logs, nil))), table, faults
}

func do(h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	return rec
}

func TestReserve(t *testing.T) {
	h, table, _ := newAPI(t, nil)
	rec := do(h, http.MethodPost, "/reservations", `{"product_id": 3, "quantity": 2}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var r stock.Reservation
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || r.ProductID != 3 || r.Quantity != 2 || r.Remaining != 3 {
		t.Errorf("reservation = %+v, %v", r, err)
	}
	if left, _ := table.Available(3); left != 3 {
		t.Errorf("stock left = %d, want 3", left)
	}
}

func TestReserveErrors(t *testing.T) {
	h, _, _ := newAPI(t, nil)
	cases := []struct {
		name, body string
		want       int
	}{
		{"unknown product", `{"product_id": 99, "quantity": 1}`, http.StatusNotFound},
		{"not enough stock", `{"product_id": 1, "quantity": 6}`, http.StatusConflict},
		{"zero quantity", `{"product_id": 1, "quantity": 0}`, http.StatusBadRequest},
		{"not JSON", `nope`, http.StatusBadRequest},
		{"unknown field", `{"product_id": 1, "quantity": 1, "price": 3}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if rec := do(h, http.MethodPost, "/reservations", tc.body); rec.Code != tc.want {
				t.Errorf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
		})
	}
}

func TestFaultSwitch(t *testing.T) {
	h, _, faults := newAPI(t, nil)
	if rec := do(h, http.MethodGet, "/admin/faults", ""); !strings.Contains(rec.Body.String(), `"latency":"0s"`) {
		t.Errorf("initial faults = %s", rec.Body)
	}
	if rec := do(h, http.MethodPost, "/admin/faults", `{"latency": "1500ms"}`); rec.Code != http.StatusOK || faults.Latency() != 1500*time.Millisecond {
		t.Errorf("set = %d %s, latency %v", rec.Code, rec.Body, faults.Latency())
	}
	for _, bad := range []string{`{"latency": "soon"}`, `{"latency": "-1s"}`, `{"latency": "2h"}`, `{}`, `[]`} {
		if rec := do(h, http.MethodPost, "/admin/faults", bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%s accepted: %d", bad, rec.Code)
		}
	}
	if faults.Latency() != 1500*time.Millisecond {
		t.Errorf("a rejected change altered the fault: %v", faults.Latency())
	}
	if rec := do(h, http.MethodPost, "/admin/faults", `{"latency": "0s"}`); rec.Code != http.StatusOK || faults.Latency() != 0 {
		t.Errorf("reset = %d, latency %v", rec.Code, faults.Latency())
	}
}

func TestInjectedLatencyDelaysReservations(t *testing.T) {
	h, _, faults := newAPI(t, nil)
	faults.SetLatency(80 * time.Millisecond)
	start := time.Now()
	rec := do(h, http.MethodPost, "/reservations", `{"product_id": 1, "quantity": 1}`)
	if rec.Code != http.StatusCreated || time.Since(start) < 80*time.Millisecond {
		t.Errorf("status %d after %v, want 201 after at least 80ms", rec.Code, time.Since(start))
	}
}

// A caller that gives up during the injected latency reserves nothing, and
// the abandonment is logged in the request's trace context, with a 499
// rather than a default 200 in the access log.
func TestAbandonedReservationTakesNoStock(t *testing.T) {
	var logs bytes.Buffer
	h, table, faults := newAPI(t, &logs)
	faults.SetLatency(time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/reservations", strings.NewReader(`{"product_id": 1, "quantity": 2}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if left, _ := table.Available(1); left != 5 {
		t.Errorf("stock left = %d, want 5", left)
	}
	if rec.Code != StatusClientClosedRequest {
		t.Errorf("status %d, want %d", rec.Code, StatusClientClosedRequest)
	}
	if !strings.Contains(logs.String(), "reservation abandoned by the caller") ||
		!strings.Contains(logs.String(), "http.response.status_code=499") {
		t.Errorf("want the abandonment and a 499 access log record; logs = %s", logs.String())
	}
}

// The server span continues the caller's trace and is named after the
// route; health checks are not traced.
func TestInstrumentContinuesTheCallersTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	h, _, _ := newAPI(t, nil)
	traced := Instrument(h, otelhttp.WithTracerProvider(provider), otelhttp.WithPropagators(propagation.TraceContext{}))

	const parent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	req := httptest.NewRequest(http.MethodPost, "/reservations", strings.NewReader(`{"product_id": 1, "quantity": 1}`))
	req.Header.Set("traceparent", parent)
	traced.ServeHTTP(httptest.NewRecorder(), req)
	traced.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))

	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("%d spans, want 1 (health checks are not traced)", len(spans))
	}
	s := spans[0]
	if s.Name() != "POST /reservations" {
		t.Errorf("span name = %q", s.Name())
	}
	if got := s.SpanContext().TraceID().String(); got != "0af7651916cd43dd8448eb211c80319c" {
		t.Errorf("trace ID = %s, want the caller's", got)
	}
	if got := s.Parent().SpanID().String(); got != "b7ad6b7169203331" {
		t.Errorf("parent span = %s, want the caller's", got)
	}
}
