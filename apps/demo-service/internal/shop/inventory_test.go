package shop

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestInventoryClientMapsAnswers(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{http.StatusCreated, nil},
		{http.StatusNotFound, ErrNotFound},
		{http.StatusConflict, ErrOutOfStock},
		{http.StatusInternalServerError, ErrInventoryUnavailable},
		{http.StatusBadRequest, ErrInventoryUnavailable},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/reservations" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			err := NewInventoryClient(srv.URL+"/", time.Second).Reserve(context.Background(), 7, 2)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Errorf("Reserve = %v, want %v", err, tc.want)
			}
		})
	}
}

// The call carries the trace context, and a timeout shows up as an error on
// the client span: the S3 evidence on the caller's side.
func TestInventoryClientPropagatesAndTimesOut(t *testing.T) {
	traceparents := make(chan string, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceparents <- r.Header.Get("traceparent")
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	defer close(release)

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	client := NewInventoryClient(srv.URL, 50*time.Millisecond,
		otelhttp.WithTracerProvider(provider), otelhttp.WithPropagators(propagation.TraceContext{}))

	ctx, parent := provider.Tracer("test").Start(context.Background(), "POST /orders")
	start := time.Now()
	err := client.Reserve(ctx, 7, 1)
	parent.End()

	if !errors.Is(err, ErrInventoryUnavailable) || !strings.Contains(err.Error(), "no answer within 50ms") {
		t.Fatalf("Reserve = %v, want inventory unavailable after the timeout", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("gave up after %v, want about 50ms", elapsed)
	}
	if traceparent := <-traceparents; !strings.Contains(traceparent, parent.SpanContext().TraceID().String()) {
		t.Errorf("traceparent = %q, want the order's trace ID", traceparent)
	}
	var client1 sdktrace.ReadOnlySpan
	for _, s := range recorder.Ended() {
		if s.SpanKind().String() == "client" {
			client1 = s
		}
	}
	if client1 == nil || client1.Status().Code != codes.Error || client1.Parent().SpanID() != parent.SpanContext().SpanID() {
		t.Errorf("client span = %+v, want an error span under the order's span", client1)
	}
}

type fakeInventory struct {
	err   error
	calls int
}

func (f *fakeInventory) Reserve(context.Context, int64, int32) error {
	f.calls++
	return f.err
}

// countingRepo records whether an order was written.
type countingRepo struct {
	fakeRepo
	orders int
}

func (c *countingRepo) CreateOrder(ctx context.Context, email string, productID int64, quantity int32) (Order, error) {
	c.orders++
	return c.fakeRepo.CreateOrder(ctx, email, productID, quantity)
}

func TestOrdersReserveStockFirst(t *testing.T) {
	const order = `{"customer_email":"a@b.c","product_id":7,"quantity":2}`
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantOrder  bool
	}{
		{"reserved", nil, http.StatusCreated, true},
		{"unknown product", ErrNotFound, http.StatusNotFound, false},
		{"out of stock", ErrOutOfStock, http.StatusConflict, false},
		{"inventory slow or down", ErrInventoryUnavailable, http.StatusServiceUnavailable, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv := &fakeInventory{err: tc.err}
			repo := &countingRepo{}
			var logs bytes.Buffer
			h := NewHandler(repo, inv, nil, slog.New(slog.NewTextHandler(&logs, nil)))
			rec := do(h, http.MethodPost, "/orders", order)
			if rec.Code != tc.wantStatus || inv.calls != 1 || (repo.orders == 1) != tc.wantOrder {
				t.Errorf("status %d, %d reservations, %d orders; want %d, 1, order=%v",
					rec.Code, inv.calls, repo.orders, tc.wantStatus, tc.wantOrder)
			}
			if tc.err == ErrInventoryUnavailable && !strings.Contains(logs.String(), "level=ERROR msg=\"dependency failed\"") {
				t.Errorf("logs = %s, want the dependency failure at ERROR", logs.String())
			}
		})
	}

	// Validation still comes first: a bad request never reaches inventory.
	inv := &fakeInventory{}
	h := NewHandler(&countingRepo{}, inv, nil, discardLogger())
	if rec := do(h, http.MethodPost, "/orders", `{"customer_email":"a@b.c","product_id":7,"quantity":0}`); rec.Code != http.StatusBadRequest || inv.calls != 0 {
		t.Errorf("bad request: status %d, %d reservations", rec.Code, inv.calls)
	}
}
