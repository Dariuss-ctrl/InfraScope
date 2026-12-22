//go:build integration

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"infrascope/api/internal/alerting"
	"infrascope/api/internal/backend"
)

var alertT0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func alertRuleInput(name string) alerting.RuleInput {
	return alerting.RuleInput{
		Name: name, Service: "checkout", Signal: alerting.SignalErrorRate,
		Comparator: alerting.Above, Threshold: 0.05, WindowSeconds: 300, ForSeconds: 60, Enabled: true,
	}
}

func migrated(t *testing.T) *DB {
	t.Helper()
	db := open(t)
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

func value(v float64) *float64 { return &v }

func TestAlertRuleCRUD(t *testing.T) {
	ctx := context.Background()
	db := migrated(t)

	created, err := db.CreateRule(ctx, alertRuleInput("crud: errors"), alertT0)
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}
	if created.ID == 0 || created.State != alerting.StateOK || created.Version != 1 ||
		created.ActiveSince != nil || created.LastEvaluatedAt != nil || !created.CreatedAt.Equal(alertT0) {
		t.Errorf("created = %+v, want a new rule in state ok, version 1", created)
	}

	got, err := db.Rule(ctx, created.ID)
	if err != nil || got.RuleInput != created.RuleInput {
		t.Errorf("Rule = %+v, %v; want %+v", got.RuleInput, err, created.RuleInput)
	}

	second, err := db.CreateRule(ctx, alertRuleInput("crud: another"), alertT0)
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}
	rules, err := db.Rules(ctx)
	if err != nil {
		t.Fatalf("Rules: %v", err)
	}
	pos := map[int64]int{}
	for i, r := range rules {
		pos[r.ID] = i
	}
	if pos[second.ID] > pos[created.ID] {
		t.Errorf("Rules is not ordered by name: %q listed after %q", second.Name, created.Name)
	}

	edit := alertRuleInput("crud: renamed")
	edit.Enabled = false
	updated, err := db.UpdateRule(ctx, created.ID, edit, alertT0.Add(time.Minute))
	if err != nil {
		t.Fatalf("UpdateRule: %v", err)
	}
	if updated.Name != "crud: renamed" || updated.Enabled || updated.Version != 2 || !updated.UpdatedAt.Equal(alertT0.Add(time.Minute)) {
		t.Errorf("updated = %+v, want renamed, disabled, version 2", updated)
	}

	if err := db.DeleteRule(ctx, created.ID); err != nil {
		t.Fatalf("DeleteRule: %v", err)
	}
	for name, err := range map[string]error{
		"Rule":       func() error { _, err := db.Rule(ctx, created.ID); return err }(),
		"UpdateRule": func() error { _, err := db.UpdateRule(ctx, created.ID, edit, alertT0); return err }(),
		"DeleteRule": db.DeleteRule(ctx, created.ID),
	} {
		if !errors.Is(err, backend.ErrNotFound) {
			t.Errorf("%s of a deleted rule = %v, want backend.ErrNotFound", name, err)
		}
	}
}

// Invalid input is refused with every problem listed, before the database
// sees it; the CHECK constraints back that up for anything that skips it.
func TestInvalidRulesAreRefused(t *testing.T) {
	ctx := context.Background()
	db := migrated(t)
	bad := alertRuleInput("")
	bad.Threshold = 2 // above 1 for an error rate
	bad.WindowSeconds = 10

	var verr *alerting.ValidationError
	if _, err := db.CreateRule(ctx, bad, alertT0); !errors.As(err, &verr) || len(verr.Fields) != 3 {
		t.Errorf("CreateRule(bad) = %v, want a ValidationError for name, threshold and window_seconds", err)
	}
	good, err := db.CreateRule(ctx, alertRuleInput("invalid: target"), alertT0)
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}
	if _, err := db.UpdateRule(ctx, good.ID, bad, alertT0); !errors.As(err, &verr) {
		t.Errorf("UpdateRule(bad) = %v, want a ValidationError", err)
	}
	for _, stmt := range []string{
		`UPDATE alert_rules SET threshold = 'NaN' WHERE id = $1`,
		`UPDATE alert_rules SET threshold = 1.5 WHERE id = $1`,  // error_rate above 1
		`UPDATE alert_rules SET state = 'firing' WHERE id = $1`, // firing without active_since
		`UPDATE alert_rules SET for_seconds = 4000 WHERE id = $1`,
	} {
		if _, err := db.pool.Exec(ctx, stmt, good.ID); err == nil {
			t.Errorf("%s: accepted, want a CHECK violation", stmt)
		}
	}
}

// An evaluation and its event commit together, and the state survives a
// new connection pool, as it would an API restart.
func TestEvaluationsPersistStateAndHistory(t *testing.T) {
	ctx := context.Background()
	db := migrated(t)
	rule, err := db.CreateRule(ctx, alertRuleInput("persist: errors"), alertT0)
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}
	since := alertT0.Add(time.Minute)
	steps := []alerting.Evaluation{
		{Status: alerting.Status{State: alerting.StatePending, ActiveSince: &since}, EvaluatedAt: since,
			Transition: &alerting.Transition{State: alerting.EventPending, Cause: alerting.CauseEvaluation,
				Value: value(0.2), Query: "q", At: since}},
		{Status: alerting.Status{State: alerting.StatePending, ActiveSince: &since}, EvaluatedAt: since.Add(30 * time.Second)},
		{Status: alerting.Status{State: alerting.StateFiring, ActiveSince: &since}, EvaluatedAt: since.Add(time.Minute),
			Transition: &alerting.Transition{State: alerting.EventFiring, Cause: alerting.CauseEvaluation,
				Value: value(0.3), Query: "q", At: since.Add(time.Minute)}},
	}
	for i, e := range steps {
		e.RuleID, e.Version = rule.ID, rule.Version
		if saved, err := db.SaveEvaluation(ctx, e); err != nil || !saved {
			t.Fatalf("SaveEvaluation %d = %v, %v; want saved", i, saved, err)
		}
	}
	if err := db.SaveEvaluationError(ctx, rule.ID, rule.Version, "prometheus down", since.Add(90*time.Second)); err != nil {
		t.Fatalf("SaveEvaluationError: %v", err)
	}

	restarted := migrated(t) // a fresh pool: nothing is kept in memory
	got, err := restarted.Rule(ctx, rule.ID)
	if err != nil {
		t.Fatalf("Rule: %v", err)
	}
	if got.State != alerting.StateFiring || got.ActiveSince == nil || !got.ActiveSince.Equal(since) ||
		got.LastEvaluatedAt == nil || !got.LastEvaluatedAt.Equal(since.Add(time.Minute)) || got.LastError != "prometheus down" {
		t.Errorf("after a restart: state %s since %v, evaluated %v, error %q; want firing since %s, the last save, the error",
			got.State, got.ActiveSince, got.LastEvaluatedAt, got.LastError, since)
	}

	events, err := restarted.RuleEvents(ctx, rule.ID, 10)
	if err != nil {
		t.Fatalf("RuleEvents: %v", err)
	}
	if len(events) != 2 || events[0].State != alerting.EventFiring || events[1].State != alerting.EventPending ||
		events[0].RuleName != "persist: errors" || events[0].Service != "checkout" ||
		events[0].Value == nil || *events[0].Value != 0.3 || events[0].Query != "q" {
		t.Errorf("events = %+v, want firing then pending, newest first, with their values and query", events)
	}

	// The next success clears the error.
	ok := alerting.Evaluation{RuleID: rule.ID, Version: rule.Version,
		Status: alerting.Status{State: alerting.StateFiring, ActiveSince: &since}, EvaluatedAt: since.Add(2 * time.Minute)}
	if _, err := db.SaveEvaluation(ctx, ok); err != nil {
		t.Fatalf("SaveEvaluation: %v", err)
	}
	if got, _ := db.Rule(ctx, rule.ID); got.LastError != "" {
		t.Errorf("last error after a success = %q, want empty", got.LastError)
	}
}

// Editing a firing rule resolves its alert under the old name and resets it,
// and an evaluation of the old version that finishes afterwards is dropped.
func TestEditWhileFiringResolvesAndWinsOverAStaleEvaluation(t *testing.T) {
	ctx := context.Background()
	db := migrated(t)
	rule, err := db.CreateRule(ctx, alertRuleInput("edit: errors"), alertT0)
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}
	since := alertT0.Add(time.Minute)
	firing := alerting.Evaluation{RuleID: rule.ID, Version: rule.Version,
		Status: alerting.Status{State: alerting.StateFiring, ActiveSince: &since}, EvaluatedAt: since,
		Transition: &alerting.Transition{State: alerting.EventFiring, Cause: alerting.CauseEvaluation,
			Value: value(0.4), Query: "q", At: since}}
	if _, err := db.SaveEvaluation(ctx, firing); err != nil {
		t.Fatalf("SaveEvaluation: %v", err)
	}

	editedAt := alertT0.Add(10 * time.Minute)
	edited, err := db.UpdateRule(ctx, rule.ID, alertRuleInput("edit: renamed"), editedAt)
	if err != nil {
		t.Fatalf("UpdateRule: %v", err)
	}
	if edited.State != alerting.StateOK || edited.ActiveSince != nil || edited.LastEvaluatedAt != nil || edited.Version != 2 {
		t.Errorf("edited = %+v, want ok, never evaluated, version 2", edited)
	}

	// An evaluation that read version 1 before the edit, saved after it.
	stale := firing
	stale.Transition = nil
	stale.EvaluatedAt = editedAt.Add(time.Second)
	if saved, err := db.SaveEvaluation(ctx, stale); err != nil || saved {
		t.Errorf("stale SaveEvaluation = %v, %v; want not saved", saved, err)
	}
	if err := db.SaveEvaluationError(ctx, rule.ID, 1, "stale failure", editedAt); err != nil {
		t.Fatalf("stale SaveEvaluationError: %v", err)
	}
	if got, _ := db.Rule(ctx, rule.ID); got.State != alerting.StateOK || got.LastError != "" {
		t.Errorf("after stale saves: state %s, error %q; want ok and no error", got.State, got.LastError)
	}

	events, err := db.RuleEvents(ctx, rule.ID, 10)
	if err != nil {
		t.Fatalf("RuleEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %+v, want firing then its resolution", events)
	}
	resolved := events[0]
	if resolved.State != alerting.EventResolved || resolved.Cause != alerting.CauseRuleChanged ||
		resolved.RuleName != "edit: errors" || resolved.Value != nil || resolved.Query != "" || !resolved.At.Equal(editedAt) {
		t.Errorf("resolution = %+v, want resolved by rule_changed under the old name, no value, at the edit", resolved)
	}

	// Editing a rule that is ok records nothing more.
	if _, err := db.UpdateRule(ctx, rule.ID, alertRuleInput("edit: again"), editedAt.Add(time.Minute)); err != nil {
		t.Fatalf("UpdateRule: %v", err)
	}
	if events, _ := db.RuleEvents(ctx, rule.ID, 10); len(events) != 2 {
		t.Errorf("an edit while ok added events: %+v", events)
	}
}

func TestDeletingARuleDeletesItsHistoryAndOnlyEnabledRulesAreEvaluated(t *testing.T) {
	ctx := context.Background()
	db := migrated(t)
	on, err := db.CreateRule(ctx, alertRuleInput("enabled: on"), alertT0)
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}
	offInput := alertRuleInput("enabled: off")
	offInput.Enabled = false
	off, err := db.CreateRule(ctx, offInput, alertT0)
	if err != nil {
		t.Fatalf("CreateRule: %v", err)
	}

	enabled, err := db.EnabledRules(ctx)
	if err != nil {
		t.Fatalf("EnabledRules: %v", err)
	}
	ids := map[int64]bool{}
	for _, r := range enabled {
		ids[r.ID] = true
	}
	if !ids[on.ID] || ids[off.ID] {
		t.Errorf("EnabledRules has %v; want %d and not %d", ids, on.ID, off.ID)
	}

	since := alertT0.Add(time.Minute)
	if _, err := db.SaveEvaluation(ctx, alerting.Evaluation{RuleID: on.ID, Version: on.Version,
		Status: alerting.Status{State: alerting.StatePending, ActiveSince: &since}, EvaluatedAt: since,
		Transition: &alerting.Transition{State: alerting.EventPending, Cause: alerting.CauseEvaluation, At: since}}); err != nil {
		t.Fatalf("SaveEvaluation: %v", err)
	}
	if err := db.DeleteRule(ctx, on.ID); err != nil {
		t.Fatalf("DeleteRule: %v", err)
	}
	var left int
	if err := db.pool.QueryRow(ctx, `SELECT count(*) FROM alert_events WHERE rule_id = $1`, on.ID).Scan(&left); err != nil || left != 0 {
		t.Errorf("events left after delete = %d, %v; want 0", left, err)
	}
	// An evaluation that finishes after the delete stores nothing.
	if saved, err := db.SaveEvaluation(ctx, alerting.Evaluation{RuleID: on.ID, Version: on.Version,
		Status: alerting.Status{State: alerting.StateOK}, EvaluatedAt: since}); err != nil || saved {
		t.Errorf("SaveEvaluation of a deleted rule = %v, %v; want not saved", saved, err)
	}
}
