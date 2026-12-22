//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"infrascope/api/internal/alerting"
)

// The alerting API over real PostgreSQL. Every call is checked against
// openapi.yaml by call().
func TestAlertingAPIAgainstTheContract(t *testing.T) {
	ctx := context.Background()
	h := stack{}.handler()
	token := login(t, h)

	resp, body := call(t, h, apiCall{method: "POST", path: "/api/v1/alert-rules", token: token,
		body: `{"name":"contract: checkout errors","service":"checkout","signal":"error_rate","comparator":">",` +
			`"threshold":0.05,"window_seconds":120,"for_seconds":0}`})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d: %s", resp.StatusCode, body)
	}
	var rule alertRuleJSON
	if err := json.Unmarshal(body, &rule); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/v1/alert-rules/%d", rule.ID)
	if loc := resp.Header.Get("Location"); loc != path {
		t.Errorf("Location = %q, want %q", loc, path)
	}

	// AC-6.3 over the real stack: 400 invalid_argument with field errors.
	resp, body = call(t, h, apiCall{method: "POST", path: "/api/v1/alert-rules", token: token,
		body: `{"name":"x","service":"checkout","signal":"error_rate","comparator":">","threshold":3,"window_seconds":1}`})
	if resp.StatusCode != http.StatusBadRequest || errorCode(t, body) != "invalid_argument" {
		t.Errorf("invalid create = %d: %s", resp.StatusCode, body)
	}

	// Make it fire through the store, as the evaluator would.
	since := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	saved, err := db.SaveEvaluation(ctx, alerting.Evaluation{RuleID: rule.ID, Version: 1,
		Status:      alerting.Status{State: alerting.StateFiring, ActiveSince: &since},
		EvaluatedAt: since,
		Transition: &alerting.Transition{State: alerting.EventFiring, Cause: alerting.CauseEvaluation,
			Value: ptrFloat(0.25), Query: "the promql", At: since}})
	if err != nil || !saved {
		t.Fatalf("SaveEvaluation = %v, %v", saved, err)
	}

	resp, body = call(t, h, apiCall{path: path, token: token})
	if err := json.Unmarshal(body, &rule); err != nil || resp.StatusCode != http.StatusOK ||
		rule.State != "firing" || rule.ActiveSince == nil || rule.LastEvaluatedAt == nil {
		t.Errorf("get = %d %+v, want firing with active_since and last_evaluated_at", resp.StatusCode, rule)
	}
	if resp, body := call(t, h, apiCall{path: "/api/v1/alert-rules", token: token}); resp.StatusCode != http.StatusOK {
		t.Errorf("list = %d: %s", resp.StatusCode, body)
	}

	type alerts struct {
		Alerts     []alertJSON `json:"alerts"`
		NextCursor *string     `json:"next_cursor"`
	}
	listAlerts := func(query string) alerts {
		t.Helper()
		resp, body := call(t, h, apiCall{path: "/api/v1/alerts?" + query, token: token})
		var out alerts
		if err := json.Unmarshal(body, &out); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("alerts?%s = %d: %s", query, resp.StatusCode, body)
		}
		return out
	}
	from := "from=" + url.QueryEscape(since.Add(-time.Second).Format(time.RFC3339))
	active := listAlerts(from)
	if len(active.Alerts) != 1 || active.Alerts[0].RuleID != rule.ID || active.Alerts[0].State != "firing" ||
		active.Alerts[0].Value == nil || *active.Alerts[0].Value != 0.25 || active.Alerts[0].Query != "the promql" {
		t.Errorf("active alerts = %+v, want the firing rule with its value and query", active.Alerts)
	}

	// The edit resolves the alert (cause rule_changed, no value) and resets the rule.
	resp, body = call(t, h, apiCall{method: "PUT", path: path, token: token,
		body: `{"name":"contract: renamed","service":"checkout","signal":"error_rate","comparator":">",` +
			`"threshold":0.1,"window_seconds":120,"for_seconds":60,"enabled":false}`})
	if err := json.Unmarshal(body, &rule); err != nil || resp.StatusCode != http.StatusOK ||
		rule.State != "ok" || rule.Enabled || rule.ActiveSince != nil {
		t.Errorf("update = %d %+v, want ok and disabled", resp.StatusCode, rule)
	}
	if got := listAlerts(from); len(got.Alerts) != 0 {
		t.Errorf("active alerts after the edit = %+v, want none", got.Alerts)
	}
	all := listAlerts(from + "&state=all&limit=1")
	if len(all.Alerts) != 1 || all.Alerts[0].State != "resolved" || all.Alerts[0].Cause != "rule_changed" ||
		all.Alerts[0].Value != nil || all.Alerts[0].RuleName != "contract: checkout errors" || all.NextCursor == nil {
		t.Fatalf("newest of all = %+v, want the resolution by the edit, under the old name, with a next page", all)
	}
	next := listAlerts(from + "&state=all&limit=1&cursor=" + url.QueryEscape(*all.NextCursor))
	if len(next.Alerts) != 1 || next.Alerts[0].State != "firing" || next.NextCursor != nil {
		t.Errorf("second page = %+v, want the firing transition and no further page", next)
	}

	if resp, body := call(t, h, apiCall{path: "/api/v1/status"}); resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d: %s", resp.StatusCode, body)
	}

	if resp, body := call(t, h, apiCall{method: "DELETE", path: path, token: token}); resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete = %d: %s", resp.StatusCode, body)
	}
	if resp, body := call(t, h, apiCall{path: path, token: token}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("get after delete = %d: %s", resp.StatusCode, body)
	}
	if got := listAlerts(from + "&state=all"); len(got.Alerts) != 0 {
		t.Errorf("history after delete = %+v, want none", got.Alerts)
	}
}
