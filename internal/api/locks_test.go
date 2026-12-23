package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestLockUnlockForceUnlock(t *testing.T) {
	f := newFixture(t)
	wsID := f.createWS(wsBody("ws-dev", `,"relationships":{"project":{"data":{"type":"projects","id":"prj-dev"}}}`))
	base := "/api/v2/workspaces/" + wsID + "/actions/"
	reason := `{"data":{"attributes":{"reason":"Locked by Terraform"}}}`

	expect := func(name string, method, path, token, body string, want int, detail string) {
		t.Helper()
		rec := f.do(method, path, token, body)
		if rec.Code != want {
			t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, want)
		}
		if detail != "" && !strings.Contains(rec.Body.String(), detail) {
			t.Errorf("%s: body %s does not contain %q", name, rec.Body, detail)
		}
	}
	holder := func() (kind, id, why string) {
		t.Helper()
		var k, i *string
		if err := f.admin.QueryRow(context.Background(), `SELECT locked_by_kind, locked_by_id, locked_reason FROM workspaces WHERE id = $1`, wsID).Scan(&k, &i, &why); err != nil {
			t.Fatal(err)
		}
		if k != nil {
			kind, id = *k, *i
		}
		return kind, id, why
	}

	// read may not lock; another organization sees nothing.
	expect("read locks", http.MethodPost, base+"lock", f.dev, reason, http.StatusForbidden, "")
	expect("outsider locks", http.MethodPost, base+"lock", f.outsider, reason, http.StatusNotFound, "")

	f.exec("UPDATE project_team_roles SET role = 'write' WHERE team_id = 'team-dev'")
	rec := f.do(http.MethodPost, base+"lock", f.dev, reason)
	var d wsDoc
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &d) != nil || !d.Data.Attributes.Locked {
		t.Fatalf("lock: %d %s", rec.Code, rec.Body)
	}
	if k, i, why := holder(); k != "principal" || i != "team-dev" || why != "Locked by Terraform" {
		t.Fatalf("lock holder = %s %s %q", k, i, why)
	}
	expect("lock twice", http.MethodPost, base+"lock", f.dev, reason, http.StatusConflict, "already locked")

	// Only the holder unlocks; the 409 names the kind of holder in the
	// phrases go-tfe looks for.
	expect("unlock by another team", http.MethodPost, base+"unlock", f.owner, "", http.StatusConflict, "is locked by Team")
	f.exec("UPDATE workspaces SET locked_by_id = 'user-x' WHERE id = $1", wsID)
	expect("unlock of a user's lock", http.MethodPost, base+"unlock", f.dev, "", http.StatusConflict, "is locked by User")
	f.exec("UPDATE workspaces SET locked_by_kind = 'run', locked_by_id = 'run-x' WHERE id = $1", wsID)
	expect("unlock of a run's lock", http.MethodPost, base+"unlock", f.dev, "", http.StatusConflict, "is locked by Run")
	f.exec("UPDATE workspaces SET locked_by_kind = 'principal', locked_by_id = 'team-dev' WHERE id = $1", wsID)

	expect("force unlock by write", http.MethodPost, base+"force-unlock", f.dev, "", http.StatusForbidden, "")
	expect("unlock", http.MethodPost, base+"unlock", f.dev, "", http.StatusOK, "")
	if k, _, why := holder(); k != "" || why != "" {
		t.Fatalf("after unlock: %s %q", k, why)
	}
	expect("unlock twice", http.MethodPost, base+"unlock", f.dev, "", http.StatusConflict, "already unlocked")
	expect("force unlock of an unlocked workspace", http.MethodPost, base+"force-unlock", f.owner, "", http.StatusConflict, "already unlocked")

	// An empty body is a lock without a reason; an admin may release
	// anyone's lock.
	expect("lock without a body", http.MethodPost, base+"lock", f.dev, "", http.StatusOK, "")
	expect("force unlock", http.MethodPost, base+"force-unlock", f.owner, "", http.StatusOK, "")
	if k, _, _ := holder(); k != "" {
		t.Fatalf("after force unlock: %s", k)
	}

	var locks, unlocks, forced int
	var prev string
	if err := f.admin.QueryRow(context.Background(), `SELECT
  count(*) FILTER (WHERE action = 'workspace.lock'),
  count(*) FILTER (WHERE action = 'workspace.unlock'),
  count(*) FILTER (WHERE action = 'workspace.force_unlock'),
  max(details->>'previous_holder_id') FILTER (WHERE action = 'workspace.force_unlock')
FROM audit_log WHERE outcome = 'success'`).Scan(&locks, &unlocks, &forced, &prev); err != nil {
		t.Fatal(err)
	}
	if locks != 2 || unlocks != 1 || forced != 1 || prev != "team-dev" {
		t.Errorf("audit: %d locks, %d unlocks, %d force unlocks (previous %q)", locks, unlocks, forced, prev)
	}
}

func TestLockReason(t *testing.T) {
	f := newFixture(t)
	wsID := f.createWS(wsBody("ws-a", ""))
	path := "/api/v2/workspaces/" + wsID + "/actions/lock"
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"data":{"attributes":{"reason":"` + strings.Repeat("x", 257) + `"}}}`, http.StatusUnprocessableEntity},
		{`{"data":`, http.StatusBadRequest},
		{`{"other":{}}`, http.StatusBadRequest},
		{`{"data":{"attributes":{"reason":` + `"` + strings.Repeat("x", maxRequestBody) + `"}}}`, http.StatusRequestEntityTooLarge},
	} {
		if rec := f.do(http.MethodPost, path, f.owner, c.body); rec.Code != c.want {
			t.Errorf("body %.40s: %d, want %d", c.body, rec.Code, c.want)
		}
	}
	var locked bool
	if err := f.admin.QueryRow(context.Background(), `SELECT locked_by_kind IS NOT NULL FROM workspaces WHERE id = $1`, wsID).Scan(&locked); err != nil || locked {
		t.Errorf("a refused lock locked the workspace: %v %v", locked, err)
	}
	// go-tfe's body carries no resource type; it is accepted.
	if rec := f.do(http.MethodPost, path, f.owner, `{"data":{"type":"","attributes":{"reason":"Locked by Terraform"}}}`); rec.Code != http.StatusOK {
		t.Errorf("lock: %d %s", rec.Code, rec.Body)
	}
}
