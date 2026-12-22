package alerting

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func f(v float64) *float64 { return &v }

func at(d time.Duration) *time.Time {
	t := t0.Add(d)
	return &t
}

// errorRule: error rate above 5% for one minute.
var errorRule = RuleInput{
	Name: "checkout errors", Service: "checkout", Signal: SignalErrorRate,
	Comparator: Above, Threshold: 0.05, WindowSeconds: 300, ForSeconds: 60, Enabled: true,
}

func with(in RuleInput, change func(*RuleInput)) RuleInput {
	change(&in)
	return in
}

func TestValidateAcceptsAGoodRule(t *testing.T) {
	for _, in := range []RuleInput{
		errorRule,
		with(errorRule, func(r *RuleInput) { r.Threshold, r.ForSeconds, r.WindowSeconds = 1, 0, 60 }),
		with(errorRule, func(r *RuleInput) {
			r.Signal, r.Comparator, r.Threshold, r.WindowSeconds, r.ForSeconds = SignalRequestRate, Below, 0, 3600, 3600
		}),
		with(errorRule, func(r *RuleInput) { r.Signal, r.Threshold = SignalLatencyP95, 2.5 }),
		with(errorRule, func(r *RuleInput) { r.Name = strings.Repeat("é", MaxNameLength/2) }),
	} {
		if err := in.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", in, err)
		}
	}
}

// TestValidateListsEveryProblem is the domain half of AC-6.3: every invalid
// field is reported, by its JSON name.
func TestValidateListsEveryProblem(t *testing.T) {
	tests := []struct {
		name   string
		in     RuleInput
		fields []string
	}{
		{"blank name", with(errorRule, func(r *RuleInput) { r.Name = "  " }), []string{"name"}},
		{"long name", with(errorRule, func(r *RuleInput) { r.Name = strings.Repeat("a", MaxNameLength+1) }), []string{"name"}},
		{"control character", with(errorRule, func(r *RuleInput) { r.Name = "a\nb" }), []string{"name"}},
		{"invalid UTF-8", with(errorRule, func(r *RuleInput) { r.Name = "a\xffb" }), []string{"name"}},
		{"no service", with(errorRule, func(r *RuleInput) { r.Service = "" }), []string{"service"}},
		{"long service", with(errorRule, func(r *RuleInput) { r.Service = strings.Repeat("s", MaxServiceLength+1) }), []string{"service"}},
		{"unknown signal", with(errorRule, func(r *RuleInput) { r.Signal = "cpu" }), []string{"signal"}},
		{"unknown comparator", with(errorRule, func(r *RuleInput) { r.Comparator = ">=" }), []string{"comparator"}},
		{"negative threshold", with(errorRule, func(r *RuleInput) { r.Threshold = -1 }), []string{"threshold"}},
		{"NaN threshold", with(errorRule, func(r *RuleInput) { r.Threshold = math.NaN() }), []string{"threshold"}},
		{"infinite threshold", with(errorRule, func(r *RuleInput) {
			r.Signal, r.Threshold = SignalLatencyP95, math.Inf(1)
		}), []string{"threshold"}},
		{"error rate above 1", with(errorRule, func(r *RuleInput) { r.Threshold = 5 }), []string{"threshold"}},
		{"window too short", with(errorRule, func(r *RuleInput) { r.WindowSeconds = 59 }), []string{"window_seconds"}},
		{"window too long", with(errorRule, func(r *RuleInput) { r.WindowSeconds = 3601 }), []string{"window_seconds"}},
		{"negative for", with(errorRule, func(r *RuleInput) { r.ForSeconds = -1 }), []string{"for_seconds"}},
		{"for too long", with(errorRule, func(r *RuleInput) { r.ForSeconds = 3601 }), []string{"for_seconds"}},
		{"everything at once", RuleInput{Threshold: -1},
			[]string{"name", "service", "signal", "comparator", "threshold", "window_seconds"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var verr *ValidationError
			if err := tt.in.Validate(); !errors.As(err, &verr) {
				t.Fatalf("Validate = %v, want a *ValidationError", err)
			}
			var got []string
			for _, fe := range verr.Fields {
				got = append(got, fe.Field)
				if fe.Message == "" {
					t.Errorf("field %s has no message", fe.Field)
				}
			}
			if !slices.Equal(got, tt.fields) {
				t.Errorf("fields = %v, want %v", got, tt.fields)
			}
		})
	}
}

func TestBreached(t *testing.T) {
	low := with(errorRule, func(r *RuleInput) { r.Signal, r.Comparator, r.Threshold = SignalRequestRate, Below, 1 })
	slow := with(errorRule, func(r *RuleInput) { r.Signal, r.Threshold = SignalLatencyP95, 0.5 })
	tests := []struct {
		name  string
		in    RuleInput
		value *float64
		want  bool
	}{
		{"above the threshold", errorRule, f(0.06), true},
		{"at the threshold is not above", errorRule, f(0.05), false},
		{"below the threshold", errorRule, f(0.01), false},
		{"no data: an error rate cannot be judged", errorRule, nil, false},
		{"no data: a latency cannot be judged", slow, nil, false},
		{"latency above", slow, f(0.7), true},
		{"request rate below", low, f(0.5), true},
		{"at the threshold is not below", low, f(1), false},
		{"no data: a request rate is zero, below 1", low, nil, true},
		{"no data: zero is not above 0", with(low, func(r *RuleInput) { r.Comparator, r.Threshold = Above, 0 }), nil, false},
	}
	for _, tt := range tests {
		if got := tt.in.Breached(tt.value); got != tt.want {
			t.Errorf("%s: Breached = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestNext is AC-6.1: every transition of the state machine.
func TestNext(t *testing.T) {
	instant := with(errorRule, func(r *RuleInput) { r.ForSeconds = 0 })
	const q = "the query"
	tests := []struct {
		name   string
		in     RuleInput
		cur    Status
		value  *float64
		now    time.Duration // after t0
		want   Status
		wantTo EventState // "" = no transition
	}{
		{"ok stays ok below the threshold", errorRule, Status{State: StateOK}, f(0.01), 0,
			Status{State: StateOK}, ""},
		{"ok stays ok without data", errorRule, Status{State: StateOK}, nil, 0,
			Status{State: StateOK}, ""},
		{"ok goes pending on a breach", errorRule, Status{State: StateOK}, f(0.2), 0,
			Status{State: StatePending, ActiveSince: at(0)}, EventPending},
		{"ok fires at once when for is 0", instant, Status{State: StateOK}, f(0.2), 0,
			Status{State: StateFiring, ActiveSince: at(0)}, EventFiring},
		{"pending holds before the for duration", errorRule, Status{State: StatePending, ActiveSince: at(0)}, f(0.2), 30 * time.Second,
			Status{State: StatePending, ActiveSince: at(0)}, ""},
		{"pending fires exactly at the for duration", errorRule, Status{State: StatePending, ActiveSince: at(0)}, f(0.2), time.Minute,
			Status{State: StateFiring, ActiveSince: at(0)}, EventFiring},
		{"pending fires after the for duration", errorRule, Status{State: StatePending, ActiveSince: at(0)}, f(0.2), 5 * time.Minute,
			Status{State: StateFiring, ActiveSince: at(0)}, EventFiring},
		{"pending resolves below the threshold", errorRule, Status{State: StatePending, ActiveSince: at(0)}, f(0.01), 30 * time.Second,
			Status{State: StateOK}, EventResolved},
		{"pending resolves without data", errorRule, Status{State: StatePending, ActiveSince: at(0)}, nil, 30 * time.Second,
			Status{State: StateOK}, EventResolved},
		{"pending without a start time starts its clock now", errorRule, Status{State: StatePending}, f(0.2), time.Minute,
			Status{State: StatePending, ActiveSince: at(time.Minute)}, ""},
		{"pending holds if the clock went back", errorRule, Status{State: StatePending, ActiveSince: at(time.Minute)}, f(0.2), 0,
			Status{State: StatePending, ActiveSince: at(time.Minute)}, ""},
		{"firing stays firing while breached", errorRule, Status{State: StateFiring, ActiveSince: at(0)}, f(0.9), time.Hour,
			Status{State: StateFiring, ActiveSince: at(0)}, ""},
		{"firing resolves below the threshold", errorRule, Status{State: StateFiring, ActiveSince: at(0)}, f(0.05), time.Hour,
			Status{State: StateOK}, EventResolved},
		{"firing resolves without data", errorRule, Status{State: StateFiring, ActiveSince: at(0)}, nil, time.Hour,
			Status{State: StateOK}, EventResolved},
		{"an unknown state is treated as ok", errorRule, Status{State: "bogus"}, f(0.2), 0,
			Status{State: StatePending, ActiveSince: at(0)}, EventPending},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := t0.Add(tt.now)
			got, tr := Next(tt.in, tt.cur, Measurement{Value: tt.value, Query: q}, now)
			if !sameStatus(got, tt.want) {
				t.Errorf("status = %s, want %s", show(got), show(tt.want))
			}
			switch {
			case tt.wantTo == "" && tr != nil:
				t.Errorf("transition = %+v, want none", *tr)
			case tt.wantTo != "" && tr == nil:
				t.Errorf("no transition, want %s", tt.wantTo)
			case tr != nil:
				if tr.State != tt.wantTo || tr.Cause != CauseEvaluation || tr.Query != q || !tr.At.Equal(now) ||
					!sameValue(tr.Value, tt.value) {
					t.Errorf("transition = %+v, want %s at %s with the measured value and query", *tr, tt.wantTo, now)
				}
			}
		})
	}
}

// step is one evaluation in a sequence test.
type step struct {
	at     time.Duration
	value  *float64
	state  State
	events []EventState // transitions this evaluation records
}

// run feeds a sequence of measurements through Next.
func run(t *testing.T, in RuleInput, steps []step) {
	t.Helper()
	status := Status{State: StateOK}
	for i, s := range steps {
		var tr *Transition
		status, tr = Next(in, status, Measurement{Value: s.value}, t0.Add(s.at))
		var got []EventState
		if tr != nil {
			got = append(got, tr.State)
		}
		if status.State != s.state || !slices.Equal(got, s.events) {
			t.Fatalf("step %d (t+%s): state %s, events %v; want %s, %v", i, s.at, status.State, got, s.state, s.events)
		}
	}
}

// Flapping around the threshold never fires: each dip restarts the for clock.
func TestFlappingAroundTheThresholdNeverFires(t *testing.T) {
	half := 30 * time.Second
	run(t, errorRule, []step{
		{0, f(0.06), StatePending, []EventState{EventPending}},
		{half, f(0.06), StatePending, nil},
		{2 * half, f(0.04), StateOK, []EventState{EventResolved}}, // dips just before it would fire
		{3 * half, f(0.06), StatePending, []EventState{EventPending}},
		{4 * half, f(0.06), StatePending, nil},
		{5 * half, f(0.05), StateOK, []EventState{EventResolved}}, // the threshold itself is not a breach
		{6 * half, f(0.07), StatePending, []EventState{EventPending}},
		{7 * half, nil, StateOK, []EventState{EventResolved}}, // traffic stops
	})
}

// A sustained breach fires once, stays firing, and resolves once.
func TestSustainedBreachFiresOnceAndResolvesOnce(t *testing.T) {
	half := 30 * time.Second
	run(t, errorRule, []step{
		{0, f(0.01), StateOK, nil},
		{half, f(0.2), StatePending, []EventState{EventPending}},
		{2 * half, f(0.2), StatePending, nil},
		{3 * half, f(0.3), StateFiring, []EventState{EventFiring}},
		{4 * half, f(0.4), StateFiring, nil},
		{5 * half, f(0.06), StateFiring, nil}, // still above the threshold
		{6 * half, f(0.02), StateOK, []EventState{EventResolved}},
		{7 * half, f(0.02), StateOK, nil},
	})
}

// A rule that watches for missing traffic fires when the service goes silent.
func TestSilentServiceFiresARequestRateRule(t *testing.T) {
	silent := with(errorRule, func(r *RuleInput) {
		r.Signal, r.Comparator, r.Threshold, r.ForSeconds = SignalRequestRate, Below, 1, 30
	})
	half := 30 * time.Second
	run(t, silent, []step{
		{0, f(12), StateOK, nil},
		{half, nil, StatePending, []EventState{EventPending}},
		{2 * half, nil, StateFiring, []EventState{EventFiring}},
		{3 * half, f(10), StateOK, []EventState{EventResolved}},
	})
}

// TestReset covers a rule edited or disabled while pending or firing (AC-6.1):
// it returns to ok, and an active alert is resolved by the edit.
func TestReset(t *testing.T) {
	now := t0.Add(time.Hour)
	tests := []struct {
		name     string
		cur      Status
		resolves bool
	}{
		{"edited while firing", Status{State: StateFiring, ActiveSince: at(0)}, true},
		{"edited while pending", Status{State: StatePending, ActiveSince: at(0)}, true},
		{"edited while ok", Status{State: StateOK}, false},
	}
	for _, tt := range tests {
		got, tr := Reset(tt.cur, now)
		if !sameStatus(got, Status{State: StateOK}) {
			t.Errorf("%s: status = %s, want ok", tt.name, show(got))
		}
		if tt.resolves != (tr != nil) {
			t.Fatalf("%s: transition = %v, want one: %v", tt.name, tr, tt.resolves)
		}
		if tr != nil && (tr.State != EventResolved || tr.Cause != CauseRuleChanged || tr.Value != nil ||
			tr.Query != "" || !tr.At.Equal(now)) {
			t.Errorf("%s: transition = %+v, want resolved by rule_changed at %s, no value", tt.name, *tr, now)
		}
	}
}

// After an edit the rule starts over: a breach goes pending again, and must
// hold for the full (possibly new) for duration.
func TestEditedRuleStartsOver(t *testing.T) {
	status := Status{State: StateFiring, ActiveSince: at(0)}
	status, _ = Reset(status, t0.Add(10*time.Minute))
	longer := with(errorRule, func(r *RuleInput) { r.ForSeconds = 300 })

	status, tr := Next(longer, status, Measurement{Value: f(0.5)}, t0.Add(10*time.Minute+30*time.Second))
	if status.State != StatePending || tr == nil || tr.State != EventPending {
		t.Fatalf("after the edit: %s, %v; want pending", show(status), tr)
	}
	status, tr = Next(longer, status, Measurement{Value: f(0.5)}, t0.Add(14*time.Minute))
	if status.State != StatePending || tr != nil {
		t.Errorf("before the new for duration: %s, %v; want still pending", show(status), tr)
	}
	status, tr = Next(longer, status, Measurement{Value: f(0.5)}, t0.Add(15*time.Minute+30*time.Second))
	if status.State != StateFiring || tr == nil || tr.State != EventFiring {
		t.Errorf("after the new for duration: %s, %v; want firing", show(status), tr)
	}
}

func sameStatus(a, b Status) bool {
	if a.State != b.State || (a.ActiveSince == nil) != (b.ActiveSince == nil) {
		return false
	}
	return a.ActiveSince == nil || a.ActiveSince.Equal(*b.ActiveSince)
}

func sameValue(a, b *float64) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func show(s Status) string {
	if s.ActiveSince == nil {
		return string(s.State)
	}
	return string(s.State) + " since " + s.ActiveSince.Format(time.TimeOnly)
}
