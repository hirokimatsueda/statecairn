package migrations_test

import (
	"context"
	"errors"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/db/migrate"
	"github.com/hirokimatsueda/statecairn/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// SQLSTATE codes used below.
const (
	uniqueViolation       = "23505"
	checkViolation        = "23514"
	insufficientPrivilege = "42501"
)

func migrated(t *testing.T) *pgx.Conn {
	t.Helper()
	conn := dbtest.Connect(t, dbtest.New(t))
	if _, err := migrate.Apply(context.Background(), conn, migrations.FS); err != nil {
		t.Fatal(err)
	}
	return conn
}

// execAs runs one statement in its own transaction with the privileges of
// role, then rolls the transaction back.
func execAs(t *testing.T, conn *pgx.Conn, role, sql string, args ...any) error {
	t.Helper()
	ctx := context.Background()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, sql, args...)
	return err
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func mustExec(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestProjectNamesAreUniqueIgnoringCase(t *testing.T) {
	conn := migrated(t)
	mustExec(t, conn, "INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org'), ('org-2', 'other-org')")
	mustExec(t, conn, "INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'Team-A')")

	_, err := conn.Exec(context.Background(), "INSERT INTO projects (id, organization_id, name) VALUES ('prj-2', 'org-1', 'team-a')")
	if sqlState(err) != uniqueViolation {
		t.Errorf("same name with different case: err = %v, want unique violation", err)
	}
	// The same name in another organization is allowed.
	mustExec(t, conn, "INSERT INTO projects (id, organization_id, name) VALUES ('prj-3', 'org-2', 'team-a')")
}

func TestOneDefaultProjectPerOrganization(t *testing.T) {
	conn := migrated(t)
	mustExec(t, conn, "INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')")
	mustExec(t, conn, "INSERT INTO projects (id, organization_id, name, is_default) VALUES ('prj-1', 'org-1', 'Default Project', true)")

	_, err := conn.Exec(context.Background(), "INSERT INTO projects (id, organization_id, name, is_default) VALUES ('prj-2', 'org-1', 'second', true)")
	if sqlState(err) != uniqueViolation {
		t.Errorf("second default project: err = %v, want unique violation", err)
	}
}

func TestNameConstraints(t *testing.T) {
	conn := migrated(t)
	mustExec(t, conn, "INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')")
	mustExec(t, conn, "INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'team-a')")

	bad := []struct {
		name, sql string
	}{
		{"organization with slash", "INSERT INTO organizations (id, name) VALUES ('org-2', 'a/b')"},
		{"project too short", "INSERT INTO projects (id, organization_id, name) VALUES ('prj-2', 'org-1', 'ab')"},
		{"project with leading space", "INSERT INTO projects (id, organization_id, name) VALUES ('prj-2', 'org-1', ' abc')"},
		{"workspace with dot", "INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', 'org-1', 'prj-1', 'a.b', '1.17.1')"},
		{"workspace with path", "INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', 'org-1', 'prj-1', '../x', '1.17.1')"},
		{"lock without holder", "INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version, locked_by_kind) VALUES ('ws-1', 'org-1', 'prj-1', 'ws', '1.17.1', 'run')"},
	}
	for _, c := range bad {
		_, err := conn.Exec(context.Background(), c.sql)
		if sqlState(err) != checkViolation {
			t.Errorf("%s: err = %v, want check violation", c.name, err)
		}
	}
}

// The application's role may append to the audit log and read it, but not
// change or remove entries (docs/security/threat-model.md T-8).
func TestAuditLogIsAppendOnlyForApplication(t *testing.T) {
	conn := migrated(t)
	mustExec(t, conn, "INSERT INTO audit_log (principal_id, action, target_type, target_id, outcome) VALUES ('system', 'test.seed', 'test', 'x', 'success')")

	insert := "INSERT INTO audit_log (principal_id, action, target_type, target_id, outcome) VALUES ('system', 'test.insert', 'test', 'x', 'success')"
	if err := execAs(t, conn, dbtest.AppRole, insert); err != nil {
		t.Errorf("INSERT as %s: %v", dbtest.AppRole, err)
	}
	if err := execAs(t, conn, dbtest.AppRole, "SELECT count(*) FROM audit_log"); err != nil {
		t.Errorf("SELECT as %s: %v", dbtest.AppRole, err)
	}
	for _, sql := range []string{
		"UPDATE audit_log SET outcome = 'error'",
		"DELETE FROM audit_log",
		"TRUNCATE audit_log",
	} {
		if err := execAs(t, conn, dbtest.AppRole, sql); sqlState(err) != insufficientPrivilege {
			t.Errorf("%s as %s: err = %v, want insufficient privilege", sql, dbtest.AppRole, err)
		}
	}
}

func TestApplicationCanManageResources(t *testing.T) {
	conn := migrated(t)
	ctx := context.Background()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+dbtest.AppRole); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')",
		"INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'team-a')",
		"INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', 'org-1', 'prj-1', 'ws', '1.17.1')",
		"INSERT INTO workspace_tags (workspace_id, key, value) VALUES ('ws-1', 'env', 'dev')",
		"UPDATE workspaces SET locked_by_kind = 'principal', locked_by_id = 'user-1', locked_at = now() WHERE id = 'ws-1'",
		"DELETE FROM workspaces WHERE id = 'ws-1'",
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatalf("%s as %s: %v", sql, dbtest.AppRole, err)
		}
	}
}

// The application's role must not be able to change the schema or the
// migration history.
func TestApplicationCannotAlterSchema(t *testing.T) {
	conn := migrated(t)
	for _, sql := range []string{
		"DROP TABLE audit_log",
		"ALTER TABLE audit_log DROP COLUMN details",
		"DELETE FROM schema_migrations",
		"INSERT INTO schema_migrations (version, name, sha256) VALUES (99, 'x', 'x')",
	} {
		if err := execAs(t, conn, dbtest.AppRole, sql); sqlState(err) != insufficientPrivilege {
			t.Errorf("%s as %s: err = %v, want insufficient privilege", sql, dbtest.AppRole, err)
		}
	}
}

// API tokens are revoked, never deleted, so that audit entries keep
// pointing at them; and only a 32-byte SHA-256 can be stored.
func TestAPITokens(t *testing.T) {
	conn := migrated(t)
	mustExec(t, conn, "INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')")
	mustExec(t, conn, "INSERT INTO teams (id, organization_id, name) VALUES ('team-1', 'org-1', 'owners')")
	insert := "INSERT INTO api_tokens (id, token_sha256, owner_kind, owner_id, created_by, expires_at) VALUES ($1, $2, 'team', 'team-1', 'system', now() + interval '1 day')"
	mustExec(t, conn, insert, "at-1", make([]byte, 32))

	if err := execAs(t, conn, dbtest.AppRole, "UPDATE api_tokens SET revoked_at = now() WHERE id = 'at-1'"); err != nil {
		t.Errorf("revoke as %s: %v", dbtest.AppRole, err)
	}
	if err := execAs(t, conn, dbtest.AppRole, "DELETE FROM api_tokens"); sqlState(err) != insufficientPrivilege {
		t.Errorf("delete as %s: err = %v, want insufficient privilege", dbtest.AppRole, err)
	}
	if err := execAs(t, conn, dbtest.AppRole, insert, "at-2", []byte("sc1_plaintext")); sqlState(err) != checkViolation {
		t.Errorf("token that is not a SHA-256: err = %v, want check violation", err)
	}
	if err := execAs(t, conn, dbtest.AppRole,
		"INSERT INTO api_tokens (id, token_sha256, owner_kind, owner_id, created_by, expires_at) VALUES ('at-3', $1, 'team', 'team-1', 'system', now() - interval '1 day')",
		make([]byte, 32)); sqlState(err) != checkViolation {
		t.Errorf("token without a future expiry: err = %v, want check violation", err)
	}
}

func TestStateRollbackRequests(t *testing.T) {
	conn := migrated(t)
	ctx := context.Background()
	mustExec(t, conn, "INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')")
	mustExec(t, conn, "INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'team-a')")
	mustExec(t, conn, "INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', 'org-1', 'prj-1', 'ws', '1.17.1')")
	mustExec(t, conn, `INSERT INTO state_versions (id, workspace_id, serial, md5, status, created_by, finalized_at)
VALUES ('sv-1', 'ws-1', 1, '\x00000000000000000000000000000000', 'finalized', 'system', now())`)

	insert := "INSERT INTO state_rollback_requests (id, workspace_id, target_version_id, reason, status, started_at, finished_at) VALUES ($1, 'ws-1', 'sv-1', $2, $3, $4, $5)"
	var none *string
	now := "2026-12-01T00:00:00Z"
	if err := execAs(t, conn, "statecairn_app", insert, "srr-1", "bad apply", "requested", none, none); err != nil {
		t.Errorf("application cannot request: %v", err)
	}
	for _, tc := range []struct {
		name                  string
		id, reason, status    string
		startedAt, finishedAt *string
	}{
		{"empty reason", "srr-1", "", "requested", nil, nil},
		{"bad id", "rr-1", "x", "requested", nil, nil},
		{"requested but started", "srr-1", "x", "requested", &now, nil},
		{"processing not started", "srr-1", "x", "processing", nil, nil},
		{"failed not finished", "srr-1", "x", "failed", &now, nil},
		{"processing finished", "srr-1", "x", "processing", &now, &now},
		{"unknown status", "srr-1", "x", "done", &now, &now},
	} {
		if err := execAs(t, conn, "statecairn_app", insert, tc.id, tc.reason, tc.status, tc.startedAt, tc.finishedAt); sqlState(err) != checkViolation {
			t.Errorf("%s: err = %v, want check violation", tc.name, err)
		}
	}
	// An expired request was never started.
	mustExec(t, conn, insert, "srr-0", "x", "expired", none, &now)

	// One open request per workspace; finished ones do not count.
	mustExec(t, conn, insert, "srr-1", "x", "processing", &now, none)
	if _, err := conn.Exec(ctx, insert, "srr-2", "x", "requested", none, none); sqlState(err) != uniqueViolation {
		t.Errorf("second open request: err = %v, want unique violation", err)
	}
	mustExec(t, conn, "UPDATE state_rollback_requests SET status = 'succeeded', finished_at = now() WHERE id = 'srr-1'")
	mustExec(t, conn, insert, "srr-2", "x", "requested", none, none)

	// Requests go with their workspace.
	if err := execAs(t, conn, "statecairn_app", "DELETE FROM state_rollback_requests"); sqlState(err) != insufficientPrivilege {
		t.Errorf("application deletes requests: err = %v", err)
	}
	mustExec(t, conn, "DELETE FROM workspaces WHERE id = 'ws-1'")
	var n int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM state_rollback_requests").Scan(&n); err != nil || n != 0 {
		t.Errorf("%d requests left, %v", n, err)
	}
}

// The maintenance table has one row, which the application may read and
// update but not add to or delete; a reason goes with the mode on.
func TestMaintenanceTable(t *testing.T) {
	conn := migrated(t)
	for _, sql := range []string{
		"INSERT INTO maintenance (id) VALUES (true)",
		"DELETE FROM maintenance",
	} {
		if err := execAs(t, conn, "statecairn_app", sql); sqlState(err) != insufficientPrivilege {
			t.Errorf("%s: err = %v, want insufficient privilege", sql, err)
		}
	}
	if err := execAs(t, conn, "statecairn_app", "UPDATE maintenance SET enabled = true, reason = 'x', since = now()"); err != nil {
		t.Errorf("application cannot turn it on: %v", err)
	}
	if _, err := conn.Exec(context.Background(), "INSERT INTO maintenance (id) VALUES (false)"); sqlState(err) != checkViolation {
		t.Errorf("second row: err = %v, want check violation", err)
	}
	for _, sql := range []string{
		"UPDATE maintenance SET enabled = true",
		"UPDATE maintenance SET enabled = true, reason = 'x'",
		"UPDATE maintenance SET enabled = true, reason = '', since = now()",
		"UPDATE maintenance SET reason = 'x', since = now()",
	} {
		if err := execAs(t, conn, "statecairn_app", sql); sqlState(err) != checkViolation {
			t.Errorf("%s: err = %v, want check violation", sql, err)
		}
	}
}

// A GitHub event may be dropped, and nothing else
// new.
func TestGitHubEventStatuses(t *testing.T) {
	conn := migrated(t)
	mustExec(t, conn, "INSERT INTO github_deliveries (delivery_id, event, outcome) VALUES ('d-1', 'push', 'queued')")
	mustExec(t, conn, "INSERT INTO github_events (delivery_id, event, payload) VALUES ('d-1', 'push', '{}')")
	if err := execAs(t, conn, "statecairn_app", "UPDATE github_events SET status = 'dropped'"); err != nil {
		t.Errorf("dropped: %v", err)
	}
	if err := execAs(t, conn, "statecairn_app", "UPDATE github_events SET status = 'held'"); sqlState(err) != checkViolation {
		t.Errorf("held: err = %v, want check violation", err)
	}
}
