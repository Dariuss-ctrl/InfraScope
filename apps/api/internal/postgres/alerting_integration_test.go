//go:build integration

package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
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

// Listings: active is each pending or firing rule's latest transition,
// resolved is resolutions only, and pages follow (observed_at, id) even
// when two events share a time.
func TestAlertListings(t *testing.T) {
	ctx := context.Background()
	db := migrated(t)
	base := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) // after every other test's events
	newRule := func(name string) alerting.Rule {
		r, err := db.CreateRule(ctx, alertRuleInput(name), base)
		if err != nil {
			t.Fatalf("CreateRule: %v", err)
		}
		return r
	}
	save := func(r alerting.Rule, state alerting.State, ev alerting.EventState, at time.Time) {
		t.Helper()
		since := base
		st := alerting.Status{State: state, ActiveSince: &since}
		if state == alerting.StateOK {
			st.ActiveSince = nil
		}
		if _, err := db.SaveEvaluation(ctx, alerting.Evaluation{RuleID: r.ID, Version: r.Version, Status: st, EvaluatedAt: at,
			Transition: &alerting.Transition{State: ev, Cause: alerting.CauseEvaluation, Value: value(0.2), Query: "q", At: at}}); err != nil {
			t.Fatalf("SaveEvaluation: %v", err)
		}
	}
	firing, pending, recovered := newRule("list: firing"), newRule("list: pending"), newRule("list: recovered")
	save(firing, alerting.StatePending, alerting.EventPending, base.Add(1*time.Minute))
	save(firing, alerting.StateFiring, alerting.EventFiring, base.Add(2*time.Minute))
	save(recovered, alerting.StateFiring, alerting.EventFiring, base.Add(2*time.Minute)) // same time as firing's
	save(recovered, alerting.StateOK, alerting.EventResolved, base.Add(3*time.Minute))
	save(pending, alerting.StatePending, alerting.EventPending, base.Add(4*time.Minute))

	list := func(f alerting.AlertFilter) []string {
		t.Helper()
		if f.Limit == 0 {
			f.Limit = 100
		}
		if f.From.IsZero() {
			f.From = base // ignore other tests' events
		}
		events, err := db.Alerts(ctx, f)
		if err != nil {
			t.Fatalf("Alerts(%+v): %v", f, err)
		}
		var out []string
		for _, ev := range events {
			out = append(out, strings.TrimPrefix(ev.RuleName, "list: ")+" "+string(ev.State))
		}
		return out
	}
	check := func(name string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}

	check("active", list(alerting.AlertFilter{State: alerting.ListActive}),
		[]string{"pending pending", "firing firing"})
	check("resolved", list(alerting.AlertFilter{State: alerting.ListResolved}),
		[]string{"recovered resolved"})
	all := list(alerting.AlertFilter{State: alerting.ListAll})
	if len(all) != 5 || all[0] != "pending pending" || all[4] != "firing pending" {
		t.Errorf("all = %v, want the five transitions newest first", all)
	}
	check("all before minute 3", list(alerting.AlertFilter{State: alerting.ListAll, To: base.Add(3 * time.Minute)})[2:],
		[]string{"firing pending"})

	// Page through everything two at a time: no event lost or repeated,
	// including the two that share minute 2.
	var paged []string
	f := alerting.AlertFilter{State: alerting.ListAll, From: base, Limit: 2}
	for range 5 {
		events, err := db.Alerts(ctx, f)
		if err != nil {
			t.Fatalf("Alerts: %v", err)
		}
		for _, ev := range events {
			paged = append(paged, strings.TrimPrefix(ev.RuleName, "list: ")+" "+string(ev.State))
		}
		if len(events) < 2 {
			break
		}
		last := events[len(events)-1]
		f.After = &alerting.EventCursor{ObservedAt: last.At, ID: last.ID}
	}
	check("paged", paged, all)

	// Deleting the firing rule takes it out of the active listing.
	if err := db.DeleteRule(ctx, firing.ID); err != nil {
		t.Fatalf("DeleteRule: %v", err)
	}
	check("active after delete", list(alerting.AlertFilter{State: alerting.ListActive}), []string{"pending pending"})

	if _, err := db.Alerts(ctx, alerting.AlertFilter{State: "bogus", Limit: 1}); err == nil {
		t.Error("Alerts accepted an unknown listing")
	}
}
