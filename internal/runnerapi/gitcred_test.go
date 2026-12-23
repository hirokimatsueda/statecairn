package runnerapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runner"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runs/runstest"
)

// stubTokens stands in for the App: one token per installation, naming the
// repositories it was asked for.
type stubTokens struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (s *stubTokens) ContentsReadToken(_ context.Context, installation int64, ids []int64) (string, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return "", time.Time{}, s.err
	}
	call, _ := json.Marshal(map[string]any{"installation": installation, "ids": ids})
	s.calls = append(s.calls, string(call))
	return "ghs_" + strings.Trim(string(call), "{}"), time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC), nil
}

func (f *fixture) withModuleTokens(tokens ModuleTokens) {
	f.t.Helper()
	q, err := queue.New(f.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		f.t.Fatal(err)
	}
	if f.h, err = NewHandler(f.app, Options{Auth: f.auth, Queue: q, States: f.store, Secrets: f.secrets, ModuleTokens: tokens}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) gitCredentials(token string) (int, []runner.GitCredential) {
	f.t.Helper()
	rec := f.do(http.MethodGet, "/git-credentials", token, nil)
	var creds []runner.GitCredential
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &creds); err != nil {
			f.t.Fatalf("%s: %v", rec.Body, err)
		}
	}
	return rec.Code, creds
}

// A runner of the organization's run gets, per installation, a token for
// the organization's module repositories only, in
// either phase; the handing out is audited without the token.
func TestGitCredentials(t *testing.T) {
	f := newFixture(t)
	stub := &stubTokens{}
	f.withModuleTokens(stub)
	_, planTok := f.run("planning", true, runs.PlanPhase)

	// Nothing registered: an empty list, no call to GitHub, nothing audited.
	if code, creds := f.gitCredentials(planTok); code != http.StatusOK || creds == nil || len(creds) != 0 || len(stub.calls) != 0 {
		t.Fatalf("no repositories: %d %v %v", code, creds, stub.calls)
	}

	f.sql(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (42, 'example-org', 1001), (43, 'other-owner', 1002), (44, 'not-ours', 1003)`)
	f.sql(`INSERT INTO organizations (id, name) VALUES ('org-other', 'other-org')`)
	f.sql(`INSERT INTO module_repositories (organization_id, repo_id, installation_id, repo_full_name) VALUES
  ($1, 700, 42, 'example-org/modules'), ($1, 555, 42, 'example-org/infra'), ($1, 900, 43, 'other-owner/shared'),
  ('org-other', 800, 44, 'not-ours/secret')`, f.org)
	// The tokens are the main App's: an installation of a project App is
	// left out.
	f.sql(`INSERT INTO github_installations (installation_id, account_login, account_id, app) VALUES (45, 'example-org', 1001, 'team-a')`)
	f.sql(`INSERT INTO module_repositories (organization_id, repo_id, installation_id, repo_full_name) VALUES ($1, 701, 45, 'example-org/team-modules')`, f.org)
	code, creds := f.gitCredentials(planTok)
	if code != http.StatusOK || len(creds) != 2 || creds[0].Owner != "example-org" || creds[1].Owner != "other-owner" {
		t.Fatalf("credentials: %d %+v", code, creds)
	}
	want := []string{`{"ids":[555,700],"installation":42}`, `{"ids":[900],"installation":43}`}
	if !slices.Equal(stub.calls, want) {
		t.Errorf("tokens asked for %v, want %v", stub.calls, want)
	}
	if creds[0].Token == "" || !creds[0].ExpiresAt.Equal(time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)) {
		t.Errorf("credential %+v", creds[0])
	}
	var details string
	if err := f.admin.QueryRow(context.Background(), `SELECT details::text FROM audit_log WHERE action = 'github.module_token'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(details, "ghs_") || !strings.Contains(details, `"repositories": 3`) || !strings.Contains(details, `"installation_ids": [42, 43]`) {
		t.Errorf("audit details %s", details)
	}

	// The apply's init needs them too.
	f.sql(`UPDATE workspaces SET current_run_id = NULL, locked_by_kind = NULL, locked_by_id = NULL, locked_at = NULL WHERE id = $1`, f.ws)
	_, applyTok := f.run("applying", false, runs.ApplyPhase)
	if code, creds := f.gitCredentials(applyTok); code != http.StatusOK || len(creds) != 2 {
		t.Errorf("apply: %d %+v", code, creds)
	}

	// Without credentials, nothing.
	if code, _ := f.gitCredentials(""); code != http.StatusUnauthorized {
		t.Errorf("without a token: %d", code)
	}
	// GitHub failing is 502 and tells nothing more.
	stub.err = errors.New("github is down")
	if rec := f.do(http.MethodGet, "/git-credentials", planTok, nil); rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "down") {
		t.Errorf("GitHub failing: %d %s", rec.Code, rec.Body)
	}
}

// Without the App, runners get no credentials even if repositories are
// registered.
func TestGitCredentialsWithoutApp(t *testing.T) {
	f := newFixture(t)
	_, tok := f.run("planning", true, runs.PlanPhase)
	f.sql(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (42, 'example-org', 1001)`)
	f.sql(`INSERT INTO module_repositories (organization_id, repo_id, installation_id, repo_full_name) VALUES ($1, 555, 42, 'example-org/infra')`, f.org)
	if code, creds := f.gitCredentials(tok); code != http.StatusOK || len(creds) != 0 {
		t.Errorf("%d %+v", code, creds)
	}
}
