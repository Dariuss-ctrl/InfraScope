package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"infrascope/api/internal/alerting"
	"infrascope/api/internal/auth"
)

// AlertStore stores alert rules and their history (*postgres.DB).
type AlertStore interface {
	Rules(ctx context.Context) ([]alerting.Rule, error)
	Rule(ctx context.Context, id int64) (alerting.Rule, error)
	CreateRule(ctx context.Context, in alerting.RuleInput, now time.Time) (alerting.Rule, error)
	UpdateRule(ctx context.Context, id int64, in alerting.RuleInput, now time.Time) (alerting.Rule, error)
	DeleteRule(ctx context.Context, id int64) error
	Alerts(ctx context.Context, f alerting.AlertFilter) ([]alerting.Event, error)
}

// AlertEvaluator reports when rules were last evaluated (*alerting.Evaluator).
type AlertEvaluator interface {
	Status() alerting.EvaluatorStatus
}

// maxRuleBody bounds an alert rule request body.
const maxRuleBody = 4 << 10

// ruleFields are the fields of AlertRuleInput in openapi.yaml.
var ruleFields = []string{"name", "service", "signal", "comparator", "threshold", "window_seconds", "for_seconds", "enabled"}

func (a *api) listAlertRules(w http.ResponseWriter, r *http.Request) {
	if err := parseQuery(r).err(); err != nil {
		a.fail(w, r, err, database)
		return
	}
	rules, err := a.alerts.Rules(r.Context())
	if err != nil {
		a.fail(w, r, err, database)
		return
	}
	out := struct {
		Rules []alertRuleJSON `json:"rules"`
	}{Rules: make([]alertRuleJSON, 0, len(rules))}
	for _, rule := range rules {
		out.Rules = append(out.Rules, toAlertRuleJSON(rule))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) createAlertRule(w http.ResponseWriter, r *http.Request) {
	if err := parseQuery(r).err(); err != nil {
		a.fail(w, r, err, database)
		return
	}
	in, err := decodeRuleInput(w, r)
	if err != nil {
		a.fail(w, r, err, database)
		return
	}
	rule, err := a.alerts.CreateRule(r.Context(), in, a.now().UTC())
	if err != nil {
		a.fail(w, r, err, database)
		return
	}
	a.logRuleChange(r, "alert rule created", rule)
	w.Header().Set("Location", "/api/v1/alert-rules/"+strconv.FormatInt(rule.ID, 10))
	writeJSON(w, http.StatusCreated, toAlertRuleJSON(rule))
}

func (a *api) getAlertRule(w http.ResponseWriter, r *http.Request) {
	q := parseQuery(r)
	id := pathRuleID(q, r)
	if err := q.err(); err != nil {
		a.fail(w, r, err, database)
		return
	}
	rule, err := a.alerts.Rule(r.Context(), id)
	if err != nil {
		a.fail(w, r, err, database)
		return
	}
	writeJSON(w, http.StatusOK, toAlertRuleJSON(rule))
}

// updateAlertRule replaces a rule. The store resets it to ok and resolves an
// alert it had active, as the contract says.
func (a *api) updateAlertRule(w http.ResponseWriter, r *http.Request) {
	q := parseQuery(r)
	id := pathRuleID(q, r)
	if err := q.err(); err != nil {
		a.fail(w, r, err, database)
		return
	}
	in, err := decodeRuleInput(w, r)
	if err != nil {
		a.fail(w, r, err, database)
		return
	}
	rule, err := a.alerts.UpdateRule(r.Context(), id, in, a.now().UTC())
	if err != nil {
		a.fail(w, r, err, database)
		return
	}
	a.logRuleChange(r, "alert rule updated", rule)
	writeJSON(w, http.StatusOK, toAlertRuleJSON(rule))
}

func (a *api) deleteAlertRule(w http.ResponseWriter, r *http.Request) {
	q := parseQuery(r)
	id := pathRuleID(q, r)
	if err := q.err(); err != nil {
		a.fail(w, r, err, database)
		return
	}
	if err := a.alerts.DeleteRule(r.Context(), id); err != nil {
		a.fail(w, r, err, database)
		return
	}
	a.logger.InfoContext(r.Context(), "alert rule deleted", "rule", id, "user", username(r))
	w.WriteHeader(http.StatusNoContent)
}

// listAlerts lists alert transitions newest first. Without from and to the
// range is unbounded, so an alert that has been firing for days is listed.
func (a *api) listAlerts(w http.ResponseWriter, r *http.Request) {
	q := parseQuery(r, "state", "from", "to", "limit", "cursor")
	f := alerting.AlertFilter{
		State: alerting.AlertList(q.enum("state", string(alerting.ListActive),
			string(alerting.ListActive), string(alerting.ListResolved), string(alerting.ListAll))),
	}
	limit := q.integer("limit", defaultLimit, 1, maxLimit)
	f.From, _ = q.timestamp("from", time.Time{})
	f.To, _ = q.timestamp("to", time.Time{})
	if !f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To) {
		q.fail("from", "must be before to")
	}
	if c := q.cursor(); c != "" {
		cur, ok := decodeEventCursor(c)
		if !ok {
			q.fail("cursor", "is not a cursor returned by this search")
		}
		f.After = cur
	}
	if err := q.err(); err != nil {
		a.fail(w, r, err, database)
		return
	}

	// One extra row says whether another page exists.
	f.Limit = limit + 1
	events, err := a.alerts.Alerts(r.Context(), f)
	if err != nil {
		a.fail(w, r, err, database)
		return
	}
	out := struct {
		Alerts     []alertJSON `json:"alerts"`
		NextCursor *string     `json:"next_cursor"`
	}{Alerts: make([]alertJSON, 0, min(len(events), limit))}
	if len(events) > limit {
		events = events[:limit]
		last := events[limit-1]
		out.NextCursor = optional(encodeEventCursor(alerting.EventCursor{ObservedAt: last.At, ID: last.ID}))
	}
	for _, ev := range events {
		out.Alerts = append(out.Alerts, alertJSON{
			ID: ev.ID, RuleID: ev.RuleID, RuleName: ev.RuleName, Service: ev.Service,
			State: string(ev.State), Cause: string(ev.Cause), Value: ev.Value, Query: ev.Query,
			ObservedAt: timestamp(ev.At),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *api) logRuleChange(r *http.Request, msg string, rule alerting.Rule) {
	a.logger.InfoContext(r.Context(), msg, "rule", rule.ID, "rule_name", rule.Name, "service", rule.Service,
		"signal", rule.Signal, "comparator", rule.Comparator, "threshold", rule.Threshold,
		"window_seconds", rule.WindowSeconds, "for_seconds", rule.ForSeconds, "enabled", rule.Enabled,
		"user", username(r))
}

// username is the signed-in user, for logs of configuration changes.
func username(r *http.Request) string {
	s, _ := r.Context().Value(sessionKey{}).(auth.Session)
	return s.Username
}

func pathRuleID(q *query, r *http.Request) int64 {
	id, err := strconv.ParseInt(r.PathValue("ruleId"), 10, 64)
	if err != nil || id < 1 {
		q.fail("ruleId", "must be a positive integer")
	}
	return id
}

// decodeRuleInput reads an AlertRuleInput body. Each field is checked on its
// own, so a wrong type or a missing field is reported by name, together with
// every range problem the domain finds in the others (AC-6.3).
func decodeRuleInput(w http.ResponseWriter, r *http.Request) (alerting.RuleInput, error) {
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/json" {
		return alerting.RuleInput{}, invalid(FieldError{Field: "body", Message: "must be JSON (Content-Type: application/json)"})
	}
	var raw map[string]json.RawMessage
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRuleBody))
	if err := dec.Decode(&raw); err != nil || raw == nil || dec.Decode(&struct{}{}) != io.EOF {
		return alerting.RuleInput{}, invalid(FieldError{Field: "body",
			Message: "must be one JSON object of at most 4 KiB with the fields of an alert rule"})
	}

	var fields []FieldError
	bad := map[string]bool{}
	fail := func(field, message string) {
		fields = append(fields, FieldError{Field: field, Message: message})
		bad[field] = true
	}
	for key := range raw {
		if !slices.Contains(ruleFields, key) {
			fail(key, "is not a field of an alert rule")
		}
	}
	field := func(key string, dst any, kind string, required bool) {
		v, ok := raw[key]
		switch {
		case !ok && required:
			fail(key, "is required")
		case !ok:
		case bytes.Equal(bytes.TrimSpace(v), []byte("null")):
			fail(key, "must be "+kind+", not null")
		case json.Unmarshal(v, dst) != nil:
			fail(key, "must be "+kind)
		}
	}
	in := alerting.RuleInput{Enabled: true}
	var signal, comparator string
	field("name", &in.Name, "a string", true)
	field("service", &in.Service, "a string", true)
	field("signal", &signal, "a string", true)
	field("comparator", &comparator, "a string", true)
	field("threshold", &in.Threshold, "a number", true)
	field("window_seconds", &in.WindowSeconds, "an integer", true)
	field("for_seconds", &in.ForSeconds, "an integer", true)
	field("enabled", &in.Enabled, "true or false", false)
	in.Signal, in.Comparator = alerting.Signal(signal), alerting.Comparator(comparator)

	// Range and value checks, for the fields that decoded.
	var verr *alerting.ValidationError
	if errors.As(in.Validate(), &verr) {
		for _, fe := range verr.Fields {
			if !bad[fe.Field] {
				fields = append(fields, FieldError{Field: fe.Field, Message: fe.Message})
			}
		}
	}
	if len(fields) > 0 {
		return alerting.RuleInput{}, invalid(fields...)
	}
	return in, nil
}

// An event cursor is "<unix nanoseconds>.<event id>", base64url encoded so
// clients treat it as opaque.
func encodeEventCursor(c alerting.EventCursor) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(strconv.FormatInt(c.ObservedAt.UnixNano(), 10) + "." + strconv.FormatInt(c.ID, 10)))
}

func decodeEventCursor(s string) (*alerting.EventCursor, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, false
	}
	nanos, id, ok := strings.Cut(string(raw), ".")
	if !ok {
		return nil, false
	}
	n, err1 := strconv.ParseInt(nanos, 10, 64)
	i, err2 := strconv.ParseInt(id, 10, 64)
	if err1 != nil || err2 != nil || n <= 0 || i < 1 {
		return nil, false
	}
	return &alerting.EventCursor{ObservedAt: time.Unix(0, n).UTC(), ID: i}, true
}

type alertRuleJSON struct {
	ID              int64   `json:"id"`
	Name            string  `json:"name"`
	Service         string  `json:"service"`
	Signal          string  `json:"signal"`
	Comparator      string  `json:"comparator"`
	Threshold       float64 `json:"threshold"`
	WindowSeconds   int     `json:"window_seconds"`
	ForSeconds      int     `json:"for_seconds"`
	Enabled         bool    `json:"enabled"`
	State           string  `json:"state"`
	ActiveSince     *string `json:"active_since"`
	LastEvaluatedAt *string `json:"last_evaluated_at"`
	LastError       *string `json:"last_error"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

func toAlertRuleJSON(r alerting.Rule) alertRuleJSON {
	out := alertRuleJSON{
		ID: r.ID, Name: r.Name, Service: r.Service, Signal: string(r.Signal), Comparator: string(r.Comparator),
		Threshold: r.Threshold, WindowSeconds: r.WindowSeconds, ForSeconds: r.ForSeconds, Enabled: r.Enabled,
		State: string(r.State), LastError: optional(r.LastError),
		CreatedAt: timestamp(r.CreatedAt), UpdatedAt: timestamp(r.UpdatedAt),
	}
	if r.ActiveSince != nil {
		out.ActiveSince = optional(timestamp(*r.ActiveSince))
	}
	if r.LastEvaluatedAt != nil {
		out.LastEvaluatedAt = optional(timestamp(*r.LastEvaluatedAt))
	}
	return out
}

type alertJSON struct {
	ID         int64    `json:"id"`
	RuleID     int64    `json:"rule_id"`
	RuleName   string   `json:"rule_name"`
	Service    string   `json:"service"`
	State      string   `json:"state"`
	Cause      string   `json:"cause"`
	Value      *float64 `json:"value"`
	Query      string   `json:"query"`
	ObservedAt string   `json:"observed_at"`
}
