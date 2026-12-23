package ui

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/githubapp"
)

// stubFinder answers like a project App installed on example-org/infra
// (installation 77) and on another-org/infra (a GitHub organization that
// may not sign in).
type stubFinder struct{}

func (stubFinder) RepoInstallation(_ context.Context, owner, repo string) (githubapp.Installation, error) {
	switch owner + "/" + repo {
	case "example-org/infra":
		return githubapp.Installation{ID: 77, AccountLogin: "example-org", AccountID: 2002}, nil
	case "another-org/infra":
		return githubapp.Installation{ID: 79, AccountLogin: "another-org", AccountID: 9999}, nil
	}
	return githubapp.Installation{}, &githubapp.StatusError{Op: "get repository installation", Status: http.StatusNotFound}
}

func (stubFinder) Repository(_ context.Context, installation int64, owner, repo string) (githubapp.Repository, error) {
	return githubapp.Repository{ID: 555 + installation, FullName: owner + "/" + repo, DefaultBranch: "main"}, nil
}

// withProjectApps serves o with GitHub sign-in for example-org (ID 2002)
// and the project App team-a.
func withProjectApps(o *orgFixture) {
	o.t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		o.t.Fatal(err)
	}
	oauth, err := githubapp.NewOAuth(githubapp.OAuthConfig{ClientID: "Iv1.id", ClientSecret: "the-secret"})
	if err != nil {
		o.t.Fatal(err)
	}
	app, err := githubapp.New(githubapp.Config{ClientID: "Iv1.id", PrivateKeyPEM: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})})
	if err != nil {
		o.t.Fatal(err)
	}
	o.h, err = NewHandler(o.app, Options{PublicURL: publicURL,
		GitHub: &GitHubLogin{OAuth: oauth, App: app, AllowedOrgs: []githubapp.Org{{Login: "example-org", ID: 2002}}},
		ProjectApps: func(name string) (RepoFinder, bool) {
			return stubFinder{}, name == "team-a"
		}})
	if err != nil {
		o.t.Fatal(err)
	}
}

const linkPath = overviewPage + "/github"

func (o *orgFixture) count(sql string) int {
	o.t.Helper()
	var n int
	if err := o.admin.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		o.t.Fatal(err)
	}
	return n
}

func (o *orgFixture) linkAudits(outcome string) []string {
	o.t.Helper()
	rows, err := o.admin.Query(context.Background(), `SELECT COALESCE(details->>'reason', details->>'app' || ' ' || (details->>'repo') || ' ' || (details->>'branch'))
FROM audit_log WHERE action = 'workspace.vcs_link' AND target_id = $1 AND outcome = $2 ORDER BY id`, o.wsID, outcome)
	if err != nil {
		o.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			o.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// A project's administrator links its workspace to a repository that the
// project's App reaches, on its default branch, and changes the link;
// each link is audited.
func TestLinkRepository(t *testing.T) {
	o := newOrgFixture(t, "admin")
	withProjectApps(o)
	if _, body := o.get(overviewPage); strings.Contains(body, `action="`+linkPath+`"`) {
		t.Fatal("the form is offered without a project App")
	}
	o.exec(`INSERT INTO project_github_apps (project_id, app) VALUES ($1, 'team-a')`, o.projectID)
	if _, body := o.get(overviewPage); !strings.Contains(body, `action="`+linkPath+`"`) || !strings.Contains(body, "Link to a repository") {
		t.Fatalf("the form is not offered:\n%s", body)
	}

	form := url.Values{"repo": {"example-org/infra"}, "working_directory": {"envs/prod"}, "trigger_prefixes": {"modules\r\n\r\n shared \n"},
		"pr_plans": {"on"}, "branch": {"feature"}}
	rec := o.postForm(linkPath, form)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != overviewPage+"#repository" {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	var n int
	if err := o.admin.QueryRow(context.Background(), `SELECT count(*) FROM workspace_vcs v JOIN github_installations i ON i.installation_id = v.installation_id
WHERE v.workspace_id = $1 AND v.installation_id = 77 AND v.repo_id = 632 AND v.branch = 'main' AND v.working_directory = 'envs/prod'
  AND v.trigger_prefixes = '{modules,shared}' AND v.pr_plans_enabled AND NOT v.apply_on_merge AND i.app = 'team-a'`, o.wsID).Scan(&n); err != nil || n != 1 {
		t.Errorf("the link is not stored as given (the default branch, the App's installation): %d %v", n, err)
	}
	_, body := o.get(overviewPage)
	if !strings.Contains(body, "Change the link") || !strings.Contains(body, `value="envs/prod"`) {
		t.Errorf("the form does not show the link:\n%s", body)
	}
	if rec := o.postForm(linkPath, url.Values{"repo": {"example-org/infra"}, "apply_on_merge": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("change: %d %s", rec.Code, rec.Body)
	}
	if got := strings.Join(o.linkAudits("success"), ","); got != "team-a example-org/infra main,team-a example-org/infra main" {
		t.Errorf("audited %s", got)
	}

	// Refusals, each audited with its reason.
	for _, c := range []struct {
		form   url.Values
		status int
	}{
		{url.Values{"repo": {"example-org/missing"}}, http.StatusUnprocessableEntity},
		{url.Values{"repo": {"another-org/infra"}}, http.StatusUnprocessableEntity},
	} {
		if rec := o.postForm(linkPath, c.form); rec.Code != c.status {
			t.Errorf("%v: %d %s", c.form, rec.Code, rec.Body)
		}
	}
	for _, f := range []url.Values{{"repo": {"infra"}}, {"repo": {"example-org/infra"}, "working_directory": {"../x"}}} {
		if rec := o.postForm(linkPath, f); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%v: %d", f, rec.Code)
		}
	}
	// A link the owners made, through the main App, stays theirs.
	o.exec(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (78, 'example-org', 2002)`)
	o.exec(`UPDATE workspace_vcs SET installation_id = 78 WHERE workspace_id = $1`, o.wsID)
	if rec := o.postForm(linkPath, url.Values{"repo": {"example-org/infra"}}); rec.Code != http.StatusConflict {
		t.Errorf("a link by the owners: %d", rec.Code)
	}
	if _, body := o.get(overviewPage); strings.Contains(body, `action="`+linkPath+`"`) || !strings.Contains(body, "owners linked this workspace") {
		t.Errorf("a link by the owners is offered for change:\n%s", body)
	}
	o.exec(`DELETE FROM workspace_vcs`)
	// An installation recorded for another App is never taken.
	o.exec(`UPDATE github_installations SET app = 'team-b' WHERE installation_id = 77`)
	if rec := o.postForm(linkPath, url.Values{"repo": {"example-org/infra"}}); rec.Code != http.StatusConflict {
		t.Errorf("another App's installation: %d", rec.Code)
	}
	// An App missing from the server's file, and no App.
	o.exec(`UPDATE project_github_apps SET app = 'team-z'`)
	if rec := o.postForm(linkPath, url.Values{"repo": {"example-org/infra"}}); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("an App not configured: %d", rec.Code)
	}
	o.exec(`DELETE FROM project_github_apps`)
	if rec := o.postForm(linkPath, url.Values{"repo": {"example-org/infra"}}); rec.Code != http.StatusConflict {
		t.Errorf("no App: %d", rec.Code)
	}
	want := "not_reachable,account,linked_by_owners,installation,app_not_configured,no_app"
	if got := strings.Join(o.linkAudits("denied"), ","); got != want {
		t.Errorf("denials audited %s, want %s", got, want)
	}
	if n := o.count(`SELECT count(*) FROM workspace_vcs`); n != 0 {
		t.Errorf("%d links after refusals", n)
	}
}

// Only the project's administrators link; an administrator of the
// workspace alone, through a workspace override, does not.
func TestLinkNeedsProjectAdmin(t *testing.T) {
	o := newOrgFixture(t, "maintain")
	withProjectApps(o)
	o.exec(`INSERT INTO project_github_apps (project_id, app) VALUES ($1, 'team-a')`, o.projectID)
	o.exec(`INSERT INTO workspace_team_roles (workspace_id, team_id, role) VALUES ($1, 'team-devs', 'admin')`, o.wsID)
	if _, body := o.get(overviewPage); strings.Contains(body, `action="`+linkPath+`"`) {
		t.Error("the form is offered to a workspace administrator")
	}
	if rec := o.postForm(linkPath, url.Values{"repo": {"example-org/infra"}}); rec.Code != http.StatusForbidden {
		t.Errorf("link: %d", rec.Code)
	}
	if n := o.count(`SELECT count(*) FROM audit_log WHERE action = 'project.admin' AND outcome = 'denied'`); n != 1 {
		t.Errorf("%d denials audited", n)
	}
	if n := o.count(`SELECT count(*) FROM workspace_vcs`); n != 0 {
		t.Errorf("%d links", n)
	}
}

const (
	listPage   = "/app/orgs/example-org/workspaces"
	createForm = `action="` + listPage + `"`
)

// A project's administrator creates a workspace linked to a repository
// that the project's App reaches, in one transaction.
func TestCreateLinkedWorkspace(t *testing.T) {
	o := newOrgFixture(t, "admin")
	withProjectApps(o)
	o.exec(`INSERT INTO tool_versions (tool, version, os_arch, download_url, sha256, created_by)
VALUES ('terraform', '1.17.1', 'linux_amd64', 'https://releases.example.com/t.zip', decode(repeat('00', 32), 'hex'), 'system')`)
	o.exec(`INSERT INTO tool_default_versions (tool, version) VALUES ('terraform', '1.17.1')`)
	if _, body := o.get(listPage); strings.Contains(body, createForm) {
		t.Fatal("the form is offered without a project App")
	}
	var project string
	if err := o.admin.QueryRow(context.Background(), `SELECT name FROM projects WHERE id = $1`, o.projectID).Scan(&project); err != nil {
		t.Fatal(err)
	}
	o.exec(`INSERT INTO project_github_apps (project_id, app) VALUES ($1, 'team-a')`, o.projectID)
	if _, body := o.get(listPage); !strings.Contains(body, createForm) || !strings.Contains(body, `<option value="`+project+`">`) {
		t.Fatalf("the form is not offered:\n%s", body)
	}

	form := url.Values{"name": {"infra-prod"}, "project": {project}, "repo": {"example-org/infra"}, "working_directory": {"envs/prod"}, "apply_on_merge": {"on"}}
	rec := o.postForm(listPage, form)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != listPage+"/infra-prod#repository" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if n := o.count(`SELECT count(*) FROM workspaces w JOIN workspace_vcs v ON v.workspace_id = w.id
WHERE w.name = 'infra-prod' AND w.execution_mode = 'remote' AND w.terraform_version = '1.17.1'
  AND v.installation_id = 77 AND v.branch = 'main' AND v.working_directory = 'envs/prod' AND NOT v.pr_plans_enabled AND v.apply_on_merge`); n != 1 {
		t.Errorf("the workspace is not created and linked as given: %d", n)
	}
	if n := o.count(`SELECT count(*) FROM audit_log a JOIN workspaces w ON w.id = a.target_id
WHERE w.name = 'infra-prod' AND a.outcome = 'success' AND a.action IN ('workspace.create', 'workspace.vcs_link')`); n != 2 {
		t.Errorf("%d successes audited", n)
	}

	// Refusals create nothing: a taken name (the link is rolled back
	// with it), a repository the App does not reach, a bad name.
	form.Set("name", "w")
	if rec := o.postForm(listPage, form); rec.Code != http.StatusConflict {
		t.Errorf("a taken name: %d", rec.Code)
	}
	form.Set("name", "other")
	form.Set("repo", "example-org/missing")
	if rec := o.postForm(listPage, form); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("not reachable: %d", rec.Code)
	}
	form.Set("name", "a b")
	if rec := o.postForm(listPage, form); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("a bad name: %d", rec.Code)
	}
	if n := o.count(`SELECT count(*) FROM workspaces`); n != 2 {
		t.Errorf("%d workspaces", n)
	}
	if n := o.count(`SELECT count(*) FROM workspace_vcs`); n != 1 {
		t.Errorf("%d links", n)
	}
	if got := o.count(`SELECT count(*) FROM audit_log WHERE action = 'workspace.create' AND outcome = 'denied' AND details->>'reason' IN ('name_taken', 'not_reachable')`); got != 2 {
		t.Errorf("%d denials audited", got)
	}
}

// Only the project's administrators create linked workspaces.
func TestCreateLinkedNeedsProjectAdmin(t *testing.T) {
	o := newOrgFixture(t, "maintain")
	withProjectApps(o)
	o.exec(`INSERT INTO project_github_apps (project_id, app) VALUES ($1, 'team-a')`, o.projectID)
	var project string
	if err := o.admin.QueryRow(context.Background(), `SELECT name FROM projects WHERE id = $1`, o.projectID).Scan(&project); err != nil {
		t.Fatal(err)
	}
	if _, body := o.get(listPage); strings.Contains(body, createForm) {
		t.Error("the form is offered to a maintainer")
	}
	rec := o.postForm(listPage, url.Values{"name": {"infra"}, "project": {project}, "repo": {"example-org/infra"}})
	if rec.Code != http.StatusForbidden {
		t.Errorf("create: %d", rec.Code)
	}
	if n := o.count(`SELECT count(*) FROM workspaces`); n != 1 {
		t.Errorf("%d workspaces", n)
	}
}
