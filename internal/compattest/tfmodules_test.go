//go:build compat && tfmodules

package compattest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The AWS Terraform modules (deploy/terraform)
// are formatted and valid, checked with the terraform the
// compatibility tests verify against its pinned SHA-256. No AWS
// credentials are used: init downloads the aws provider, checked against
// the example's lock file, and validate needs no account.
//
//	go test -tags compat,tfmodules -run TestTerraformModules ./internal/compattest/
//
// The EKS verification environment (deploy/verify/eks/infra and probes)
// calls the same modules and is checked the
// same way.
func TestTerraformModules(t *testing.T) {
	deploy, err := filepath.Abs(filepath.Join("..", "..", "deploy"))
	if err != nil {
		t.Fatal(err)
	}
	run := func(env []string, args ...string) {
		t.Helper()
		cmd := exec.Command(terraformBin, args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("terraform %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	base := append(os.Environ(), "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1")
	run(base, "fmt", "-check", "-recursive", filepath.Join(deploy, "terraform"))
	run(base, "fmt", "-check", "-recursive", filepath.Join(deploy, "verify", "eks"))
	eks := filepath.Join(deploy, "verify", "eks")
	for _, dir := range []string{
		filepath.Join(deploy, "terraform", "example"),
		filepath.Join(deploy, "terraform", "example-k3s"),
		filepath.Join(eks, "infra"),
		filepath.Join(eks, "probes", "network"),
		filepath.Join(eks, "probes", "aws"),
		filepath.Join(eks, "probes", "deny"),
	} {
		env := append(append([]string{}, base...), "TF_DATA_DIR="+t.TempDir())
		run(env, "-chdir="+dir, "init", "-backend=false", "-input=false", "-lockfile=readonly")
		run(env, "-chdir="+dir, "validate", "-no-color")
	}
	// The modules' own tests (tests/*.tftest.hcl) plan both ways of
	// getting AWS credentials with a mock provider.
	// The lock files there are the example's.
	for _, dir := range []string{
		filepath.Join(deploy, "terraform", "statecairn"),
		filepath.Join(deploy, "terraform", "runner-roles"),
	} {
		env := append(append([]string{}, base...), "TF_DATA_DIR="+t.TempDir())
		run(env, "-chdir="+dir, "init", "-backend=false", "-input=false", "-lockfile=readonly")
		run(env, "-chdir="+dir, "test", "-no-color")
	}
}
