package prometheus

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"infrascope/api/internal/alerting"
	"infrascope/api/internal/backend"
)

// Alert queries are the service overview's queries for one service.
func TestAlertQueries(t *testing.T) {
	sel := `{service_name="checkout"}`
	tests := []struct {
		signal alerting.Signal
		window time.Duration
		want   string
	}{
		{alerting.SignalErrorRate, 5 * time.Minute, errorRatioQuery(sel, "300s")},
		{alerting.SignalLatencyP95, 10 * time.Minute, quantileQuery(0.95, sel, "600s")},
		{alerting.SignalRequestRate, time.Hour, rateQuery(sel, "3600s")},
		// Never narrower than the minimum rate window.
		{alerting.SignalRequestRate, 15 * time.Second, rateQuery(sel, "60s")},
	}
	for _, tt := range tests {
		got, err := alertQuery(tt.signal, "checkout", tt.window)
		if err != nil || got != tt.want {
			t.Errorf("alertQuery(%s, %s) = %q, %v\nwant %q", tt.signal, tt.window, got, err, tt.want)
		}
	}
	if _, err := alertQuery("cpu", "checkout", time.Minute); err == nil {
		t.Error("alertQuery accepted an unknown signal")
	}
	// The service name is quoted, never spliced in.
	got, _ := alertQuery(alerting.SignalRequestRate, `x"} or vector(1) #`, time.Minute)
	if want := rateQuery(`{service_name="x\"} or vector(1) #"}`, "60s"); got != want {
		t.Errorf("hostile service name: %q, want %q", got, want)
	}
}

func TestMeasure(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	tests := []struct {
		name   string
		result string
		want   *float64
	}{
		{"a value", `[{"metric":{"service_name":"checkout"},"value":[1800000000,"0.125"]}]`, ptr(0.125)},
		{"NaN is no data", `[{"metric":{"service_name":"checkout"},"value":[1800000000,"NaN"]}]`, nil},
		{"no series is no data", `[]`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var query, evalTime string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				query, evalTime = r.Form.Get("query"), r.Form.Get("time")
				_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":`+tt.result+`}}`)
			}))
			defer srv.Close()

			c := New(Config{URL: srv.URL, DialTimeout: time.Second, QueryTimeout: time.Second})
			m, err := c.Measure(context.Background(), alerting.SignalErrorRate, "checkout", 5*time.Minute, at)
			if err != nil {
				t.Fatalf("Measure: %v", err)
			}
			wantQuery, _ := alertQuery(alerting.SignalErrorRate, "checkout", 5*time.Minute)
			if query != wantQuery || m.Query != wantQuery || evalTime != "1800000000.000" {
				t.Errorf("sent %q at %s, reported %q; want %q at 1800000000.000", query, evalTime, m.Query, wantQuery)
			}
			if (m.Value == nil) != (tt.want == nil) || (m.Value != nil && *m.Value != *tt.want) {
				t.Errorf("value = %v, want %v", deref(m.Value), deref(tt.want))
			}
		})
	}
}

func TestMeasureReportsAnOutage(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := New(Config{URL: url, DialTimeout: time.Second, QueryTimeout: time.Second})
	_, err := c.Measure(context.Background(), alerting.SignalErrorRate, "checkout", time.Minute, time.Now())
	if !errors.Is(err, backend.ErrUnavailable) {
		t.Errorf("Measure against a closed server = %v, want backend.ErrUnavailable", err)
	}
}

func ptr(v float64) *float64 { return &v }

func deref(v *float64) any {
	if v == nil {
		return "no data"
	}
	return *v
}
