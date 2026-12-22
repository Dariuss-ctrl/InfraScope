//go:build integration

package alerting_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	"infrascope/api/internal/alerting"
	"infrascope/api/internal/postgres"
	"infrascope/api/internal/prometheus"
	"infrascope/api/internal/testenv"
)

var (
	db        *postgres.DB
	metrics   *prometheus.Client
	dataStart time.Time
)

// fixture: checkout serves 10 req/s of 200s throughout, plus a burst of
// 2 req/s of 500s from minute 10 to minute 20 (an error rate of 1/6).
func fixture(start, end time.Time) []byte {
	ok := map[float64]float64{0.05: 0.9, 0.25: 0.1}
	return testenv.HistogramOpenMetrics([]testenv.RequestSeries{
		{Service: "checkout", Route: "/orders", Method: "POST", Status: 200, Rate: 10, Shares: ok},
		{Service: "checkout", Route: "/orders", Method: "POST", Status: 500, Rate: 2, Shares: ok,
			Start: start.Add(10 * time.Minute), End: start.Add(20 * time.Minute)},
	}, start, end, 15*time.Second)
}

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(15 * time.Second)
	dataStart = now.Add(-41 * time.Minute)

	pg, err := testenv.StartPostgres(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "start postgres:", err)
		return 1
	}
	defer func() { _ = pg.Container.Terminate(ctx) }()
	prom, err := testenv.StartPrometheus(ctx, fixture(dataStart, now.Add(-time.Minute)))
	if err != nil {
		fmt.Fprintln(os.Stderr, "start prometheus:", err)
		return 1
	}
	defer func() { _ = prom.Container.Terminate(ctx) }()

	if db, err = postgres.Open(ctx, pg.URL, postgres.Options{ConnectTimeout: 2 * time.Second}); err != nil {
		fmt.Fprintln(os.Stderr, "open postgres:", err)
		return 1
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		return 1
	}
	metrics = prometheus.New(prometheus.Config{URL: prom.URL, DialTimeout: 2 * time.Second, QueryTimeout: 10 * time.Second})
	return m.Run()
}

// TestRuleFiresAndResolves is SPEC AC-6.2: against real Prometheus data, a
// rule goes to firing during the error burst and back to ok after it, and
// every transition is stored with the value and query behind it.
func TestRuleFiresAndResolves(t *testing.T) {
	ctx := context.Background()
	errors5pc, err := db.CreateRule(ctx, alerting.RuleInput{
		Name: "checkout errors", Service: "checkout", Signal: alerting.SignalErrorRate,
		Comparator: alerting.Above, Threshold: 0.05, WindowSeconds: 60, ForSeconds: 60, Enabled: true,
	}, dataStart)
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}
	// A service that never reported: no data, which for a request rate
	// means no traffic, so a "below 1 req/s" rule with no for fires at once.
	silent, err := db.CreateRule(ctx, alerting.RuleInput{
		Name: "ghost is silent", Service: "ghost", Signal: alerting.SignalRequestRate,
		Comparator: alerting.Below, Threshold: 1, WindowSeconds: 60, ForSeconds: 0, Enabled: true,
	}, dataStart)
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}

	var logs bytes.Buffer
	var now time.Time
	e := &alerting.Evaluator{
		Store: db, Metrics: metrics,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		Now:    func() time.Time { return now },
	}
	steps := []struct {
		at    time.Duration // after the start of the data
		state alerting.State
	}{
		{5 * time.Minute, alerting.StateOK},                      // before the burst
		{12 * time.Minute, alerting.StatePending},                // the burst: 1/6 of requests fail
		{12*time.Minute + 30*time.Second, alerting.StatePending}, // held for 30 s of the 60
		{13 * time.Minute, alerting.StateFiring},                 // held for 60 s
		{16 * time.Minute, alerting.StateFiring},
		{23 * time.Minute, alerting.StateOK}, // the burst ended at minute 20
	}
	for _, s := range steps {
		now = dataStart.Add(s.at)
		if n := e.Tick(ctx); n != 2 {
			t.Fatalf("t+%s: Tick saved %d evaluations, want 2; logs:\n%s", s.at, n, logs.String())
		}
		got, err := db.Rule(ctx, errors5pc.ID)
		if err != nil {
			t.Fatalf("Rule: %v", err)
		}
		if got.State != s.state || got.LastError != "" {
			t.Fatalf("t+%s: state %s (error %q), want %s; logs:\n%s", s.at, got.State, got.LastError, s.state, logs.String())
		}
	}

	events, err := db.RuleEvents(ctx, errors5pc.ID, 10)
	if err != nil {
		t.Fatalf("RuleEvents: %v", err)
	}
	slices.Reverse(events) // oldest first
	want := []struct {
		state alerting.EventState
		at    time.Duration
		value float64
	}{
		{alerting.EventPending, 12 * time.Minute, 1.0 / 6},
		{alerting.EventFiring, 13 * time.Minute, 1.0 / 6},
		{alerting.EventResolved, 23 * time.Minute, 0},
	}
	if len(events) != len(want) {
		t.Fatalf("events = %+v, want pending, firing, resolved", events)
	}
	for i, w := range want {
		ev := events[i]
		if ev.State != w.state || ev.Cause != alerting.CauseEvaluation || !ev.At.Equal(dataStart.Add(w.at)) {
			t.Errorf("event %d = %s (%s) at t+%s, want %s at t+%s", i, ev.State, ev.Cause, ev.At.Sub(dataStart), w.state, w.at)
		}
		if ev.Value == nil || *ev.Value < w.value-0.01 || *ev.Value > w.value+0.01 {
			t.Errorf("event %d value = %v, want %.3f ± 0.01", i, ev.Value, w.value)
		}
		if ev.Query == "" {
			t.Errorf("event %d has no query", i)
		}
	}

	ghost, err := db.Rule(ctx, silent.ID)
	if err != nil {
		t.Fatalf("Rule: %v", err)
	}
	ghostEvents, err := db.RuleEvents(ctx, silent.ID, 10)
	if err != nil {
		t.Fatalf("RuleEvents: %v", err)
	}
	if ghost.State != alerting.StateFiring || len(ghostEvents) != 1 || ghostEvents[0].Value != nil {
		t.Errorf("silent service: state %s, events %+v; want firing since the first tick, recorded without a value",
			ghost.State, ghostEvents)
	}
}
