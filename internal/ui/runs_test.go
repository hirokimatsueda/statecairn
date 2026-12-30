package ui

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/logs"
)

func (f *fixture) get(path string) (int, string) {
	f.t.Helper()
	rec := f.request(http.MethodGet, path, f.cookie, nil, nil)
	return rec.Code, rec.Body.String()
}

// The home page lists the organizations of the user's teams only.
func TestHomeListsOrganizations(t *testing.T) {
	o := newOrgFixture(t, "read")
	o.exec(`INSERT INTO organizations (id, name) VALUES ('org-other', 'other-org')`)
	code, body := o.get("/app/")
	if code != http.StatusOK || !strings.Contains(body, `href="/app/orgs/example-org/workspaces"`) || strings.Contains(body, "other-org") {
		t.Errorf("home: %d\n%s", code, body)
	}
}

// The home page counts the workspaces the user may read, as the workspace
// list does; the token link is only in the header's account menu, not in
// the content beside the organizations.
func TestHomeLayout(t *testing.T) {
	o := newOrgFixture(t, "read")
	prj := id.New("prj")
	o.exec(`INSERT INTO projects (id, organization_id, name) VALUES ($1, $2, 'hidden')`, prj, o.orgID)
	o.exec(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'secret-ws', '1.17.1')`, id.New("ws"), o.orgID, prj)

	_, body := o.get("/app/")
	if !strings.Contains(body, `<td><a href="/app/orgs/example-org/workspaces">example-org</a></td>
<td>1</td>`) {
		t.Errorf("a member of a project counts its workspaces only:\n%s", body)
	}
	header, content, ok := strings.Cut(body, "<main>")
	if !ok || !strings.Contains(header, `<nav class="account" aria-label="Account">`) || !strings.Contains(header, `href="/app/settings/tokens"`) {
		t.Errorf("header:\n%s", header)
	}
	if strings.Contains(content, "/app/settings/tokens") {
		t.Errorf("the token link is in the content:\n%s", content)
	}
	// The home page is outside any organization.
	if strings.Contains(header, `class="context"`) {
		t.Errorf("home shows an organization in the header:\n%s", header)
	}

	// An owner reads every workspace of the organization.
	o.exec(`INSERT INTO team_members (team_id, user_id) SELECT id, 'user-1' FROM teams WHERE organization_id = $1 AND name = 'owners'`, o.orgID)
	if _, body := o.get("/app/"); !strings.Contains(body, `example-org</a></td>
<td>2</td>`) {
		t.Errorf("owner:\n%s", body)
	}
}

// Pages inside an organization show it in the header, and every page but
// the home page has a breadcrumb whose last item is the current page.
func TestBreadcrumbs(t *testing.T) {
	o := newOrgFixture(t, "read")
	runID, planID := o.addRun(o.wsID, "planning", 0)
	if err := logs.Append(context.Background(), o.app, planID, 0, []byte("log\n")); err != nil {
		t.Fatal(err)
	}
	const ws = "/app/orgs/example-org/workspaces/w"
	for _, c := range []struct {
		path, current string
		// tab is the workspace tab that is current, with its aria-current
		// value; "" when the page has no tabs.
		tab, tabCurrent string
	}{
		{"/app/orgs/example-org/workspaces", "example-org", "", ""},
		{ws, "w", ws, "page"},
		{ws + "/runs", "Runs", ws + "/runs", "page"},
		{ws + "/variables", "Variables", ws + "/variables", "page"},
		{"/app/runs/" + runID, runID, ws + "/runs", "true"},
	} {
		code, body := o.get(c.path)
		if code != http.StatusOK {
			t.Errorf("%s: %d", c.path, code)
			continue
		}
		if !strings.Contains(body, `<a class="context" href="/app/orgs/example-org/workspaces">example-org</a>`) {
			t.Errorf("%s: no organization in the header", c.path)
		}
		if !strings.Contains(body, `<nav class="crumbs" aria-label="Breadcrumb"><ol>
<li><a href="/app/">Home</a></li>`) || !strings.Contains(body, `<li><span aria-current="page">`+c.current+`</span></li>
</ol></nav>`) {
			t.Errorf("%s: breadcrumb\n%s", c.path, body)
		}
		if c.tab == "" {
			if strings.Contains(body, `class="tabs"`) {
				t.Errorf("%s: tabs outside a workspace", c.path)
			}
			continue
		}
		// Exactly one tab is current, the right one.
		if strings.Count(body, `" aria-current=`) != 1 || !strings.Contains(body, `<a href="`+c.tab+`" aria-current="`+c.tabCurrent+`">`) {
			t.Errorf("%s: tabs\n%s", c.path, body)
		}
	}
	if _, body := o.get("/app/settings/tokens"); !strings.Contains(body, `<li><span aria-current="page">API tokens</span></li>`) || strings.Contains(body, `class="context"`) {
		t.Errorf("tokens:\n%s", body)
	}
}

// The workspace list shows what the user may read; an organization the
// user is not in does not exist.
func TestWorkspaceList(t *testing.T) {
	o := newOrgFixture(t, "read")
	o.addRun(o.wsID, "planned", 0)
	// A project where the team has no role.
	prj := id.New("prj")
	o.exec(`INSERT INTO projects (id, organization_id, name) VALUES ($1, $2, 'hidden')`, prj, o.orgID)
	o.exec(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'secret-ws', '1.17.1')`, id.New("ws"), o.orgID, prj)

	code, body := o.get("/app/orgs/example-org/workspaces")
	if code != http.StatusOK || !strings.Contains(body, `href="/app/orgs/example-org/workspaces/w"`) || !strings.Contains(body, "Needs confirmation") {
		t.Errorf("list: %d\n%s", code, body)
	}
	if strings.Contains(body, "secret-ws") {
		t.Error("a workspace without a role is listed")
	}
	o.exec(`INSERT INTO organizations (id, name) VALUES ('org-other', 'other-org')`)
	for _, path := range []string{"/app/orgs/other-org/workspaces", "/app/orgs/missing/workspaces"} {
		if code, _ := o.get(path); code != http.StatusNotFound {
			t.Errorf("%s: %d", path, code)
		}
	}
}

// The workspace list links to the latest run, and the overview to the run
// that waits for a confirmation, even when a later run is not that one.
// Neither offers to confirm it: that is done where its plan is shown.
func TestLinksToWaitingRun(t *testing.T) {
	o := newOrgFixture(t, "write")
	o.withQueue()
	const ws = "/app/orgs/example-org/workspaces/w"
	if _, body := o.get(ws); strings.Contains(body, "needs confirmation") {
		t.Error("a waiting run without runs")
	}
	waiting, _ := o.addRun(o.wsID, "planned", time.Minute)
	latest, _ := o.addRun(o.wsID, "planned_and_finished", 0)
	if _, body := o.get("/app/orgs/example-org/workspaces"); !strings.Contains(body, `<a href="/app/runs/`+latest+`" class="status status-planned_and_finished">`) {
		t.Errorf("list:\n%s", body)
	}
	_, body := o.get(ws)
	if !strings.Contains(body, `<a href="/app/runs/`+waiting+`">Review its plan</a>`) || strings.Contains(body, "/confirm") {
		t.Errorf("overview:\n%s", body)
	}
}

// Runs are listed newest first, runsPerPage at a time.
func TestRunList(t *testing.T) {
	o := newOrgFixture(t, "read")
	var ids []string // newest first
	for i := range runsPerPage + 5 {
		runID, _ := o.addRun(o.wsID, "applied", time.Duration(i)*time.Minute)
		ids = append(ids, runID)
	}
	o.exec(`UPDATE runs SET message = '<b>hi</b>' WHERE id = $1`, ids[0])
	base := "/app/orgs/example-org/workspaces/w/runs"
	code, body := o.get(base)
	if code != http.StatusOK {
		t.Fatalf("page 1: %d", code)
	}
	if !strings.Contains(body, ids[0]) || !strings.Contains(body, ids[runsPerPage-1]) || strings.Contains(body, ids[runsPerPage]) {
		t.Error("page 1 does not hold the newest runs")
	}
	if strings.Index(body, ids[0]) > strings.Index(body, ids[1]) {
		t.Error("page 1 is not newest first")
	}
	// Times are relative, with the exact UTC time in the element.
	if !strings.Contains(body, "just now</time>") || !strings.Contains(body, "1 minute ago</time>") || !strings.Contains(body, ` UTC">`) {
		t.Error("run times are not shown relative")
	}
	if !strings.Contains(body, "&lt;b&gt;hi&lt;/b&gt;") || strings.Contains(body, "<b>hi</b>") {
		t.Error("the message is not escaped")
	}
	next := fmt.Sprintf(`href="%s?before=%s"`, base, ids[runsPerPage-1])
	if !strings.Contains(body, next) {
		t.Fatalf("no link to the next page %s", next)
	}
	_, body = o.get(base + "?before=" + ids[runsPerPage-1])
	if !strings.Contains(body, ids[runsPerPage]) || !strings.Contains(body, ids[len(ids)-1]) || strings.Contains(body, ids[runsPerPage-1]+"\"") || strings.Contains(body, "before=") {
		t.Errorf("page 2:\n%s", body)
	}
	// A run of another workspace in before= gives an empty page.
	other := id.New("ws")
	o.exec(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w2', '1.17.1')`, other, o.orgID, o.projectID)
	otherRun, _ := o.addRun(other, "applied", 0)
	if _, body := o.get(base + "?before=" + otherRun); !strings.Contains(body, "No runs yet.") {
		t.Error("before= of another workspace lists runs")
	}
}

func TestRunPage(t *testing.T) {
	o := newOrgFixture(t, "read")
	runID, _ := o.addRun(o.wsID, "planned", 0)
	o.exec(`UPDATE runs SET has_changes = true, target_addrs = '{terraform_data.a}' WHERE id = $1`, runID)
	o.exec(`UPDATE plans SET status = 'finished', resource_additions = 1, resource_changes = 0, resource_destructions = 2 WHERE run_id = $1`, runID)
	code, body := o.get("/app/runs/" + runID)
	if code != http.StatusOK {
		t.Fatalf("run: %d", code)
	}
	for _, want := range []string{"Needs confirmation", "Yes (1 to add, 0 to change, 2 to destroy)", "<code>terraform_data.a</code>", `href="/app/runs/` + runID + `/plan/log.txt"`, "terraform apply", "octocat"} {
		if !strings.Contains(body, want) {
			t.Errorf("run page lacks %q", want)
		}
	}
	// The apply has not started: no log.
	if strings.Contains(body, "/apply/log") {
		t.Error("link to a pending apply's log")
	}
	// The status is shown once, in the heading; the API value is in the
	// details. A reader of a planned run is pointed to the CLI first.
	if strings.Count(body, "Needs confirmation") != 1 || !strings.Contains(body, `<h1>Run `+runID+` <span class="status status-planned">Needs confirmation</span></h1>`) ||
		!strings.Contains(body, "<th>Status (API value)</th><td><code>planned</code></td>") {
		t.Errorf("status:\n%s", body)
	}
	if a, b := strings.Index(body, "<h2>Next steps</h2>"), strings.Index(body, "in <code>terraform apply</code>"); a < 0 || b < a || b > strings.Index(body, "<h2>plan</h2>") {
		t.Errorf("next steps:\n%s", body)
	}
	if code, _ := o.get("/app/runs/run-missing"); code != http.StatusNotFound {
		t.Errorf("unknown run: %d", code)
	}
}

// A run with nothing left to do has no "Next steps" section.
func TestRunPageWithoutNextSteps(t *testing.T) {
	o := newOrgFixture(t, "read")
	runID, _ := o.addRun(o.wsID, "applied", 0)
	if _, body := o.get("/app/runs/" + runID); strings.Contains(body, "Next steps") || !strings.Contains(body, "<h2>Details</h2>") {
		t.Errorf("applied run:\n%s", body)
	}
}

// A run from GitHub shows where it came from, for approvers.
func TestRunPageFromGitHub(t *testing.T) {
	o := newOrgFixture(t, "read")
	const sha = "0123456789abcdef0123456789abcdef01234567"
	push, _ := o.addRun(o.wsID, "planned", 0)
	o.exec(`UPDATE configuration_versions SET source = 'github', vcs_repo_id = 555, vcs_repo_full_name = 'example-org/infra', vcs_branch = 'main',
  vcs_commit_sha = $2 WHERE id = (SELECT configuration_version_id FROM runs WHERE id = $1)`, push, sha)
	o.exec(`UPDATE runs SET source = 'github', created_by = 'system', vcs_installation_id = 9, vcs_repo_id = 555, vcs_commit_sha = $2,
  vcs_sender_id = 33, vcs_sender_login = '<b>pusher</b>', vcs_forced = true WHERE id = $1`, push, sha)
	code, body := o.get("/app/runs/" + push)
	if code != http.StatusOK {
		t.Fatalf("run: %d", code)
	}
	for _, want := range []string{"example-org/infra", `href="https://github.com/example-org/infra/commit/` + sha + `"`, "Pushed by",
		"&lt;b&gt;pusher&lt;/b&gt;", "force push", "&lt;b&gt;pusher&lt;/b&gt; (GitHub)"} {
		if !strings.Contains(body, want) {
			t.Errorf("run page lacks %q", want)
		}
	}
	if strings.Contains(body, "<b>pusher</b>") {
		t.Error("the login is not escaped")
	}

	// A pull request's run links to it and names its author.
	o.exec(`UPDATE runs SET vcs_pr_number = 7, vcs_forced = false, vcs_sender_login = 'octocat' WHERE id = $1`, push)
	_, body = o.get("/app/runs/" + push)
	if !strings.Contains(body, `href="https://github.com/example-org/infra/pull/7"`) || !strings.Contains(body, "Pull request author") || strings.Contains(body, "force push") {
		t.Errorf("pull request run:\n%s", body)
	}

	// A run from the CLI has no GitHub section.
	cli, _ := o.addRun(o.wsID, "planned", 0)
	if _, body := o.get("/app/runs/" + cli); strings.Contains(body, "<h2>GitHub</h2>") {
		t.Error("a CLI run shows a GitHub section")
	}
}

// Without a role, a workspace's overview, its runs and a run do not exist,
// and the project filter offers nothing.
func TestRunPagesNeedReadRole(t *testing.T) {
	o := newOrgFixture(t, "")
	runID, _ := o.addRun(o.wsID, "planned", 0)
	for _, path := range []string{"/app/orgs/example-org/workspaces/w", "/app/orgs/example-org/workspaces/w/runs", "/app/runs/" + runID} {
		if code, body := o.get(path); code != http.StatusNotFound || strings.Contains(body, runID) {
			t.Errorf("%s: %d", path, code)
		}
	}
	// The organization is the user's, but no workspace is readable.
	if code, body := o.get("/app/orgs/example-org/workspaces"); code != http.StatusOK || strings.Contains(body, `/workspaces/w"`) || strings.Contains(body, "<select") {
		t.Errorf("workspace list: %d", code)
	}
}
