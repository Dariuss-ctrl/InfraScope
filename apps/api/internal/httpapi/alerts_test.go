package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"infrascope/api/internal/alerting"
	"infrascope/api/internal/backend"
)

// fakeAlerts keeps rules in memory, like the PostgreSQL store.
type fakeAlerts struct {
	mu     sync.Mutex
	err    error // returned by every method when set
	rules  map[int64]alerting.Rule
	nextID int64
	events []alerting.Event
	filter alerting.AlertFilter // the last Alerts filter
}

func newFakeAlerts() *fakeAlerts { return &fakeAlerts{rules: map[int64]alerting.Rule{}} }

func (f *fakeAlerts) Rules(context.Context) ([]alerting.Rule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []alerting.Rule
	for _, r := range f.rules {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b alerting.Rule) int { return strings.Compare(a.Name, b.Name) })
	return out, f.err
}

func (f *fakeAlerts) Rule(_ context.Context, id int64) (alerting.Rule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return alerting.Rule{}, f.err
	}
	r, ok := f.rules[id]
	if !ok {
		return alerting.Rule{}, backend.ErrNotFound
	}
	return r, nil
}

func (f *fakeAlerts) CreateRule(_ context.Context, in alerting.RuleInput, at time.Time) (alerting.Rule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return alerting.Rule{}, f.err
	}
	if err := in.Validate(); err != nil {
		return alerting.Rule{}, err
	}
	f.nextID++
	r := alerting.Rule{ID: f.nextID, RuleInput: in, Status: alerting.Status{State: alerting.StateOK},
		Version: 1, CreatedAt: at, UpdatedAt: at}
	f.rules[r.ID] = r
	return r, nil
}

func (f *fakeAlerts) UpdateRule(_ context.Context, id int64, in alerting.RuleInput, at time.Time) (alerting.Rule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return alerting.Rule{}, f.err
	}
	r, ok := f.rules[id]
	if !ok {
		return alerting.Rule{}, backend.ErrNotFound
	}
	r.RuleInput, r.Status, r.UpdatedAt = in, alerting.Status{State: alerting.StateOK}, at
	r.Version++
	f.rules[id] = r
	return r, nil
}

func (f *fakeAlerts) DeleteRule(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if _, ok := f.rules[id]; !ok {
		return backend.ErrNotFound
	}
	delete(f.rules, id)
	return nil
}

func (f *fakeAlerts) Alerts(_ context.Context, filter alerting.AlertFilter) ([]alerting.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filter = filter
	if f.err != nil {
		return nil, f.err
	}
	var out []alerting.Event
	for _, ev := range f.events {
		if c := filter.After; c != nil && !before(ev, *c) {
			continue
		}
		out = append(out, ev)
	}
	return out[:min(len(out), filter.Limit)], nil
}

// before reports whether ev sorts after the cursor in newest-first order,
// as the store's keyset (observed_at, id) < (cursor) does.
func before(ev alerting.Event, c alerting.EventCursor) bool {
	return ev.At.Before(c.ObservedAt) || (ev.At.Equal(c.ObservedAt) && ev.ID < c.ID)
}

type fakeEvaluator struct{ status alerting.EvaluatorStatus }

func (f *fakeEvaluator) Status() alerting.EvaluatorStatus { return f.status }

const goodRule = `{"name":"checkout errors","service":"checkout","signal":"error_rate","comparator":">",` +
	`"threshold":0.05,"window_seconds":300,"for_seconds":60}`

func jsonRequest(method, target, body string) request {
	return request{method: method, target: target, body: body, token: goodToken,
		header: map[string]string{"Content-Type": "application/json"}}
}

func TestAlertRuleLifecycle(t *testing.T) {
	f := newFixture()

	rec := f.do(t, jsonRequest("POST", "/api/v1/alert-rules", goodRule))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/alert-rules/1" {
		t.Errorf("Location = %q, want /api/v1/alert-rules/1", loc)
	}
	created := decodeBody[alertRuleJSON](t, rec)
	if created.ID != 1 || created.Name != "checkout errors" || created.State != "ok" || !created.Enabled ||
		created.Threshold != 0.05 || created.WindowSeconds != 300 || created.ForSeconds != 60 ||
		created.ActiveSince != nil || created.LastEvaluatedAt != nil || created.LastError != nil ||
		created.CreatedAt != "2026-10-30T12:00:00Z" {
		t.Errorf("created = %+v, want the rule as sent, enabled by default, in state ok", created)
	}

	rec = f.do(t, request{target: "/api/v1/alert-rules/1", token: goodToken})
	if got := decodeBody[alertRuleJSON](t, rec); rec.Code != http.StatusOK || got != created {
		t.Errorf("get = %d %+v, want the created rule", rec.Code, got)
	}

	edited := strings.Replace(goodRule, `"threshold":0.05`, `"threshold":0.1,"enabled":false`, 1)
	rec = f.do(t, jsonRequest("PUT", "/api/v1/alert-rules/1", edited))
	if got := decodeBody[alertRuleJSON](t, rec); rec.Code != http.StatusOK || got.Threshold != 0.1 || got.Enabled {
		t.Errorf("update = %d %+v, want threshold 0.1, disabled", rec.Code, got)
	}

	rec = f.do(t, request{target: "/api/v1/alert-rules", token: goodToken})
	list := decodeBody[struct{ Rules []alertRuleJSON }](t, rec)
	if rec.Code != http.StatusOK || len(list.Rules) != 1 || list.Rules[0].Threshold != 0.1 {
		t.Errorf("list = %d %+v, want the one edited rule", rec.Code, list)
	}

	rec = f.do(t, request{method: "DELETE", target: "/api/v1/alert-rules/1", token: goodToken})
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Errorf("delete = %d %q, want 204 with no body", rec.Code, rec.Body)
	}
	for _, r := range []request{
		{target: "/api/v1/alert-rules/1", token: goodToken},
		{method: "DELETE", target: "/api/v1/alert-rules/1", token: goodToken},
		jsonRequest("PUT", "/api/v1/alert-rules/1", goodRule),
	} {
		if rec := f.do(t, r); rec.Code != http.StatusNotFound || errorOf(t, rec).Code != "not_found" {
			t.Errorf("%s of a deleted rule = %d, want 404 not_found", r.method, rec.Code)
		}
	}
}

func TestEmptyRuleListIsAnEmptyArray(t *testing.T) {
	rec := newFixture().do(t, request{target: "/api/v1/alert-rules", token: goodToken})
	if body := strings.TrimSpace(rec.Body.String()); body != `{"rules":[]}` {
		t.Errorf("body = %s, want {\"rules\":[]}", body)
	}
}

// TestInvalidRulesAreRejectedWithFieldErrors is AC-6.3: 400 invalid_argument
// with every problem listed by field, sorted.
func TestInvalidRulesAreRejectedWithFieldErrors(t *testing.T) {
	without := func(field string) string {
		var parts []string
		for _, p := range strings.Split(strings.Trim(goodRule, "{}"), ",") {
			if !strings.HasPrefix(p, `"`+field+`"`) {
				parts = append(parts, p)
			}
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	set := func(field, value string) string {
		return strings.Replace(without(field), "{", `{"`+field+`":`+value+",", 1)
	}
	tests := []struct {
		name   string
		body   string
		ctype  string
		fields []string
	}{
		{"not JSON", "name=x", "application/x-www-form-urlencoded", []string{"body"}},
		{"malformed", `{"name":`, "", []string{"body"}},
		{"an array", `[1,2]`, "", []string{"body"}},
		{"null", `null`, "", []string{"body"}},
		{"two objects", goodRule + goodRule, "", []string{"body"}},
		{"too large", set("name", `"`+strings.Repeat("a", maxRuleBody)+`"`), "", []string{"body"}},
		{"unknown field", set("severity", `"page"`), "", []string{"severity"}},
		{"missing name", without("name"), "", []string{"name"}},
		{"missing threshold", without("threshold"), "", []string{"threshold"}},
		{"null threshold", set("threshold", "null"), "", []string{"threshold"}},
		{"string threshold", set("threshold", `"0.05"`), "", []string{"threshold"}},
		{"fractional window", set("window_seconds", "90.5"), "", []string{"window_seconds"}},
		{"numeric name", set("name", "7"), "", []string{"name"}},
		{"enabled as a string", set("enabled", `"yes"`), "", []string{"enabled"}},
		{"unknown signal", set("signal", `"cpu"`), "", []string{"signal"}},
		{"error rate above 1", set("threshold", "1.5"), "", []string{"threshold"}},
		{"window out of range", set("window_seconds", "30"), "", []string{"window_seconds"}},
		{"everything wrong at once",
			`{"name":"","service":"checkout","signal":"cpu","comparator":">=","threshold":-1,"window_seconds":"5m","for_seconds":99999,"extra":1}`,
			"", []string{"comparator", "extra", "for_seconds", "name", "signal", "threshold", "window_seconds"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			r := jsonRequest("POST", "/api/v1/alert-rules", tt.body)
			if tt.ctype != "" {
				r.header["Content-Type"] = tt.ctype
			}
			rec := f.do(t, r)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body)
			}
			body := errorOf(t, rec)
			var got []string
			for _, fe := range body.Fields {
				got = append(got, fe.Field)
				if fe.Message == "" {
					t.Errorf("field %s has no message", fe.Field)
				}
			}
			if body.Code != "invalid_argument" || !slices.Equal(got, tt.fields) {
				t.Errorf("error = %s %v, want invalid_argument %v", body.Code, got, tt.fields)
			}
			if len(f.alerts.rules) != 0 {
				t.Error("an invalid rule was stored")
			}
		})
	}
	// PUT validates the same way.
	f := newFixture()
	f.do(t, jsonRequest("POST", "/api/v1/alert-rules", goodRule))
	if rec := f.do(t, jsonRequest("PUT", "/api/v1/alert-rules/1", without("service"))); rec.Code != http.StatusBadRequest {
		t.Errorf("PUT without service = %d, want 400", rec.Code)
	}
}

// A rule the store refuses (its own validation) is still a 400, not a 500.
func TestStoreValidationErrorsAre400(t *testing.T) {
	f := newFixture()
	f.alerts.err = &alerting.ValidationError{Fields: []alerting.FieldError{{Field: "name", Message: "is taken"}}}
	rec := f.do(t, jsonRequest("POST", "/api/v1/alert-rules", goodRule))
	if body := errorOf(t, rec); rec.Code != http.StatusBadRequest || len(body.Fields) != 1 || body.Fields[0].Field != "name" {
		t.Errorf("status %d, error %+v; want 400 with the store's field", rec.Code, body)
	}
}

func TestRuleIDMustBeAPositiveInteger(t *testing.T) {
	f := newFixture()
	for _, id := range []string{"abc", "0", "-3", "1.5", "99999999999999999999"} {
		rec := f.do(t, request{target: "/api/v1/alert-rules/" + id, token: goodToken})
		if body := errorOf(t, rec); rec.Code != http.StatusBadRequest || len(body.Fields) != 1 || body.Fields[0].Field != "ruleId" {
			t.Errorf("GET /alert-rules/%s = %d %+v, want 400 on ruleId", id, rec.Code, body)
		}
	}
	if rec := f.do(t, request{target: "/api/v1/alert-rules/1?verbose=1", token: goodToken}); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown query parameter = %d, want 400", rec.Code)
	}
}

func TestAlertRoutesReportADatabaseOutage(t *testing.T) {
	for _, r := range []request{
		{target: "/api/v1/alert-rules", token: goodToken},
		jsonRequest("POST", "/api/v1/alert-rules", goodRule),
		{target: "/api/v1/alert-rules/1", token: goodToken},
		{target: "/api/v1/alerts", token: goodToken},
	} {
		f := newFixture()
		f.alerts.err = fmt.Errorf("%w: connection refused", backend.ErrUnavailable)
		rec := f.do(t, r)
		if rec.Code != http.StatusServiceUnavailable || errorOf(t, rec).Code != "database_unavailable" {
			t.Errorf("%s %s = %d, want 503 database_unavailable", r.method, r.target, rec.Code)
		}
	}
}

func TestAlertRuleWritesRejectCrossOrigin(t *testing.T) {
	f := newFixture()
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		target := "/api/v1/alert-rules"
		if method != "POST" {
			target += "/1"
		}
		r := jsonRequest(method, target, goodRule)
		r.header["Origin"] = "http://evil.example"
		if rec := f.do(t, r); rec.Code != http.StatusForbidden {
			t.Errorf("cross-origin %s = %d, want 403", method, rec.Code)
		}
	}
}

func TestListAlertsValidation(t *testing.T) {
	tests := map[string]string{
		"state=firing":   "state",
		"limit=0":        "limit",
		"limit=501":      "limit",
		"from=yesterday": "from",
		"from=2026-10-30T12:00:00Z&to=2026-10-30T11:00:00Z": "from",
		"cursor=not-a-cursor":                               "cursor",
		"cursor=" + url.QueryEscape(encodeEventCursor(alerting.EventCursor{ObservedAt: time.Unix(0, 1), ID: 0})): "cursor",
		"service=checkout": "service",
	}
	for params, field := range tests {
		rec := newFixture().do(t, request{target: "/api/v1/alerts?" + params, token: goodToken})
		body := errorOf(t, rec)
		if rec.Code != http.StatusBadRequest || len(body.Fields) == 0 || body.Fields[0].Field != field {
			t.Errorf("?%s = %d %+v, want 400 on %s", params, rec.Code, body.Fields, field)
		}
	}
}

func TestListAlertsPagesNewestFirst(t *testing.T) {
	f := newFixture()
	base := now.Add(-time.Hour)
	for i := range 5 {
		f.alerts.events = append(f.alerts.events, alerting.Event{
			ID: int64(10 - i), RuleID: 1, RuleName: "checkout errors", Service: "checkout",
			Transition: alerting.Transition{State: alerting.EventFiring, Cause: alerting.CauseEvaluation,
				Value: ptrFloat(0.2), Query: "q", At: base.Add(-time.Duration(i) * time.Minute)},
		})
	}
	// The fake ignores state, so the defaults can be checked separately.
	type page struct {
		Alerts     []alertJSON
		NextCursor *string `json:"next_cursor"`
	}
	rec := f.do(t, request{target: "/api/v1/alerts?state=all&limit=2&from=2026-10-30T10:00:00Z", token: goodToken})
	first := decodeBody[page](t, rec)
	if rec.Code != http.StatusOK || len(first.Alerts) != 2 || first.NextCursor == nil ||
		first.Alerts[0].ID != 10 || first.Alerts[1].ID != 9 {
		t.Fatalf("first page = %d %+v", rec.Code, first)
	}
	if fl := f.alerts.filter; fl.State != alerting.ListAll || fl.Limit != 3 || !fl.From.Equal(now.Add(-2*time.Hour)) || !fl.To.IsZero() {
		t.Errorf("filter = %+v, want all, one row more than the limit, from 10:00, no upper bound", fl)
	}
	a := first.Alerts[0]
	if a.RuleName != "checkout errors" || a.State != "firing" || a.Cause != "evaluation" || a.Value == nil ||
		*a.Value != 0.2 || a.Query != "q" || a.ObservedAt != "2026-10-30T11:00:00Z" {
		t.Errorf("alert = %+v", a)
	}

	rec = f.do(t, request{target: "/api/v1/alerts?state=all&limit=2&cursor=" + url.QueryEscape(*first.NextCursor), token: goodToken})
	second := decodeBody[page](t, rec)
	if len(second.Alerts) != 2 || second.Alerts[0].ID != 8 || second.NextCursor == nil {
		t.Errorf("second page = %+v, want 8 and 7 with a next cursor", second)
	}
	rec = f.do(t, request{target: "/api/v1/alerts?state=all&limit=2&cursor=" + url.QueryEscape(*second.NextCursor), token: goodToken})
	if last := decodeBody[page](t, rec); len(last.Alerts) != 1 || last.NextCursor != nil {
		t.Errorf("last page = %+v, want one alert and no next cursor", last)
	}

	f.do(t, request{target: "/api/v1/alerts", token: goodToken})
	if fl := f.alerts.filter; fl.State != alerting.ListActive || fl.Limit != defaultLimit+1 || !fl.From.IsZero() || fl.After != nil {
		t.Errorf("default filter = %+v, want active, unbounded, the default limit", fl)
	}
	if rec := newFixture().do(t, request{target: "/api/v1/alerts", token: goodToken}); strings.TrimSpace(rec.Body.String()) != `{"alerts":[],"next_cursor":null}` {
		t.Errorf("empty listing = %s", rec.Body)
	}
}

func TestEventCursorRoundTrip(t *testing.T) {
	in := alerting.EventCursor{ObservedAt: time.Date(2026, 10, 30, 11, 0, 0, 123456789, time.UTC), ID: 42}
	out, ok := decodeEventCursor(encodeEventCursor(in))
	if !ok || out.ID != in.ID || !out.ObservedAt.Equal(in.ObservedAt) {
		t.Errorf("round trip = %+v, %v; want %+v", out, ok, in)
	}
	for _, bad := range []string{"", "!!", "MTIz", encodeEventCursor(alerting.EventCursor{ObservedAt: time.Unix(0, 5), ID: -1})} {
		if _, ok := decodeEventCursor(bad); ok {
			t.Errorf("decodeEventCursor(%q) accepted a bad cursor", bad)
		}
	}
}

// The public status says when rules were last evaluated, so a stopped
// evaluator is visible.
func TestStatusReportsTheLastEvaluation(t *testing.T) {
	type status struct {
		Status   string
		Alerting *struct {
			LastEvaluationAt *string `json:"last_evaluation_at"`
			IntervalSeconds  int     `json:"interval_seconds"`
		}
	}
	f := newFixture()
	f.evaluator.status = alerting.EvaluatorStatus{Interval: 30 * time.Second}
	got := decodeBody[status](t, f.do(t, request{target: "/api/v1/status"}))
	if got.Alerting == nil || got.Alerting.LastEvaluationAt != nil || got.Alerting.IntervalSeconds != 30 {
		t.Errorf("before the first tick: %+v, want no evaluation yet and a 30 s interval", got.Alerting)
	}

	last := now.Add(-20 * time.Second)
	f.evaluator.status.LastEvaluation = &last
	got = decodeBody[status](t, f.do(t, request{target: "/api/v1/status"}))
	if got.Alerting == nil || got.Alerting.LastEvaluationAt == nil || *got.Alerting.LastEvaluationAt != "2026-10-30T11:59:40Z" {
		t.Errorf("after a tick: %+v, want 11:59:40", got.Alerting)
	}
}

func ptrFloat(v float64) *float64 { return &v }
