//go:build compat

package compattest

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/api"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/configarchive"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
)

// remoteConfig is stateConfig for a workspace with remote execution.
var remoteConfig = strings.Replace(stateConfig, `name = "ws-local"`, `name = "ws-remote"`, 1)

type configVersionInfo struct {
	id, status               string
	speculative, provisional bool
	errorMessage             *string
}

func (e *env) configVersions(wsID string) []configVersionInfo {
	e.t.Helper()
	rows, err := e.admin.Query(context.Background(), `SELECT id, status, speculative, provisional, error_message FROM configuration_versions WHERE workspace_id = $1 ORDER BY created_at`, wsID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []configVersionInfo
	for rows.Next() {
		var v configVersionInfo
		if err := rows.Scan(&v.id, &v.status, &v.speculative, &v.provisional, &v.errorMessage); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

// fixTimes sets the modification time of everything in the working
// directory, so that the archive the CLI packs, and the recorded body
// size, are the same on every run.
func (e *env) fixTimes() {
	e.t.Helper()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	err := filepath.WalkDir(e.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		return os.Chtimes(p, at, at)
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// storedConfig extracts the stored archive of a configuration version into
// a new directory and returns it.
func (e *env) storedConfig(wsID, cvID string) string {
	e.t.Helper()
	body, err := e.opts.States.Get(context.Background(), statestore.Object{Org: e.boot.OrganizationID, Workspace: wsID, ID: cvID, Kind: statestore.Config})
	if err != nil {
		e.t.Fatal(err)
	}
	dir := e.t.TempDir()
	if err := configarchive.Extract(bytes.NewReader(body), dir, configarchive.DefaultLimits()); err != nil {
		e.t.Fatal(err)
	}
	return dir
}

// A remote plan creates a speculative configuration version (R-1),
// uploads the configuration without a Bearer token (R-2) and polls it
// (R-3), which is already uploaded: the archive is checked during the
// upload. The request sequence is checked by TestRemotePlanCreatesRun.
func TestRemotePlanUploadsConfig(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.fixTimes()

	res := e.terraform("plan", "-input=false", "-no-color")
	if res.exitCode != 0 || strings.Contains(res.stderr, "Failed to upload configuration files") {
		t.Fatalf("plan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}

	cvs := e.configVersions(wsID)
	if len(cvs) != 1 || cvs[0].status != "uploaded" || !cvs[0].speculative || cvs[0].provisional {
		t.Fatalf("configuration versions = %+v", cvs)
	}
	got, err := os.ReadFile(filepath.Join(e.storedConfig(wsID, cvs[0].id), "main.tf"))
	want, _ := os.ReadFile(filepath.Join(e.dir, "main.tf"))
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("stored main.tf differs: %v", err)
	}
	// .terraform is left out by the CLI's default ignore rules.
	if _, err := os.Stat(filepath.Join(e.storedConfig(wsID, cvs[0].id), ".terraform")); err == nil {
		t.Error(".terraform was uploaded")
	}
	for key, body := range e.s3.Objects() {
		if key != "config/"+e.boot.OrganizationID+"/"+wsID+"/"+cvs[0].id+".tar.gz" || bytes.Contains(body, []byte("terraform_data")) {
			t.Errorf("stored object %s", key)
		}
	}
	if gen, _ := e.kms.Calls(); gen != 1 {
		t.Errorf("KMS GenerateDataKey calls: %d, want 1", gen)
	}
	if e.auditCount("configuration_version.create") != 1 || e.auditCount("configuration_version.upload") != 1 {
		t.Errorf("audit: %d create, %d upload", e.auditCount("configuration_version.create"), e.auditCount("configuration_version.upload"))
	}
}

// plan -out creates a provisional version, which needs write: the plan
// role may only make speculative ones.
func TestRemotePlanOutIsProvisional(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	wsID := e.seedWorkspace("ws-remote", nil)
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraform("plan", "-input=false", "-no-color", "-out=tfplan")
	if res.exitCode != 0 {
		t.Fatalf("plan -out: exit %d\n%s%s", res.exitCode, res.stdout, res.stderr)
	}
	cvs := e.configVersions(wsID)
	if len(cvs) != 1 || cvs[0].status != "uploaded" || cvs[0].speculative || !cvs[0].provisional {
		t.Fatalf("configuration versions = %+v", cvs)
	}

	if _, err := e.admin.Exec(ctx, "INSERT INTO teams (id, organization_id, name) VALUES ('planners', $1, 'planners')", e.boot.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.Exec(ctx, "INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, 'planners', 'plan')", e.boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	planner, _, _, err := auth.IssueToken(ctx, e.app, auth.Team, "planners", "system", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e.useToken(planner)
	res = e.terraform("plan", "-input=false", "-no-color", "-out=tfplan")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "Failed to create configuration version") {
		t.Errorf("plan -out with the plan role: exit %d\n%s", res.exitCode, res.stderr)
	}
	if n := len(e.configVersions(wsID)); n != 1 {
		t.Errorf("configuration versions: %d", n)
	}
}

// The CLI's packer keeps links that stay inside the directory and puts
// the contents of links that point outside it; both are accepted.
func TestRemotePlanWithSymlinks(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.writeConfig(remoteConfig)
	outside := filepath.Join(filepath.Dir(e.dir), "shared.txt")
	writeFile(t, outside, []byte("shared\n"))
	writeFile(t, filepath.Join(e.dir, "README.md"), []byte("readme\n"))
	for link, target := range map[string]string{"notes.md": "README.md", "shared.txt": outside} {
		if err := os.Symlink(target, filepath.Join(e.dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	e.run("init", "-input=false")
	res := e.terraform("plan", "-input=false", "-no-color")
	if strings.Contains(res.stderr, "Failed to upload configuration files") {
		t.Fatalf("plan: %s", res.stderr)
	}
	cvs := e.configVersions(wsID)
	if len(cvs) != 1 || cvs[0].status != "uploaded" {
		t.Fatalf("configuration versions = %+v", cvs)
	}
	dir := e.storedConfig(wsID, cvs[0].id)
	if target, err := os.Readlink(filepath.Join(dir, "notes.md")); err != nil || target != "README.md" {
		t.Errorf("notes.md -> %q, %v", target, err)
	}
	fi, err := os.Lstat(filepath.Join(dir, "shared.txt"))
	if b, _ := os.ReadFile(filepath.Join(dir, "shared.txt")); err != nil || !fi.Mode().IsRegular() || string(b) != "shared\n" {
		t.Errorf("shared.txt: %v %v %q", fi, err, b)
	}
}

// A refused archive is answered with 422 during the upload, so the CLI
// stops at once instead of polling until it times out. The CLI shows only
// the status code: go-tfe's PUT to a foreign URL does not read the error
// document (tfe:request.go:86-125, DoJSON). The reason is the version's
// error-message.
func TestRemotePlanRejectedArchive(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.withOptions(func(o *api.Options) { o.ArchiveLimits = configarchive.Limits{MaxEntries: 1} })
	e.writeConfig(remoteConfig)
	writeFile(t, filepath.Join(e.dir, "extra.tf"), []byte("# a second entry\n"))
	e.run("init", "-input=false")
	e.fixTimes()

	start := time.Now()
	res := e.terraform("plan", "-input=false", "-no-color")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "Failed to upload configuration files: error HTTP response: 422") {
		t.Fatalf("plan: exit %d\nstderr:\n%s", res.exitCode, res.stderr)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("plan took %v; the CLI polls for 30 seconds when the refusal is not in the upload's answer", d)
	}
	e.checkGolden("remote_plan_rejected_archive")
	cvs := e.configVersions(wsID)
	if len(cvs) != 1 || cvs[0].status != "errored" || cvs[0].errorMessage == nil || !strings.Contains(*cvs[0].errorMessage, "more than 1 entries") {
		t.Fatalf("configuration versions = %+v", cvs)
	}
	if len(e.s3.Objects()) != 0 {
		t.Errorf("a refused archive was stored")
	}
}
