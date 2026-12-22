// Package alerting evaluates threshold rules on service metrics (SPEC FR-6,
// ADR-0005). Rules live in PostgreSQL with their current state. Every 30 s
// the evaluator measures each enabled rule's signal in Prometheus and moves
// the rule through ok → pending → firing → ok, recording each transition.
//
// This file holds the domain types and the pure rules: validation, when a
// value breaches a rule, and the state machine itself.
package alerting

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Signal is what a rule watches: one of the service overview's RED metrics.
type Signal string

// The signals a rule can watch.
const (
	// SignalErrorRate is the share of responses with a 5xx status, 0 to 1.
	SignalErrorRate Signal = "error_rate"
	// SignalLatencyP95 is the 95th percentile of request duration, in seconds.
	SignalLatencyP95 Signal = "latency_p95"
	// SignalRequestRate is requests per second.
	SignalRequestRate Signal = "request_rate"
)

// Valid reports whether s is a known signal.
func (s Signal) Valid() bool {
	return s == SignalErrorRate || s == SignalLatencyP95 || s == SignalRequestRate
}

// Comparator says which side of the threshold breaches a rule.
type Comparator string

// The comparators a rule can use.
const (
	Above Comparator = ">"
	Below Comparator = "<"
)

// Valid reports whether c is a known comparator.
func (c Comparator) Valid() bool { return c == Above || c == Below }

// State is where a rule is in its state machine.
type State string

// A rule's states.
const (
	// StateOK: the condition does not hold.
	StateOK State = "ok"
	// StatePending: the condition holds, for less than the rule's for duration.
	StatePending State = "pending"
	// StateFiring: the condition has held for at least the for duration.
	StateFiring State = "firing"
)

// EventState is what a transition led to. A rule's return to ok is called
// resolved, as the alert it ends is.
type EventState string

// The states a transition can lead to.
const (
	EventPending  EventState = "pending"
	EventFiring   EventState = "firing"
	EventResolved EventState = "resolved"
)

// Cause says why a transition happened.
type Cause string

// The causes of a transition.
const (
	// CauseEvaluation: a measurement moved the rule.
	CauseEvaluation Cause = "evaluation"
	// CauseRuleChanged: an edit (including disabling) reset the rule to ok.
	CauseRuleChanged Cause = "rule_changed"
)

// Limits, mirrored by the CHECK constraints in migration 0004 and by the
// AlertRuleInput schema in openapi.yaml.
const (
	MaxNameLength    = 128
	MaxServiceLength = 256
	MinWindowSeconds = 60
	MaxWindowSeconds = 3600
	MaxForSeconds    = 3600
)

// RuleInput is what a user sets on a rule.
type RuleInput struct {
	Name    string `json:"name"`
	Service string `json:"service"` // the Prometheus label service_name
	Signal  Signal `json:"signal"`
	// Comparator and Threshold make the condition, for example "> 0.05".
	// An error rate is a 0-1 share, latency is in seconds, a request rate
	// is per second.
	Comparator Comparator `json:"comparator"`
	Threshold  float64    `json:"threshold"`
	// WindowSeconds is the range the signal is measured over (rate()'s
	// window). ForSeconds is how long the condition must hold before the
	// rule fires; 0 fires on the first breach.
	WindowSeconds int  `json:"window_seconds"`
	ForSeconds    int  `json:"for_seconds"`
	Enabled       bool `json:"enabled"`
}

// Window is the measurement window as a duration.
func (in RuleInput) Window() time.Duration { return time.Duration(in.WindowSeconds) * time.Second }

// For is the for duration as a duration.
func (in RuleInput) For() time.Duration { return time.Duration(in.ForSeconds) * time.Second }

// FieldError is one problem with one field of a RuleInput.
type FieldError struct {
	Field   string // the JSON field name, for example "window_seconds"
	Message string
}

// ValidationError lists every problem with a RuleInput, so the API can
// answer 400 invalid_argument with all of them at once (AC-6.3).
type ValidationError struct {
	Fields []FieldError
}

func (e *ValidationError) Error() string {
	parts := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		parts[i] = f.Field + " " + f.Message
	}
	return "invalid alert rule: " + strings.Join(parts, "; ")
}

// Validate checks in against the limits the database enforces. It returns
// a *ValidationError, or nil.
func (in RuleInput) Validate() error {
	var fields []FieldError
	add := func(field, format string, args ...any) {
		fields = append(fields, FieldError{Field: field, Message: fmt.Sprintf(format, args...)})
	}
	if !text(in.Name, MaxNameLength) {
		add("name", "must be 1 to %d bytes of printable text", MaxNameLength)
	}
	if !text(in.Service, MaxServiceLength) {
		add("service", "must be 1 to %d bytes of printable text", MaxServiceLength)
	}
	if !in.Signal.Valid() {
		add("signal", "must be one of error_rate, latency_p95, request_rate")
	}
	if !in.Comparator.Valid() {
		add("comparator", `must be ">" or "<"`)
	}
	switch {
	case math.IsNaN(in.Threshold) || math.IsInf(in.Threshold, 0) || in.Threshold < 0:
		add("threshold", "must be a finite number of at least 0")
	case in.Signal == SignalErrorRate && in.Threshold > 1:
		add("threshold", "must be at most 1 for error_rate, a 0-1 share")
	}
	if in.WindowSeconds < MinWindowSeconds || in.WindowSeconds > MaxWindowSeconds {
		add("window_seconds", "must be from %d to %d", MinWindowSeconds, MaxWindowSeconds)
	}
	if in.ForSeconds < 0 || in.ForSeconds > MaxForSeconds {
		add("for_seconds", "must be from 0 to %d", MaxForSeconds)
	}
	if len(fields) > 0 {
		return &ValidationError{Fields: fields}
	}
	return nil
}

// text reports whether s is non-blank, valid UTF-8 of at most limit bytes,
// without control characters.
func text(s string, limit int) bool {
	if strings.TrimSpace(s) == "" || len(s) > limit || !utf8.ValidString(s) {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

// Status is a rule's place in the state machine.
type Status struct {
	State State
	// ActiveSince is when the condition started to hold: set in pending and
	// firing, nil in ok.
	ActiveSince *time.Time
}

// Rule is a stored rule with its state.
type Rule struct {
	ID int64
	RuleInput
	Status
	// Version is bumped by every edit; an evaluation is saved only for the
	// version it evaluated.
	Version         int
	LastEvaluatedAt *time.Time
	LastError       string // why the last evaluation failed; empty after a success
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Measurement is a signal's value at one evaluation.
type Measurement struct {
	// Value is nil when Prometheus had no value: no requests in the window.
	Value *float64
	// Query is the PromQL that produced it, kept as evidence.
	Query string
}

// Transition is a change of state, recorded as an event.
type Transition struct {
	State EventState
	Cause Cause
	Value *float64 // the signal's value, nil when there was none
	Query string   // the PromQL behind Value; empty for an edit
	At    time.Time
}

// Event is a recorded transition.
type Event struct {
	ID       int64
	RuleID   int64
	RuleName string // the rule's name when it happened
	Service  string
	Transition
}

// AlertList selects which events a listing returns.
type AlertList string

// The listings of alerts.
const (
	// ListActive: for each rule pending or firing now, the transition that
	// put it there.
	ListActive AlertList = "active"
	// ListResolved: resolutions only.
	ListResolved AlertList = "resolved"
	// ListAll: every transition.
	ListAll AlertList = "all"
)

// EventCursor is a position in a listing ordered newest first: the last
// event of the previous page.
type EventCursor struct {
	ObservedAt time.Time
	ID         int64
}

// AlertFilter selects events, newest first.
type AlertFilter struct {
	State AlertList
	// From (inclusive) and To (exclusive) bound the observation time; zero
	// means unbounded, so an alert firing for days stays listed.
	From, To time.Time
	After    *EventCursor // continue after this event
	Limit    int
}

// Breached reports whether value meets the rule's condition. When there is
// no value (no requests in the window), a request rate counts as zero:
// a service that went silent has no traffic. An error rate or a latency
// cannot be judged without requests, so they are not breached.
func (in RuleInput) Breached(value *float64) bool {
	v := 0.0
	switch {
	case value != nil:
		v = *value
	case in.Signal != SignalRequestRate:
		return false
	}
	switch in.Comparator {
	case Above:
		return v > in.Threshold
	case Below:
		return v < in.Threshold
	}
	return false
}

// Next is the state machine: the status after measuring m at now, and the
// transition to record, or nil when the state stays the same.
//
//	ok      + breached     → pending (or firing at once when for is 0)
//	pending + breached     → firing once it has held for the for duration
//	pending + not breached → ok, resolved (a flap resets the for clock)
//	firing  + breached     → firing
//	firing  + not breached → ok, resolved
func Next(in RuleInput, cur Status, m Measurement, now time.Time) (Status, *Transition) {
	transition := func(to EventState) *Transition {
		return &Transition{State: to, Cause: CauseEvaluation, Value: m.Value, Query: m.Query, At: now}
	}
	if !in.Breached(m.Value) {
		if cur.State == StatePending || cur.State == StateFiring {
			return Status{State: StateOK}, transition(EventResolved)
		}
		return Status{State: StateOK}, nil
	}

	switch cur.State {
	case StatePending:
		since := now
		if cur.ActiveSince != nil {
			since = *cur.ActiveSince
		}
		if now.Sub(since) >= in.For() {
			return Status{State: StateFiring, ActiveSince: &since}, transition(EventFiring)
		}
		return Status{State: StatePending, ActiveSince: &since}, nil
	case StateFiring:
		return cur, nil
	}
	// ok (or a state this code does not know, treated as ok).
	since := now
	if in.ForSeconds == 0 {
		return Status{State: StateFiring, ActiveSince: &since}, transition(EventFiring)
	}
	return Status{State: StatePending, ActiveSince: &since}, transition(EventPending)
}

// Reset is what an edit does to a rule's state (the API contract: editing
// resets it to ok). An active rule is resolved, with no value, so its
// history does not end in an alert that never closed.
func Reset(cur Status, now time.Time) (Status, *Transition) {
	if cur.State == StatePending || cur.State == StateFiring {
		return Status{State: StateOK}, &Transition{State: EventResolved, Cause: CauseRuleChanged, At: now}
	}
	return Status{State: StateOK}, nil
}
