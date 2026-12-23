package main

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runs/kubeexec"
)

func TestRunnerScopeCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, ws, boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run(ctx, []string{"runner-service-accounts", "-workspace", ws}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := ws + " plan " + kubeexec.ServiceAccount("project", boot.ProjectID, ws, runs.PlanPhase) + "\n" +
		ws + " apply " + kubeexec.ServiceAccount("project", boot.ProjectID, ws, runs.ApplyPhase) + "\n"
	if out.String() != want {
		t.Errorf("runner-service-accounts:\n%s", out.String())
	}

	out.Reset()
	if err := run(ctx, []string{"set-runner-scope", "-workspace", ws, "-scope", "workspace"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "sc-w-") {
		t.Errorf("set-runner-scope:\n%s", out.String())
	}
	var scope string
	var audited int
	if err := admin.QueryRow(ctx, `SELECT runner_scope, (SELECT count(*) FROM audit_log WHERE action = 'workspace.runner_scope' AND target_id = $1) FROM workspaces WHERE id = $1`, ws).Scan(&scope, &audited); err != nil || scope != "workspace" || audited != 1 {
		t.Errorf("scope %q, audited %d, %v", scope, audited, err)
	}
	// Setting the same scope again changes nothing.
	if err := run(ctx, []string{"set-runner-scope", "-workspace", ws, "-scope", "workspace"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'workspace.runner_scope'`).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("audited %d, %v", audited, err)
	}
	for _, args := range [][]string{
		{"set-runner-scope", "-workspace", ws, "-scope", "team"},
		{"set-runner-scope", "-workspace", ws},
		{"runner-service-accounts"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	if err := run(ctx, []string{"set-runner-scope", "-workspace", "ws-unknown", "-scope", "project"}, io.Discard, io.Discard); err == nil {
		t.Error("unknown workspace accepted")
	}
}

// -organization lists the ServiceAccounts of every workspace; with -json,
// one entry per pair, for a Terraform for_each.
func TestRunnerServiceAccountsOfOrganization(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := id.New("ws"), id.New("ws"), id.New("ws")
	for _, w := range []struct{ id, name, scope string }{{a, "network", "project"}, {b, "app", "project"}, {c, "secret", "workspace"}} {
		if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version, runner_scope) VALUES ($1, $2, $3, $4, '1.17.1', $5)`,
			w.id, boot.OrganizationID, boot.ProjectID, w.name, w.scope); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if err := run(ctx, []string{"runner-service-accounts", "-organization", "example-org"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "\n"); n != 6 || !strings.HasPrefix(out.String(), b+" plan sc-p-") {
		t.Errorf("lines:\n%s", out.String())
	}

	out.Reset()
	if err := run(ctx, []string{"runner-service-accounts", "-organization", "example-org", "-json"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var got map[string]serviceAccountPair
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	var project string
	if err := admin.QueryRow(ctx, `SELECT name FROM projects WHERE id = $1`, boot.ProjectID).Scan(&project); err != nil {
		t.Fatal(err)
	}
	pp := kubeexec.ServiceAccount("project", boot.ProjectID, a, runs.PlanPhase)
	wp := kubeexec.ServiceAccount("workspace", boot.ProjectID, c, runs.PlanPhase)
	want := map[string]serviceAccountPair{
		strings.TrimSuffix(pp, "-plan"): {Project: project, Scope: "project", Plan: pp,
			Apply: kubeexec.ServiceAccount("project", boot.ProjectID, a, runs.ApplyPhase), Workspaces: []string{"app", "network"}},
		strings.TrimSuffix(wp, "-plan"): {Project: project, Scope: "workspace", Plan: wp,
			Apply: kubeexec.ServiceAccount("workspace", boot.ProjectID, c, runs.ApplyPhase), Workspaces: []string{"secret"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("json = %+v\nwant %+v", got, want)
	}

	for _, args := range [][]string{
		{"runner-service-accounts", "-workspace", a, "-organization", "example-org"},
		{"runner-service-accounts", "-workspace", a, "-json"},
		{"runner-service-accounts", "-organization", "missing-org"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
}
