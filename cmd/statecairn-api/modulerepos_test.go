package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

func TestModuleRepoCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	old := newApp
	newApp = func() (gitHubRepos, error) { return stubRepos{}, nil }
	t.Cleanup(func() { newApp = old })
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	list := func() string {
		t.Helper()
		var out strings.Builder
		if err := run(ctx, []string{"list-module-repos", "-organization", "example-org"}, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	audited := func(action string) int {
		t.Helper()
		var n int
		if err := admin.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = $1 AND organization_id = $2`, action, boot.OrganizationID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	add := []string{"add-module-repo", "-organization", "example-org", "-repo", "example-org/infra"}
	for range 2 { // adding again keeps one row
		if err := run(ctx, add, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	// Kept by the numeric ID the App gave, with its installation.
	if got := list(); got != "Example-Org/infra repo_id=555 installation=42\n" {
		t.Errorf("list = %q", got)
	}
	var login string
	if err := admin.QueryRow(ctx, `SELECT account_login FROM github_installations WHERE installation_id = 42`).Scan(&login); err != nil || login != "example-org" {
		t.Errorf("installation login %q, %v", login, err)
	}
	if n := audited("organization.module_repo_add"); n != 2 {
		t.Errorf("add audited %d times", n)
	}

	for _, args := range [][]string{
		{"add-module-repo", "-organization", "example-org", "-repo", "example-org/other"}, // the App is not installed
		{"add-module-repo", "-organization", "no-such-org", "-repo", "example-org/infra"},
		{"add-module-repo", "-organization", "example-org", "-repo", "infra"},
		{"add-module-repo", "-organization", "example-org", "-repo", "a/b/c"},
		{"add-module-repo", "-repo", "example-org/infra"},
		{"remove-module-repo", "-organization", "example-org", "-repo", "example-org/other"},
		{"remove-module-repo", "-organization", "example-org"},
		{"list-module-repos"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}

	// The name is matched without regard to case, as GitHub's are.
	if err := run(ctx, []string{"remove-module-repo", "-organization", "example-org", "-repo", "example-org/INFRA"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := list(); got != "" {
		t.Errorf("list after remove = %q", got)
	}
	if n := audited("organization.module_repo_remove"); n != 1 {
		t.Errorf("remove audited %d times", n)
	}
}
