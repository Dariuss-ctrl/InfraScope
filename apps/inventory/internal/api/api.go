// Package api is the inventory service's HTTP API: stock reservations for
// the demo shop's orders, and the fault switch for scenario S3.
package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"infrascope/inventory/internal/stock"
)

// MaxInjectedLatency bounds the S3 fault, so a typo cannot hang requests
// for hours.
const MaxInjectedLatency = time.Minute

// StatusClientClosedRequest is recorded for a reservation whose caller gave
// up before it was handled (nginx's 499). Nobody reads the response, but the
// access log and the server span then show the abandonment instead of a
// default 200. A 4xx leaves the span's status unset, so the error stays on
// the caller's side, where the timeout happened.
const StatusClientClosedRequest = 499

// Faults is the runtime fault switch (scenario S3): latency added to every
// reservation before it is handled. It is safe for concurrent use.
type Faults struct {
	latency atomic.Int64 // nanoseconds
}

// Latency returns the latency currently injected.
func (f *Faults) Latency() time.Duration { return time.Duration(f.latency.Load()) }

// SetLatency injects d into every reservation; 0 turns the fault off.
func (f *Faults) SetLatency(d time.Duration) { f.latency.Store(int64(d)) }

// NewHandler returns the API. Every request except health checks writes an
// access log record in its trace context.
func NewHandler(table *stock.Table, faults *Faults, logger *slog.Logger) http.Handler {
	a := &api{table: table, faults: faults, logger: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /reservations", a.reserve)
	mux.HandleFunc("GET /admin/faults", a.getFaults)
	mux.HandleFunc("POST /admin/faults", a.setFaults)
	return a.accessLog(mux)
}

// Instrument wraps h with OpenTelemetry HTTP instrumentation: a server span
// per request named after the matched route (for example "POST
// /reservations"), continuing the caller's trace from its traceparent
// header, and the http.server.request.duration histogram. Health checks are
// not traced.
func Instrument(h http.Handler, opts ...otelhttp.Option) http.Handler {
	traced := otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" })
	return otelhttp.NewHandler(h, "inventory", append([]otelhttp.Option{traced}, opts...)...)
}

type api struct {
	table  *stock.Table
	faults *Faults
	logger *slog.Logger
}

type reservationRequest struct {
	ProductID int64 `json:"product_id"`
	Quantity  int32 `json:"quantity"`
}

func (a *api) reserve(w http.ResponseWriter, r *http.Request) {
	var req reservationRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be a JSON object with product_id and quantity")
		return
	}

	// Scenario S3: a slow dependency. The wait ends early when the caller
	// gives up, so an abandoned request reserves nothing.
	if d := a.faults.Latency(); d > 0 {
		span := trace.SpanFromContext(r.Context())
		span.SetAttributes(attribute.Int64("inventory.injected_latency_ms", d.Milliseconds()))
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			span.AddEvent("caller gave up during injected latency")
			a.logger.WarnContext(r.Context(), "reservation abandoned by the caller",
				slog.Int64("product.id", req.ProductID), slog.Duration("injected_latency", d))
			w.WriteHeader(StatusClientClosedRequest)
			return
		}
	}

	res, err := a.table.Reserve(req.ProductID, req.Quantity)
	switch {
	case errors.Is(err, stock.ErrUnknownProduct):
		writeError(w, http.StatusNotFound, "product not found")
	case errors.Is(err, stock.ErrInvalidQuantity):
		writeError(w, http.StatusBadRequest, "quantity must be a positive integer")
	case errors.Is(err, stock.ErrInsufficient):
		writeError(w, http.StatusConflict, "not enough stock")
	case err != nil:
		trace.SpanFromContext(r.Context()).RecordError(err)
		a.logger.ErrorContext(r.Context(), "reservation failed", slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, "internal error")
	default:
		a.logger.InfoContext(r.Context(), "stock reserved",
			slog.Int64("product.id", res.ProductID), slog.Int("quantity", int(res.Quantity)),
			slog.Int64("stock.remaining", res.Remaining))
		writeJSON(w, http.StatusCreated, res)
	}
}

type faultsBody struct {
	Latency string `json:"latency"` // a Go duration, such as "2s"; "0s" turns it off
}

func (a *api) getFaults(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, faultsBody{Latency: a.faults.Latency().String()})
}

func (a *api) setFaults(w http.ResponseWriter, r *http.Request) {
	var body faultsBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, `body must be {"latency": "<duration>"}`)
		return
	}
	d, err := time.ParseDuration(body.Latency)
	if err != nil || d < 0 || d > MaxInjectedLatency {
		writeError(w, http.StatusBadRequest, "latency must be a duration from 0s to "+MaxInjectedLatency.String())
		return
	}
	a.faults.SetLatency(d)
	a.logger.WarnContext(r.Context(), "fault switch changed", slog.Duration("injected_latency", d))
	writeJSON(w, http.StatusOK, faultsBody{Latency: d.String()})
}

func (a *api) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		route := "unmatched"
		if _, path, ok := strings.Cut(r.Pattern, " "); ok {
			route = path
		}
		a.logger.LogAttrs(r.Context(), slog.LevelInfo, "request",
			slog.String("http.request.method", r.Method),
			slog.String("http.route", route),
			slog.Int("http.response.status_code", rec.status),
			slog.Int64("duration_ms", time.Since(start).Milliseconds()),
		)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message})
}
