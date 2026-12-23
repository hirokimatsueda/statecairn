package vcsrun

import (
	"context"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

// An installation's App comes from github_installations: NULL is the main
// App's.
func TestInstallationApps(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	if _, err := admin.Exec(ctx, `INSERT INTO github_installations (installation_id, account_login, account_id, app) VALUES (9, 'example-org', 1001, NULL),
  (10, 'example-org', 1001, 'team-a')`); err != nil {
		t.Fatal(err)
	}
	lookup := InstallationApps(app)
	if name, err := lookup(ctx, 9); err != nil || name != "" {
		t.Errorf("installation 9: %q %v", name, err)
	}
	if name, err := lookup(ctx, 10); err != nil || name != "team-a" {
		t.Errorf("installation 10: %q %v", name, err)
	}
	if _, err := lookup(ctx, 11); err == nil || !strings.Contains(err.Error(), "not recorded") {
		t.Errorf("installation 11: %v", err)
	}
}
