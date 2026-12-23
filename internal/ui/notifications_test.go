package ui

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const (
	projectList  = listPage + "?project=Default+Project"
	notifyPath   = "/app/orgs/example-org/projects/Default%20Project/notifications/"
	notifyAction = `action="/app/orgs/example-org/projects/Default%20Project/notifications/team-a"`
)

func (o *orgFixture) events(dest string) string {
	o.t.Helper()
	var s string
	if err := o.admin.QueryRow(context.Background(), `SELECT array_to_string(events, ',') FROM notification_subscriptions WHERE destination = $1`, dest).Scan(&s); err != nil {
		o.t.Fatal(err)
	}
	return s
}

// A project's administrator changes the events of the project's
// subscriptions on the workspace list.
func TestSetNotificationEvents(t *testing.T) {
	o := newOrgFixture(t, "admin")
	o.exec(`INSERT INTO notification_subscriptions (id, organization_id, project_id, destination, events, created_by)
VALUES ('nsub-1', $1, $2, 'team-a', '{needs_attention,errored}', 'system')`, o.orgID, o.projectID)
	o.exec(`INSERT INTO notification_subscriptions (id, organization_id, workspace_id, destination, events, created_by)
VALUES ('nsub-2', $1, $2, 'ws-only', '{errored}', 'system')`, o.orgID, o.wsID)

	if _, body := o.get(listPage); strings.Contains(body, `id="notifications"`) {
		t.Error("notifications without a chosen project")
	}
	_, body := o.get(projectList)
	if !strings.Contains(body, notifyAction) || !strings.Contains(body, `value="errored" checked`) || !strings.Contains(body, `value="applied">`) ||
		!strings.Contains(body, `value="workspace_deleted"`) || strings.Contains(body, "ws-only") {
		t.Fatalf("list:\n%s", body)
	}

	rec := o.postForm(notifyPath+"team-a", url.Values{"events": {"applied", "errored", "errored"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/app/orgs/example-org/workspaces?project=Default+Project#notifications" {
		t.Fatalf("save: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if got := o.events("team-a"); got != "errored,applied" {
		t.Errorf("events %s", got)
	}
	if n := o.count(`SELECT count(*) FROM audit_log WHERE action = 'notification.subscription_set' AND principal_id = 'user-1' AND target_id = 'nsub-1'
  AND details->>'source' = 'ui' AND details->'from' = '["needs_attention", "errored"]' AND details->'events' = '["errored", "applied"]'`); n != 1 {
		t.Errorf("%d audit entries", n)
	}
	// The same set again changes nothing and is not audited.
	o.postForm(notifyPath+"team-a", url.Values{"events": {"errored", "applied"}})
	if n := o.count(`SELECT count(*) FROM audit_log WHERE action = 'notification.subscription_set'`); n != 1 {
		t.Errorf("%d audit entries after no change", n)
	}

	for _, c := range []struct {
		dest   string
		events []string
		code   int
	}{
		{"team-a", nil, http.StatusUnprocessableEntity},
		{"team-a", []string{"errored", "test"}, http.StatusUnprocessableEntity},
		{"ws-only", []string{"errored"}, http.StatusNotFound}, // a workspace's subscription
		{"missing", []string{"errored"}, http.StatusNotFound}, // no subscription is added
	} {
		if rec := o.postForm(notifyPath+c.dest, url.Values{"events": c.events}); rec.Code != c.code {
			t.Errorf("%s %v: %d", c.dest, c.events, rec.Code)
		}
	}
	if got := o.events("team-a"); got != "errored,applied" {
		t.Errorf("events %s", got)
	}
	if n := o.count(`SELECT count(*) FROM notification_subscriptions`); n != 2 {
		t.Errorf("%d subscriptions", n)
	}

	o.exec(`UPDATE maintenance SET enabled = true, reason = 'r', since = now()`)
	if rec := o.postForm(notifyPath+"team-a", url.Values{"events": {"errored"}}); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("maintenance: %d", rec.Code)
	}
	if _, body := o.get(projectList); strings.Contains(body, notifyAction) || !strings.Contains(body, "paused during maintenance") {
		t.Error("the form is offered during maintenance")
	}
}

// Below admin on the project, the subscriptions are shown without the
// form, and a post is refused and audited.
func TestSetNotificationEventsNeedsProjectAdmin(t *testing.T) {
	o := newOrgFixture(t, "maintain")
	o.exec(`INSERT INTO workspace_team_roles (workspace_id, team_id, role) VALUES ($1, 'team-devs', 'admin')`, o.wsID)
	o.exec(`INSERT INTO notification_subscriptions (id, organization_id, project_id, destination, events, created_by)
VALUES ('nsub-1', $1, $2, 'team-a', '{errored}', 'system')`, o.orgID, o.projectID)
	_, body := o.get(projectList)
	if !strings.Contains(body, `id="notifications"`) || !strings.Contains(body, "<code>errored</code>") || strings.Contains(body, notifyAction) {
		t.Errorf("list:\n%s", body)
	}
	if rec := o.postForm(notifyPath+"team-a", url.Values{"events": {"applied"}}); rec.Code != http.StatusForbidden {
		t.Errorf("save: %d", rec.Code)
	}
	if n := o.count(`SELECT count(*) FROM audit_log WHERE action = 'project.admin' AND outcome = 'denied'`); n != 1 {
		t.Errorf("%d denials audited", n)
	}
	if got := o.events("team-a"); got != "errored" {
		t.Errorf("events %s", got)
	}
	// Without a readable workspace in the project, nothing is shown.
	o2 := newOrgFixture(t, "")
	o2.exec(`INSERT INTO notification_subscriptions (id, organization_id, project_id, destination, events, created_by)
VALUES ('nsub-1', $1, $2, 'team-a', '{errored}', 'system')`, o2.orgID, o2.projectID)
	if _, body := o2.get(projectList); strings.Contains(body, "team-a") {
		t.Error("the subscriptions of an unreadable project are shown")
	}
}
