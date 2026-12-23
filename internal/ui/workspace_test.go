package ui

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/id"
)

// The overview shows the workspace's settings, the latest run, and the
// repository it is linked to or that it is not.
func TestOverview(t *testing.T) {
	o := newOrgFixture(t, "read")
	const page = "/app/orgs/example-org/workspaces/w"
	code, body := o.get(page)
	if code != http.StatusOK {
		t.Fatalf("overview: %d", code)
	}
	for _, want := range []string{"<h1>w</h1>", "<td>Default Project</td>", "<td>1.17.1</td>", "<td>Unlocked</td>",
		"This workspace is not linked to a repository.", "<th>Latest run</th><td>—</td>", "<th>Provider lock file</th><td>Required</td>"} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %q:\n%s", want, body)
		}
	}

	runID, _ := o.addRun(o.wsID, "planned", 0)
	o.exec(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (42, 'example-org', 1001)`)
	o.exec(`INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch, working_directory, apply_on_merge)
VALUES ($1, 42, 987654321012, 'example-org/<b>infra</b>', 'main', 'envs/prod', false)`, o.wsID)
	o.exec(`UPDATE workspaces SET locked_by_kind = 'run', locked_by_id = $2, locked_at = now(), provider_lock_required = false WHERE id = $1`, o.wsID, runID)
	_, body = o.get(page)
	for _, want := range []string{
		"<th>Provider lock file</th><td>Not required</td>",
		`Locked by run <a href="/app/runs/` + runID + `">` + runID + `</a>`,
		`<a href="/app/runs/` + runID + `">` + runID + `</a> <span class="status status-planned">Needs confirmation</span>`,
		"<td>example-org/&lt;b&gt;infra&lt;/b&gt;</td>", "<td>main</td>", "<code>envs/prod</code>",
		"<th>Plan on pull requests</th><td>On</td>", "<th>Apply on merge</th><td>Off</td>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %q:\n%s", want, body)
		}
	}
	// The repository's numeric ID, which matching uses, is not shown. The ID
	// is long so that random IDs and tokens in the page cannot contain it.
	if strings.Contains(body, "987654321012") {
		t.Error("the overview shows the repository ID")
	}

	// A lock held by a user shows the login, and the reason, escaped.
	o.exec(`UPDATE workspaces SET locked_by_kind = 'principal', locked_by_id = 'user-1', locked_reason = '<i>maintenance</i>' WHERE id = $1`, o.wsID)
	if _, body = o.get(page); !strings.Contains(body, "Locked by &lt;b&gt;octocat&lt;/b&gt;") || !strings.Contains(body, "Reason: &lt;i&gt;maintenance&lt;/i&gt;") {
		t.Errorf("principal lock:\n%s", body)
	}
	// So does a lock held by a team.
	o.exec(`UPDATE workspaces SET locked_by_kind = 'principal', locked_by_id = 'team-devs', locked_reason = '' WHERE id = $1`, o.wsID)
	if _, body = o.get(page); !strings.Contains(body, "Locked by devs") || strings.Contains(body, "Reason:") {
		t.Errorf("team lock:\n%s", body)
	}

	if code, _ := o.get("/app/orgs/example-org/workspaces/missing"); code != http.StatusNotFound {
		t.Errorf("missing workspace: %d", code)
	}
}

// The list shows a workspace's first tags by key and how many more it
// has; the overview shows all of them. Values are escaped.
func TestWorkspaceTags(t *testing.T) {
	o := newOrgFixture(t, "read")
	const list, page = "/app/orgs/example-org/workspaces", "/app/orgs/example-org/workspaces/w"
	if _, body := o.get(list); !strings.Contains(body, "<td>—</td>") {
		t.Errorf("list without tags:\n%s", body)
	}
	if _, body := o.get(page); !strings.Contains(body, "<p>No tags.</p>") {
		t.Errorf("overview without tags:\n%s", body)
	}

	for _, kv := range [][2]string{{"g", "7"}, {"a", "1"}, {"f", "6"}, {"b", ""}, {"e", "5"}, {"c", "<b>x</b>"}, {"d", "4"}} {
		o.exec(`INSERT INTO workspace_tags (workspace_id, key, value) VALUES ($1, $2, $3)`, o.wsID, kv[0], kv[1])
	}
	_, body := o.get(list)
	if want := "<td><code>a=1</code> <code>b</code> <code>c=&lt;b&gt;x&lt;/b&gt;</code> <code>d=4</code> <code>e=5</code> +2</td>"; !strings.Contains(body, want) {
		t.Errorf("list lacks %q:\n%s", want, body)
	}
	_, body = o.get(page)
	for _, want := range []string{
		"<tr><td><code>a</code></td><td><code>1</code></td></tr>",
		"<tr><td><code>b</code></td><td>—</td></tr>",
		"<tr><td><code>c</code></td><td><code>&lt;b&gt;x&lt;/b&gt;</code></td></tr>",
		"<tr><td><code>g</code></td><td><code>7</code></td></tr>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<b>x</b>") {
		t.Error("a tag's value is not escaped")
	}
}

// The project filter lists the workspaces of one project. Its choices are
// the projects of readable workspaces only, and a project that does not
// exist, one with no readable workspace and a value that is not a
// project's name all answer alike.
func TestWorkspaceListProjectFilter(t *testing.T) {
	o := newOrgFixture(t, "read")
	// Another project the team may read, and one it may not.
	for _, p := range []struct{ name, ws, role string }{{"Network team", "net", "read"}, {"hidden", "secret-ws", ""}} {
		prj := id.New("prj")
		o.exec(`INSERT INTO projects (id, organization_id, name) VALUES ($1, $2, $3)`, prj, o.orgID, p.name)
		o.exec(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, $4, '1.17.1')`, id.New("ws"), o.orgID, prj, p.ws)
		if p.role != "" {
			o.exec(`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, 'team-devs', $2)`, prj, p.role)
		}
	}
	const list = "/app/orgs/example-org/workspaces"
	_, body := o.get(list)
	for _, want := range []string{`<option value="">All projects</option>`, `<option value="Default Project">`, `<option value="Network team">`,
		`href="/app/orgs/example-org/workspaces/w"`, `href="/app/orgs/example-org/workspaces/net"`} {
		if !strings.Contains(body, want) {
			t.Errorf("list lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `value="hidden"`) || strings.Contains(body, "secret-ws") {
		t.Errorf("the list shows a project without a role:\n%s", body)
	}

	_, body = o.get(list + "?project=" + url.QueryEscape("Network team"))
	if !strings.Contains(body, `href="/app/orgs/example-org/workspaces/net"`) || strings.Contains(body, `href="/app/orgs/example-org/workspaces/w"`) ||
		!strings.Contains(body, `<option value="Network team" selected>`) {
		t.Errorf("filtered:\n%s", body)
	}

	var answers []string
	for _, p := range []string{"hidden", "no-such-project", "x", strings.Repeat("a", 41), "../w"} {
		code, body := o.get(list + "?project=" + url.QueryEscape(p))
		if code != http.StatusOK || !strings.Contains(body, "No workspaces match this project.") || strings.Contains(body, `<tbody>`) {
			t.Errorf("%q: %d\n%s", p, code, body)
		}
		// The value is not echoed back, so the pages are identical.
		answers = append(answers, body)
	}
	for _, a := range answers[1:] {
		if a != answers[0] {
			t.Error("the filter answers differently for a project without readable workspaces and for one that does not exist")
		}
	}
}
