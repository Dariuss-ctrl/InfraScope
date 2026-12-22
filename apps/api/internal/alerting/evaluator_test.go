package alerting

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStore keeps rules in memory and records what the evaluator saves.
type fakeStore struct {
	mu       sync.Mutex
	rules    []Rule
	listErr  error
	saveErr  error
	stale    map[int64]bool // rule IDs whose version moved on (edited meanwhile)
	saved    []Evaluation
	failures map[int64]string
}

func (s *fakeStore) EnabledRules(context.Context) ([]Rule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Rule
	for _, r := range s.rules {
		if r.Enabled {
			out = append(out, r)
		}
	}
	return out, s.listErr
}

func (s *fakeStore) SaveEvaluation(_ context.Context, e Evaluation) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveErr != nil {
		return false, s.saveErr
	}
	if s.stale[e.RuleID] {
		return false, nil
	}
	for i := range s.rules {
		if s.rules[i].ID == e.RuleID && s.rules[i].Version == e.Version {
			s.rules[i].Status = e.Status
			at := e.EvaluatedAt
			s.rules[i].LastEvaluatedAt = &at
			s.rules[i].LastError = ""
		}
	}
	s.saved = append(s.saved, e)
	return true, nil
}

func (s *fakeStore) SaveEvaluationError(_ context.Context, ruleID int64, _ int, message string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failures == nil {
		s.failures = map[int64]string{}
	}
	s.failures[ruleID] = message
	return nil
}

// fakeMetrics answers each service with a fixed value, or an error.
type fakeMetrics struct {
	values map[string]*float64
	errs   map[string]error
	calls  []string
}

func (m *fakeMetrics) Measure(_ context.Context, signal Signal, service string, window time.Duration, at time.Time) (Measurement, error) {
	m.calls = append(m.calls, string(signal)+" "+service+" "+window.String()+" "+at.Format(time.TimeOnly))
	if err := m.errs[service]; err != nil {
		return Measurement{}, err
	}
	return Measurement{Value: m.values[service], Query: "q(" + service + ")"}, nil
}

func rule(id int64, service string, change func(*RuleInput)) Rule {
	in := errorRule
	in.Service = service
	if change != nil {
		change(&in)
	}
	return Rule{ID: id, RuleInput: in, Status: Status{State: StateOK}, Version: 1}
}

func evaluator(store *fakeStore, metrics *fakeMetrics, logs *bytes.Buffer, now *time.Time) *Evaluator {
	if logs == nil {
		logs = &bytes.Buffer{}
	}
	return &Evaluator{
		Store: store, Metrics: metrics,
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
		Now:    func() time.Time { return *now },
	}
}

func TestTickEvaluatesEnabledRulesAtOneInstant(t *testing.T) {
	store := &fakeStore{rules: []Rule{
		rule(1, "checkout", nil),
		rule(2, "catalog", func(r *RuleInput) { r.Enabled = false }),
		rule(3, "search", func(r *RuleInput) { r.WindowSeconds = 120 }),
	}}
	metrics := &fakeMetrics{values: map[string]*float64{"checkout": f(0.2), "search": f(0.01)}}
	now := t0
	if n := evaluator(store, metrics, nil, &now).Tick(context.Background()); n != 2 {
		t.Fatalf("Tick saved %d evaluations, want 2", n)
	}
	want := []string{"error_rate checkout 5m0s 12:00:00", "error_rate search 2m0s 12:00:00"}
	if strings.Join(metrics.calls, "|") != strings.Join(want, "|") {
		t.Errorf("measured %v, want %v (the disabled rule skipped, every rule at the same instant)", metrics.calls, want)
	}

	checkout, search := store.saved[0], store.saved[1]
	if checkout.Status.State != StatePending || checkout.Transition == nil ||
		checkout.Transition.State != EventPending || checkout.Transition.Query != "q(checkout)" {
		t.Errorf("checkout evaluation = %+v, want pending with its query as evidence", checkout)
	}
	if search.Status.State != StateOK || search.Transition != nil || !search.EvaluatedAt.Equal(t0) {
		t.Errorf("search evaluation = %+v, want ok, no transition, evaluated at t0", search)
	}
}

// State carries over between ticks through the store, so the rule fires
// once the condition has held for its for duration.
func TestRuleFiresAcrossTicksAndLogsIt(t *testing.T) {
	store := &fakeStore{rules: []Rule{rule(1, "checkout", nil)}}
	metrics := &fakeMetrics{values: map[string]*float64{"checkout": f(0.2)}}
	var logs bytes.Buffer
	now := t0
	e := evaluator(store, metrics, &logs, &now)

	for _, d := range []time.Duration{0, 30 * time.Second, time.Minute} {
		now = t0.Add(d)
		e.Tick(context.Background())
	}
	if got := store.rules[0].State; got != StateFiring {
		t.Fatalf("state after a minute of breach = %s, want firing", got)
	}
	var transitions []EventState
	for _, ev := range store.saved {
		if ev.Transition != nil {
			transitions = append(transitions, ev.Transition.State)
		}
	}
	if len(transitions) != 2 || transitions[0] != EventPending || transitions[1] != EventFiring {
		t.Errorf("transitions = %v, want [pending firing]", transitions)
	}
	if !strings.Contains(logs.String(), "level=WARN msg=\"alert firing\"") || !strings.Contains(logs.String(), "value=0.2") {
		t.Errorf("want a WARN \"alert firing\" log with the value; logs:\n%s", logs.String())
	}
}

// A measurement that fails leaves the rule's state alone, records why, and
// does not stop the other rules.
func TestMeasurementFailureKeepsStateAndRecordsTheError(t *testing.T) {
	firing := rule(1, "checkout", nil)
	firing.Status = Status{State: StateFiring, ActiveSince: at(0)}
	store := &fakeStore{rules: []Rule{firing, rule(2, "search", nil)}}
	metrics := &fakeMetrics{
		values: map[string]*float64{"search": f(0.01)},
		errs:   map[string]error{"checkout": errors.New("backend unavailable: prometheus: connection refused")},
	}
	now := t0.Add(time.Hour)
	if n := evaluator(store, metrics, nil, &now).Tick(context.Background()); n != 1 {
		t.Fatalf("Tick saved %d, want 1 (only the rule that could be measured)", n)
	}
	if store.rules[0].State != StateFiring {
		t.Errorf("checkout state = %s, want firing kept: an outage is not a recovery", store.rules[0].State)
	}
	if msg := store.failures[1]; !strings.Contains(msg, "connection refused") {
		t.Errorf("recorded error = %q, want the measurement error", msg)
	}
}

func TestLongErrorsAreCutToValidUTF8(t *testing.T) {
	store := &fakeStore{rules: []Rule{rule(1, "checkout", nil)}}
	// 1023 ASCII bytes, then a two-byte character straddling the limit.
	long := strings.Repeat("x", maxErrorLength-1) + "é and more"
	metrics := &fakeMetrics{errs: map[string]error{"checkout": errors.New(long)}}
	now := t0
	evaluator(store, metrics, nil, &now).Tick(context.Background())
	if msg := store.failures[1]; len(msg) != maxErrorLength-1 || strings.ContainsRune(msg, '\uFFFD') {
		t.Errorf("recorded error is %d bytes, want %d with the split character dropped", len(msg), maxErrorLength-1)
	}
}

// An edit during the evaluation wins: the stale result is discarded.
func TestEditDuringEvaluationDiscardsTheResult(t *testing.T) {
	store := &fakeStore{rules: []Rule{rule(1, "checkout", nil)}, stale: map[int64]bool{1: true}}
	metrics := &fakeMetrics{values: map[string]*float64{"checkout": f(0.2)}}
	var logs bytes.Buffer
	now := t0
	if n := evaluator(store, metrics, &logs, &now).Tick(context.Background()); n != 0 {
		t.Errorf("Tick saved %d, want 0", n)
	}
	if store.rules[0].State != StateOK || !strings.Contains(logs.String(), "result discarded") {
		t.Errorf("state %s; want ok untouched and the discard logged:\n%s", store.rules[0].State, logs.String())
	}
}

func TestStoreFailuresAreLoggedNotFatal(t *testing.T) {
	now := t0
	var logs bytes.Buffer
	listing := &fakeStore{listErr: errors.New("backend unavailable: postgres")}
	if n := evaluator(listing, &fakeMetrics{}, &logs, &now).Tick(context.Background()); n != 0 {
		t.Errorf("Tick with no rules loaded saved %d", n)
	}
	saving := &fakeStore{rules: []Rule{rule(1, "checkout", nil)}, saveErr: errors.New("backend timeout")}
	metrics := &fakeMetrics{values: map[string]*float64{"checkout": f(0.2)}}
	if n := evaluator(saving, metrics, &logs, &now).Tick(context.Background()); n != 0 {
		t.Errorf("Tick with a failing save saved %d", n)
	}
	for _, want := range []string{"alerting: loading rules", "alerting: storing evaluation"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, logs.String())
		}
	}
}

func TestRunStopsWithItsContext(t *testing.T) {
	store := &fakeStore{rules: []Rule{rule(1, "checkout", nil)}}
	now := t0
	e := evaluator(store, &fakeMetrics{values: map[string]*float64{"checkout": f(0.01)}}, nil, &now)
	e.Interval = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.saved) < 2 {
		t.Errorf("Run evaluated %d times in 20ms at a 1ms interval, want several", len(store.saved))
	}
}
