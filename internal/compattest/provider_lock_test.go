//go:build compat

package compattest

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/runner"
)

// providerLockConfig requires a provider that a dummy package in the
// configuration's own implied mirror (terraform.d/plugins) provides, so
// that terraform installs it without the network. The package is not a
// plugin: it exits when run, so a plan that gets past init fails when
// terraform loads the provider. These tests are about init.
const providerLockConfig = `
terraform {
  required_providers {
    alpha = {
      source  = "example.com/test/alpha"
      version = "1.0.0"
    }
  }
}
`

const (
	lockReused        = "Reusing version 1.0.0 of example.com/test/alpha from the dependency lock file"
	lockChangeRefused = "Provider dependency changes detected"
)

// writeProviderLockConfig writes the remote configuration with the dummy
// provider and runs terraform init, which writes the lock file.
func (e *env) writeProviderLockConfig() {
	e.t.Helper()
	e.writeConfig(remoteConfig)
	writeFile(e.t, filepath.Join(e.dir, "providers.tf"), []byte(providerLockConfig))
	dir := filepath.Join(e.dir, "terraform.d", "plugins", "example.com", "test", "alpha", "1.0.0", runtime.GOOS+"_"+runtime.GOARCH)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "terraform-provider-alpha_v1.0.0"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if res := e.run("init", "-input=false"); !strings.Contains(res.stdout, "Installed example.com/test/alpha v1.0.0") {
		e.t.Fatalf("init:\n%s", res.stdout)
	}
	if _, err := os.Stat(filepath.Join(e.dir, ".terraform.lock.hcl")); err != nil {
		e.t.Fatal(err)
	}
}

// remotePlanFails runs a remote plan that must fail, and returns its
// output.
func (e *env) remotePlanFails(wsID string, n int) string {
	e.t.Helper()
	res := e.terraform("plan", "-input=false", "-no-color")
	if res.exitCode == 0 {
		e.t.Fatalf("plan succeeded:\n%s", res.stdout)
	}
	if runs := e.runs(wsID); len(runs) != n || runs[n-1].status != "errored" {
		e.t.Errorf("runs = %+v", runs)
	}
	return res.stdout
}

// By default the runner keeps the lock file the CLI uploaded: init uses
// the locked version, and fails when the lock file is missing.
func TestRemotePlanProviderLockRequired(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeProviderLockConfig()

	out := e.remotePlanFails(wsID, 1)
	if !strings.Contains(out, "statecairn: "+runner.LockRequiredNotice) || !strings.Contains(out, lockReused) || strings.Contains(out, lockChangeRefused) {
		t.Errorf("plan with the lock file:\n%s", out)
	}
	// The CLI uploads the lock file.
	runs := e.runs(wsID)
	var cvID string
	if err := e.admin.QueryRow(context.Background(), `SELECT configuration_version_id FROM runs WHERE id = $1`, runs[0].id).Scan(&cvID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.storedConfig(wsID, cvID), ".terraform.lock.hcl")); err != nil {
		t.Errorf("the uploaded configuration has no lock file: %v", err)
	}

	if err := os.Remove(filepath.Join(e.dir, ".terraform.lock.hcl")); err != nil {
		t.Fatal(err)
	}
	out = e.remotePlanFails(wsID, 2)
	if !strings.Contains(out, "statecairn: "+runner.LockRequiredNotice) || !strings.Contains(out, lockChangeRefused) {
		t.Errorf("plan without the lock file:\n%s", out)
	}
}

// A workspace that the owners let go without the lock file installs the
// providers its constraints allow.
func TestRemotePlanProviderLockNotRequired(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	if _, err := e.admin.Exec(context.Background(), `UPDATE workspaces SET provider_lock_required = false WHERE id = $1`, wsID); err != nil {
		t.Fatal(err)
	}
	e.useTerraformExecutor()
	e.writeProviderLockConfig()
	if err := os.Remove(filepath.Join(e.dir, ".terraform.lock.hcl")); err != nil {
		t.Fatal(err)
	}

	out := e.remotePlanFails(wsID, 1)
	if strings.Contains(out, runner.LockRequiredNotice) || strings.Contains(out, lockChangeRefused) || !strings.Contains(out, "Installed example.com/test/alpha v1.0.0") {
		t.Errorf("plan:\n%s", out)
	}
}
