package shop

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// sequence returns the given numbers in turn, as a deterministic random.
func sequence(values ...float64) func() float64 {
	i := 0
	return func() float64 {
		v := values[i%len(values)]
		i++
		return v
	}
}

func TestWithFaultsZeroRateIsTheRepositoryItself(t *testing.T) {
	repo := &fakeRepo{}
	if got := WithFaults(repo, 0, func() float64 { panic("random called with faults off") }); got != Repository(repo) {
		t.Errorf("WithFaults(rate 0) = %T, want the repository unwrapped", got)
	}
}

func TestWithFaultsFailsTheConfiguredShare(t *testing.T) {
	// A rate of 0.2 fails exactly the draws below 0.2.
	repo := WithFaults(&fakeRepo{}, 0.2, sequence(0.1, 0.5, 0.19, 0.2, 0.9))
	ctx := context.Background()
	var failures int
	for range 5 {
		if _, err := repo.GetProduct(ctx, 7); errors.Is(err, ErrInjectedFault) {
			failures++
		} else if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if failures != 2 {
		t.Errorf("%d of 5 calls failed, want 2 (draws 0.1 and 0.19)", failures)
	}

	// Every method is covered.
	always := WithFaults(&fakeRepo{}, 1, func() float64 { return 0.5 })
	calls := map[string]error{}
	_, calls["ListProducts"] = always.ListProducts(ctx, 10, 0)
	_, calls["GetProduct"] = always.GetProduct(ctx, 7)
	_, calls["OrdersByCustomer"] = always.OrdersByCustomer(ctx, "a@b.c", 10)
	_, calls["CreateOrder"] = always.CreateOrder(ctx, "a@b.c", 7, 1)
	_, calls["GetOrder"] = always.GetOrder(ctx, 1)
	for name, err := range calls {
		if !errors.Is(err, ErrInjectedFault) {
			t.Errorf("%s = %v, want the injected fault", name, err)
		}
	}
}

// An injected fault must look like a real failure from outside: a 500, an
// exception on the server span, and an ERROR log under the real route.
func TestInjectedFaultLooksLikeARealFailure(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	h := Instrument(NewHandler(WithFaults(&fakeRepo{}, 1, func() float64 { return 0 }), nil, nil, logger),
		otelhttp.WithTracerProvider(provider))

	rec := do(h, http.MethodGet, "/products/7", "")
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "injected") {
		t.Errorf("status %d body %s, want a plain 500 that does not reveal the fault", rec.Code, rec.Body)
	}
	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("%d spans, want 1", len(spans))
	}
	var exception bool
	for _, e := range spans[0].Events() {
		exception = exception || e.Name == "exception"
	}
	if !exception {
		t.Error("the server span has no exception event")
	}
	if out := logs.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "http.route=/products/{id}") ||
		!strings.Contains(out, "injected fault") {
		t.Errorf("logs = %s, want an ERROR under the real route", out)
	}

	// Requests rejected before storage are never faulted.
	if rec := do(h, http.MethodGet, "/products/abc", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid id = %d, want 400 even with every storage call failing", rec.Code)
	}
}

const orderBody = `{"customer_email":"a@example.com","product_id":7,"quantity":1}`

// S2 fails the configured share of orders, before any stock is reserved,
// and nothing else.
func TestOrderFaultsFailTheConfiguredShareOfOrders(t *testing.T) {
	faults := NewFaults(sequence(0.1, 0.5, 0.19, 0.2, 0.9))
	inv := &fakeInventory{}
	repo := &countingRepo{}
	h := NewHandler(repo, inv, faults, discardLogger())

	if rec := do(h, http.MethodPost, "/orders", orderBody); rec.Code != http.StatusCreated {
		t.Fatalf("with the switch off: %d, want 201", rec.Code)
	}
	inv.calls, repo.orders = 0, 0

	faults.SetErrorRate(0.2)
	var failed int
	for range 5 {
		rec := do(h, http.MethodPost, "/orders", orderBody)
		switch rec.Code {
		case http.StatusInternalServerError:
			failed++
			if strings.Contains(rec.Body.String(), "S2") {
				t.Errorf("the response reveals the fault: %s", rec.Body)
			}
		case http.StatusCreated:
		default:
			t.Fatalf("order answered %d", rec.Code)
		}
	}
	if failed != 2 {
		t.Errorf("%d of 5 orders failed, want 2 (draws 0.1 and 0.19 are below 0.2)", failed)
	}
	if inv.calls != 3 || repo.orders != 3 {
		t.Errorf("reservations %d, orders saved %d; want 3 each: a failed order reserves no stock", inv.calls, repo.orders)
	}

	// Only orders: reads and invalid orders are never faulted.
	faults.SetErrorRate(1)
	if rec := do(h, http.MethodGet, "/products/7", ""); rec.Code != http.StatusOK {
		t.Errorf("GET /products/7 = %d with S2 on, want 200", rec.Code)
	}
	if rec := do(h, http.MethodPost, "/orders", `{"customer_email":"nope","product_id":7,"quantity":1}`); rec.Code != http.StatusBadRequest {
		t.Errorf("an invalid order = %d with S2 on, want 400", rec.Code)
	}

	faults.SetErrorRate(0)
	if rec := do(h, http.MethodPost, "/orders", orderBody); rec.Code != http.StatusCreated {
		t.Errorf("after turning it off: %d, want 201", rec.Code)
	}
}

// recordingExporter keeps the log records the OpenTelemetry log SDK exports.
type recordingExporter struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (e *recordingExporter) Export(_ context.Context, records []sdklog.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range records {
		e.records = append(e.records, r.Clone())
	}
	return nil
}
func (e *recordingExporter) Shutdown(context.Context) error   { return nil }
func (e *recordingExporter) ForceFlush(context.Context) error { return nil }

// The S2 investigation (docs/SPEC.md, section 9): a failed order's exception
// event and its ERROR log share a trace ID, and carry the same exception.
// The logger is the OpenTelemetry bridge the service uses, so the trace ID
// is the one it really exports.
func TestOrderFaultExceptionAndErrorLogShareATrace(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	logs := &recordingExporter{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(logs)))
	logger := slog.New(otelslog.NewHandler("test", otelslog.WithLoggerProvider(lp)))

	faults := NewFaults(func() float64 { return 0 })
	faults.SetErrorRate(0.2)
	h := Instrument(NewHandler(&fakeRepo{}, nil, faults, logger), otelhttp.WithTracerProvider(tp))
	if rec := do(h, http.MethodPost, "/orders", orderBody); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", rec.Code)
	}

	ended := spans.Ended()
	if len(ended) != 1 {
		t.Fatalf("%d spans, want 1", len(ended))
	}
	event := map[string]string{}
	for _, e := range ended[0].Events() {
		if e.Name == "exception" {
			for _, kv := range e.Attributes {
				event[string(kv.Key)] = kv.Value.String()
			}
		}
	}
	if event["exception.type"] != "*shop.OrderFaultError" || !strings.Contains(event["exception.message"], "S2 fault switch") {
		t.Errorf("exception event = %v, want the S2 fault", event)
	}
	if !strings.Contains(event["exception.stacktrace"], "createOrder") {
		t.Errorf("the exception has no stack trace through createOrder: %q", event["exception.stacktrace"])
	}

	var found bool
	for _, r := range logs.records {
		if r.Severity() != otellog.SeverityError {
			continue
		}
		found = true
		if r.TraceID() != ended[0].SpanContext().TraceID() {
			t.Errorf("ERROR log trace %s, span trace %s; want the same", r.TraceID(), ended[0].SpanContext().TraceID())
		}
		attrs := map[string]string{}
		r.WalkAttributes(func(kv attribute.KeyValue) bool {
			attrs[string(kv.Key)] = kv.Value.String()
			return true
		})
		for _, key := range []string{"exception.type", "exception.message", "exception.stacktrace"} {
			if attrs[key] != event[key] {
				t.Errorf("log %s = %q, want the exception event's %q", key, attrs[key], event[key])
			}
		}
	}
	if !found {
		t.Fatal("no ERROR log was written")
	}
}

func TestFaultSwitchEndpoint(t *testing.T) {
	faults := NewFaults(func() float64 { return 0 })
	var logs bytes.Buffer
	h := NewHandler(&fakeRepo{}, nil, faults, slog.New(slog.NewTextHandler(&logs, nil)))
	local := func(method, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/admin/faults", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:50000"
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := local(http.MethodPost, `{"error_rate": 0.2}`); rec.Code != http.StatusOK || faults.ErrorRate() != 0.2 {
		t.Fatalf("set 0.2: %d %s, rate %v", rec.Code, rec.Body, faults.ErrorRate())
	}
	if rec := local(http.MethodGet, ""); strings.TrimSpace(rec.Body.String()) != `{"error_rate":0.2}` {
		t.Errorf("GET = %s, want the rate", rec.Body)
	}
	if !strings.Contains(logs.String(), "fault switch changed") {
		t.Errorf("the change was not logged: %s", logs.String())
	}

	for _, body := range []string{`{"error_rate": 1.5}`, `{"error_rate": -0.1}`, `{}`, `{"latency": "2s"}`, `not json`} {
		if rec := local(http.MethodPost, body); rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s = %d, want 400", body, rec.Code)
		}
	}
	if faults.ErrorRate() != 0.2 {
		t.Errorf("a rejected request changed the rate to %v", faults.ErrorRate())
	}

	// Through the published port the request comes from another address.
	if rec := do(h, http.MethodPost, "/admin/faults", `{"error_rate": 1}`); rec.Code != http.StatusForbidden {
		t.Errorf("from a remote address: %d, want 403", rec.Code)
	}
	if faults.ErrorRate() != 0.2 {
		t.Errorf("a remote request changed the rate to %v", faults.ErrorRate())
	}

	// Without a switch there are no admin routes.
	if rec := do(NewHandler(&fakeRepo{}, nil, nil, discardLogger()), http.MethodGet, "/admin/faults", ""); rec.Code != http.StatusNotFound {
		t.Errorf("no switch: %d, want 404", rec.Code)
	}
}
