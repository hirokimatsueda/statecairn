package auth_test

import (
	"errors"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

func TestRevokeToken(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	seedOrg(t, admin)
	teamTok, teamID, _, err := auth.IssueToken(ctx, app, auth.Team, "team-a", "system", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, userID, _, err := auth.IssueToken(ctx, app, auth.User, "user-1", "user-1", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// With an owner, only that owner's token matches.
	if err := auth.RevokeToken(ctx, app, teamID, "user-1", "user-1", nil); !errors.Is(err, auth.ErrNoSuchToken) {
		t.Errorf("revoke another owner's token: %v", err)
	}
	if err := auth.RevokeToken(ctx, app, teamID, "", "system", map[string]any{"source": "cli"}); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(ctx, app, "Bearer "+teamTok); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("revoked team token works: %v", err)
	}
	if err := auth.RevokeToken(ctx, app, teamID, "", "system", nil); !errors.Is(err, auth.ErrNoSuchToken) {
		t.Errorf("revoke twice: %v", err)
	}
	if err := auth.RevokeToken(ctx, app, "at-missing", "", "system", nil); !errors.Is(err, auth.ErrNoSuchToken) {
		t.Errorf("revoke a missing token: %v", err)
	}

	// The team token's revocation is recorded under its organization.
	var revokes []auditRow
	for _, r := range auditRows(t, admin) {
		if r.action == "api_token.revoke" {
			revokes = append(revokes, r)
		}
	}
	if len(revokes) != 1 || revokes[0] != (auditRow{"org-1", "system", "api_token.revoke", "api_token", teamID, "success", `{"source": "cli"}`}) {
		t.Errorf("revocation entries %+v", revokes)
	}

	// Listing never includes values; inactive ones only on request.
	active, err := auth.ListTokens(ctx, app, "", false)
	if err != nil || len(active) != 1 || active[0].ID != userID {
		t.Errorf("active tokens: %+v, %v", active, err)
	}
	all, err := auth.ListTokens(ctx, app, "team-a", true)
	if err != nil || len(all) != 1 || all[0].ID != teamID || all[0].RevokedAt == nil || all[0].Active(time.Now()) {
		t.Errorf("team-a tokens: %+v, %v", all, err)
	}
}

func TestRevokeOwnerTokensAndEndSessions(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	seedOrg(t, admin)
	var toks []string
	for range 3 {
		tok, _, _, err := auth.IssueToken(ctx, app, auth.User, "user-1", "user-1", "", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		toks = append(toks, tok)
	}
	if _, _, _, err := auth.IssueToken(ctx, app, auth.Team, "team-a", "system", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	mustExec(t, admin, "INSERT INTO sessions (id_sha256, user_id, csrf_secret, expires_at) VALUES (sha256('a'), 'user-1', sha256('x'), now() + interval '1 hour'), (sha256('b'), 'user-1', sha256('y'), now() + interval '1 hour')")

	ids, err := auth.RevokeOwnerTokens(ctx, app, auth.User, "user-1", "system", map[string]any{"reason": "test"})
	if err != nil || len(ids) != 3 {
		t.Fatalf("revoked %v, %v", ids, err)
	}
	for _, tok := range toks {
		if _, err := auth.Authenticate(ctx, app, "Bearer "+tok); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Error("a revoked user token still works")
		}
	}
	// The team's token is untouched.
	if left, _ := auth.ListTokens(ctx, app, "team-a", false); len(left) != 1 {
		t.Errorf("team tokens left: %d", len(left))
	}

	n, err := auth.EndSessions(ctx, app, "user-1", "system", map[string]any{"reason": "test"})
	if err != nil || n != 2 {
		t.Fatalf("ended %d sessions, %v", n, err)
	}
	var sessions, revocations, ends int
	if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM sessions),
  (SELECT count(*) FROM audit_log WHERE action = 'api_token.revoke'),
  (SELECT count(*) FROM audit_log WHERE action = 'session.end_all' AND target_id = 'user-1' AND details->>'sessions' = '2')`).Scan(&sessions, &revocations, &ends); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 || revocations != 3 || ends != 1 {
		t.Errorf("sessions %d, revocations %d, end_all entries %d", sessions, revocations, ends)
	}
}
