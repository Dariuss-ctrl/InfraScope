package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"infrascope/api/internal/alerting"
)

// The alerting store (alerting.Store, plus the rule CRUD the API uses).
// Every state change and its event commit together.

const ruleColumns = `id, name, service, signal, comparator, threshold, window_seconds, for_seconds, enabled,
	state, active_since, version, last_evaluated_at, COALESCE(last_error, ''), created_at, updated_at`

func scanRule(row pgx.Row) (alerting.Rule, error) {
	var (
		r                         alerting.Rule
		signal, comparator, state string
	)
	err := row.Scan(&r.ID, &r.Name, &r.Service, &signal, &comparator, &r.Threshold,
		&r.WindowSeconds, &r.ForSeconds, &r.Enabled,
		&state, &r.ActiveSince, &r.Version, &r.LastEvaluatedAt, &r.LastError, &r.CreatedAt, &r.UpdatedAt)
	r.Signal, r.Comparator, r.State = alerting.Signal(signal), alerting.Comparator(comparator), alerting.State(state)
	return r, err
}

func collectRules(rows pgx.Rows, err error) ([]alerting.Rule, error) {
	if err != nil {
		return nil, classify(err)
	}
	rules, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (alerting.Rule, error) { return scanRule(row) })
	return rules, classify(err)
}

// CreateRule stores a new rule in state ok.
func (db *DB) CreateRule(ctx context.Context, in alerting.RuleInput, now time.Time) (alerting.Rule, error) {
	if err := in.Validate(); err != nil {
		return alerting.Rule{}, err
	}
	rule, err := scanRule(db.pool.QueryRow(ctx, `
		INSERT INTO alert_rules (name, service, signal, comparator, threshold, window_seconds, for_seconds,
		                         enabled, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
		RETURNING `+ruleColumns,
		in.Name, in.Service, string(in.Signal), string(in.Comparator), in.Threshold,
		in.WindowSeconds, in.ForSeconds, in.Enabled, now))
	return rule, classify(err)
}

// Rule returns one rule; backend.ErrNotFound when there is none.
func (db *DB) Rule(ctx context.Context, id int64) (alerting.Rule, error) {
	rule, err := scanRule(db.pool.QueryRow(ctx, `SELECT `+ruleColumns+` FROM alert_rules WHERE id = $1`, id))
	return rule, classify(err)
}

// Rules returns every rule, ordered by name.
func (db *DB) Rules(ctx context.Context) ([]alerting.Rule, error) {
	return collectRules(db.pool.Query(ctx, `SELECT `+ruleColumns+` FROM alert_rules ORDER BY name, id`))
}

// EnabledRules implements alerting.Store.
func (db *DB) EnabledRules(ctx context.Context) ([]alerting.Rule, error) {
	return collectRules(db.pool.Query(ctx, `SELECT `+ruleColumns+` FROM alert_rules WHERE enabled ORDER BY id`))
}

// UpdateRule replaces a rule's settings. As the API contract says, an edit
// resets the rule to ok: a pending or firing rule is resolved, and that is
// recorded under the name and service the alert had. The version bump
// makes an evaluation already under way discard its result.
func (db *DB) UpdateRule(ctx context.Context, id int64, in alerting.RuleInput, now time.Time) (alerting.Rule, error) {
	if err := in.Validate(); err != nil {
		return alerting.Rule{}, err
	}
	var rule alerting.Rule
	err := pgx.BeginFunc(ctx, db.pool, func(tx pgx.Tx) error {
		var (
			name, service, state string
			activeSince          *time.Time
		)
		if err := tx.QueryRow(ctx,
			`SELECT name, service, state, active_since FROM alert_rules WHERE id = $1 FOR UPDATE`, id,
		).Scan(&name, &service, &state, &activeSince); err != nil {
			return err
		}
		_, transition := alerting.Reset(alerting.Status{State: alerting.State(state), ActiveSince: activeSince}, now)

		var err error
		rule, err = scanRule(tx.QueryRow(ctx, `
			UPDATE alert_rules
			SET name = $2, service = $3, signal = $4, comparator = $5, threshold = $6,
			    window_seconds = $7, for_seconds = $8, enabled = $9,
			    state = 'ok', active_since = NULL, version = version + 1,
			    last_evaluated_at = NULL, last_error = NULL, updated_at = $10
			WHERE id = $1
			RETURNING `+ruleColumns,
			id, in.Name, in.Service, string(in.Signal), string(in.Comparator), in.Threshold,
			in.WindowSeconds, in.ForSeconds, in.Enabled, now))
		if err != nil || transition == nil {
			return err
		}
		return insertEvent(ctx, tx, id, name, service, *transition)
	})
	return rule, classify(err)
}

// DeleteRule deletes a rule and its history; backend.ErrNotFound when there
// is no such rule.
func (db *DB) DeleteRule(ctx context.Context, id int64) error {
	tag, err := db.pool.Exec(ctx, `DELETE FROM alert_rules WHERE id = $1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		err = pgx.ErrNoRows
	}
	return classify(err)
}

// SaveEvaluation implements alerting.Store.
func (db *DB) SaveEvaluation(ctx context.Context, e alerting.Evaluation) (bool, error) {
	saved := false
	err := pgx.BeginFunc(ctx, db.pool, func(tx pgx.Tx) error {
		var name, service string
		err := tx.QueryRow(ctx, `
			UPDATE alert_rules
			SET state = $3, active_since = $4, last_evaluated_at = $5, last_error = NULL
			WHERE id = $1 AND version = $2
			RETURNING name, service`,
			e.RuleID, e.Version, string(e.Status.State), e.Status.ActiveSince, e.EvaluatedAt,
		).Scan(&name, &service)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // edited or deleted meanwhile: store nothing
		}
		if err != nil {
			return err
		}
		if e.Transition != nil {
			if err := insertEvent(ctx, tx, e.RuleID, name, service, *e.Transition); err != nil {
				return err
			}
		}
		saved = true
		return nil
	})
	if err != nil {
		return false, classify(err)
	}
	return saved, nil
}

// SaveEvaluationError implements alerting.Store. A rule edited or deleted
// meanwhile is left alone.
func (db *DB) SaveEvaluationError(ctx context.Context, ruleID int64, version int, message string, _ time.Time) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE alert_rules SET last_error = $3 WHERE id = $1 AND version = $2`, ruleID, version, message)
	return classify(err)
}

const eventColumns = `e.id, e.rule_id, e.rule_name, e.service, e.state, e.cause, e.value, e.query, e.observed_at`

func collectEvents(rows pgx.Rows, err error) ([]alerting.Event, error) {
	if err != nil {
		return nil, classify(err)
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (alerting.Event, error) {
		var (
			ev           alerting.Event
			state, cause string
		)
		err := row.Scan(&ev.ID, &ev.RuleID, &ev.RuleName, &ev.Service, &state, &cause, &ev.Value, &ev.Query, &ev.At)
		ev.State, ev.Cause = alerting.EventState(state), alerting.Cause(cause)
		return ev, err
	})
	return events, classify(err)
}

// RuleEvents returns a rule's recorded transitions, newest first, at most
// limit of them.
func (db *DB) RuleEvents(ctx context.Context, ruleID int64, limit int) ([]alerting.Event, error) {
	return collectEvents(db.pool.Query(ctx, `
		SELECT `+eventColumns+`
		FROM alert_events e
		WHERE e.rule_id = $1
		ORDER BY e.observed_at DESC, e.id DESC
		LIMIT $2`, ruleID, limit))
}

// Alerts lists events newest first. The active listing is, for each rule
// pending or firing now, its latest transition: the one that put it there.
// Pages are keyed on (observed_at, id), the listing's order, because an edit
// can record an event with a later id but an earlier time than an
// evaluation that was already running.
func (db *DB) Alerts(ctx context.Context, f alerting.AlertFilter) ([]alerting.Event, error) {
	var (
		conds []string
		args  []any
	)
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	source := "alert_events e"
	switch f.State {
	case alerting.ListActive:
		source = `alert_rules r CROSS JOIN LATERAL (
			SELECT * FROM alert_events x WHERE x.rule_id = r.id
			ORDER BY x.observed_at DESC, x.id DESC LIMIT 1) e`
		conds = append(conds, "r.state <> 'ok'", "e.state <> 'resolved'")
	case alerting.ListResolved:
		conds = append(conds, "e.state = 'resolved'")
	case alerting.ListAll:
	default:
		return nil, fmt.Errorf("postgres: unknown alert listing %q", f.State)
	}
	if !f.From.IsZero() {
		conds = append(conds, "e.observed_at >= "+arg(f.From))
	}
	if !f.To.IsZero() {
		conds = append(conds, "e.observed_at < "+arg(f.To))
	}
	if c := f.After; c != nil {
		conds = append(conds, "(e.observed_at, e.id) < ("+arg(c.ObservedAt)+", "+arg(c.ID)+")")
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}
	return collectEvents(db.pool.Query(ctx,
		"SELECT "+eventColumns+" FROM "+source+" "+where+
			" ORDER BY e.observed_at DESC, e.id DESC LIMIT "+arg(f.Limit), args...))
}

func insertEvent(ctx context.Context, tx pgx.Tx, ruleID int64, name, service string, t alerting.Transition) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO alert_events (rule_id, rule_name, service, state, cause, value, query, observed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		ruleID, name, service, string(t.State), string(t.Cause), t.Value, t.Query, t.At)
	return err
}
