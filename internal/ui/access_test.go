package ui

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/teams"
)

// The teams and roles page shows a member only their own teams and those
// teams' roles; an owner sees every team, role, team token and approval
// policy. It never shows a token's value.
func TestAccessPage(t *testing.T) {
	o := newOrgFixture(t, "write") // user-1 is in devs, with write on the default project
	ctx := context.Background()
	other, err := teams.Create(ctx, o.app, "example-org", "secret-team")
	if err != nil {
		t.Fatal(err)
	}
	if err := teams.SetProjectRole(ctx, o.app, o.projectID, other, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := teams.SetWorkspaceRole(ctx, o.app, o.wsID, "team-devs", "none"); err != nil {
		t.Fatal(err)
	}
	token, tokenID, _, err := auth.IssueToken(ctx, o.app, auth.Team, other, "system", "deploy bot", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	o.exec(`INSERT INTO approval_policies (id, organization_id, project_id, approver_team_id, required_approvals, allow_self_approval, allow_auto_apply)
VALUES ('ap-1', $1, $2, 'team-devs', 2, false, true)`, o.orgID, o.projectID)

	const path = "/app/orgs/example-org/access"
	code, body := o.get(path)
	if code != http.StatusOK {
		t.Fatalf("member: %d\n%s", code, body)
	}
	for _, want := range []string{"Only your own teams are shown.", "<td>devs</td>", "<td>write</td>", "Workspace <code>Default Project/w</code>", "None (hidden)"} {
		if !strings.Contains(body, want) {
			t.Errorf("member: no %q\n%s", want, body)
		}
	}
	for _, hidden := range []string{"secret-team", "owners", "Active tokens", "Team tokens", "Approval policies", tokenID} {
		if strings.Contains(body, hidden) {
			t.Errorf("member sees %q\n%s", hidden, body)
		}
	}

	o.exec(`INSERT INTO team_members (team_id, user_id) SELECT id, 'user-1' FROM teams WHERE organization_id = $1 AND name = 'owners'`, o.orgID)
	code, body = o.get(path)
	if code != http.StatusOK {
		t.Fatalf("owner: %d\n%s", code, body)
	}
	for _, want := range []string{"You are an owner", "secret-team", "<td>admin</td>", "Team tokens", "deploy bot", tokenID,
		"Approval policies", "Project <code>Default Project</code>", "<td>devs</td><td>2</td>"} {
		if !strings.Contains(body, want) {
			t.Errorf("owner: no %q\n%s", want, body)
		}
	}
	if strings.Contains(body, token) {
		t.Error("the page shows a token's value")
	}

	// Another organization's page is not found, as for other pages.
	o.exec(`INSERT INTO organizations (id, name) VALUES ('org-other', 'other-org')`)
	if code, _ := o.get("/app/orgs/other-org/access"); code != http.StatusNotFound {
		t.Errorf("other organization: %d", code)
	}
	if code, _ := o.get("/app/orgs/missing-org/access"); code != http.StatusNotFound {
		t.Errorf("missing organization: %d", code)
	}
}
