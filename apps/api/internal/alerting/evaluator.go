package alerting

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
)

// DefaultInterval is how often rules are evaluated (SPEC FR-6).
const DefaultInterval = 30 * time.Second

// maxErrorLength bounds the evaluation error kept on a rule.
const maxErrorLength = 1024

// Store is where rules and their history live (PostgreSQL in production).
type Store interface {
	// EnabledRules returns every enabled rule with its current state.
	EnabledRules(ctx context.Context) ([]Rule, error)
	// SaveEvaluation stores a rule's new status and, when e.Transition is
	// set, appends it as an event, in one transaction. It reports false,
	// and stores nothing, when the rule no longer has e.Version: it was
	// edited or deleted while it was being evaluated.
	SaveEvaluation(ctx context.Context, e Evaluation) (saved bool, err error)
	// SaveEvaluationError records why the rule at version could not be
	// evaluated, leaving its state as it was.
	SaveEvaluationError(ctx context.Context, ruleID int64, version int, message string, at time.Time) error
}

// Metrics measures a signal (Prometheus in production).
type Metrics interface {
	// Measure returns the signal's value for service over window, at at.
	Measure(ctx context.Context, signal Signal, service string, window time.Duration, at time.Time) (Measurement, error)
}

// Evaluation is the outcome of evaluating one rule.
type Evaluation struct {
	RuleID      int64
	Version     int // the rule version that was evaluated
	Status      Status
	EvaluatedAt time.Time
	Transition  *Transition // nil when the state did not change
}

// Evaluator evaluates every enabled rule on a ticker. It runs inside the API
// as a goroutine (ADR-0005). It assumes a single API instance: two would
// evaluate every rule twice.
type Evaluator struct {
	Store    Store
	Metrics  Metrics
	Logger   *slog.Logger
	Now      func() time.Time // defaults to time.Now
	Interval time.Duration    // defaults to DefaultInterval

	lastTick atomic.Int64 // Unix nanoseconds of the last tick that loaded its rules; 0 = none yet
}

// EvaluatorStatus says when rules were last evaluated, so a stopped
// evaluator is visible (ADR-0005) instead of silently firing nothing.
type EvaluatorStatus struct {
	LastEvaluation *time.Time // nil until the first tick has loaded its rules
	Interval       time.Duration
}

// Status reports the last evaluation and the interval. It is safe to call
// while the evaluator runs.
func (e *Evaluator) Status() EvaluatorStatus {
	s := EvaluatorStatus{Interval: e.interval()}
	if n := e.lastTick.Load(); n != 0 {
		t := time.Unix(0, n).UTC()
		s.LastEvaluation = &t
	}
	return s
}

func (e *Evaluator) defaults() {
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.Logger == nil {
		e.Logger = slog.Default()
	}
}

// interval is Interval or its default. Interval is never written after
// construction, so Status can read it while Run is going.
func (e *Evaluator) interval() time.Duration {
	if e.Interval <= 0 {
		return DefaultInterval
	}
	return e.Interval
}

// Run evaluates at once, then every Interval until ctx is cancelled.
func (e *Evaluator) Run(ctx context.Context) {
	e.defaults()
	e.Tick(ctx)
	ticker := time.NewTicker(e.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.Tick(ctx)
		}
	}
}

// Tick evaluates every enabled rule once, at one instant, and returns how
// many evaluations were saved. Rules are evaluated one after another: one
// instant query each, so a tick stays short for any sensible number of
// rules. A rule whose measurement fails keeps its state and records the
// error; the others carry on.
func (e *Evaluator) Tick(ctx context.Context) int {
	e.defaults()
	rules, err := e.Store.EnabledRules(ctx)
	if err != nil {
		e.Logger.WarnContext(ctx, "alerting: loading rules", "error", err)
		return 0
	}
	now := e.Now()
	saved := 0
	for _, rule := range rules {
		if ctx.Err() != nil {
			break
		}
		if e.evaluate(ctx, rule, now) {
			saved++
		}
	}
	// The tick ran, even if a rule's measurement failed: that failure is on
	// the rule (last_error), not a stopped evaluator.
	e.lastTick.Store(now.UnixNano())
	return saved
}

// evaluate measures one rule, moves it through the state machine and saves
// the result. It reports whether the result was saved.
func (e *Evaluator) evaluate(ctx context.Context, rule Rule, now time.Time) bool {
	attrs := []any{"rule", rule.ID, "rule_name", rule.Name, "service", rule.Service, "signal", rule.Signal}

	m, err := e.Metrics.Measure(ctx, rule.Signal, rule.Service, rule.Window(), now)
	if err != nil {
		e.Logger.WarnContext(ctx, "alerting: measuring rule", append(attrs, "error", err)...)
		message := err.Error()
		if len(message) > maxErrorLength {
			// A cut can split a multi-byte character, which PostgreSQL's
			// text type refuses.
			message = strings.ToValidUTF8(message[:maxErrorLength], "")
		}
		if err := e.Store.SaveEvaluationError(ctx, rule.ID, rule.Version, message, now); err != nil {
			e.Logger.WarnContext(ctx, "alerting: storing evaluation error", append(attrs, "error", err)...)
		}
		return false
	}

	status, transition := Next(rule.RuleInput, rule.Status, m, now)
	ok, err := e.Store.SaveEvaluation(ctx, Evaluation{
		RuleID: rule.ID, Version: rule.Version, Status: status, EvaluatedAt: now, Transition: transition,
	})
	switch {
	case err != nil:
		e.Logger.WarnContext(ctx, "alerting: storing evaluation", append(attrs, "error", err)...)
		return false
	case !ok:
		// Edited or deleted meanwhile: the edit already set the state.
		e.Logger.InfoContext(ctx, "alerting: rule changed during evaluation; result discarded", attrs...)
		return false
	}

	if transition != nil {
		attrs = append(attrs, "state", transition.State, "comparator", rule.Comparator,
			"threshold", rule.Threshold, "for_seconds", rule.ForSeconds)
		if transition.Value != nil {
			attrs = append(attrs, "value", *transition.Value)
		}
		if transition.State == EventFiring {
			e.Logger.WarnContext(ctx, "alert firing", attrs...)
		} else {
			e.Logger.InfoContext(ctx, "alert "+string(transition.State), attrs...)
		}
	}
	return true
}
