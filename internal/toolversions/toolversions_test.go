package toolversions

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/jackc/pgx/v5/pgconn"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfigFromEnv(t *testing.T) {
	c, err := ConfigFromEnv(env(map[string]string{EnvVersions: " 1.17.1, 1.16.4 ,"}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Versions, []string{"1.17.1", "1.16.4"}) || !slices.Equal(c.OSArch, OSArchs) ||
		c.BaseURL != DefaultBaseURL || c.DownloadBaseURL != DefaultBaseURL {
		t.Errorf("config = %+v", c)
	}
	c, err = ConfigFromEnv(env(map[string]string{EnvVersions: "1.17.1", EnvOSArch: "linux_arm64",
		EnvBaseURL: "https://mirror.example.com/hashicorp/", EnvDownloadBaseURL: "https://dl.example.com"}))
	if err != nil || !slices.Equal(c.OSArch, []string{"linux_arm64"}) || c.BaseURL != "https://mirror.example.com/hashicorp" || c.DownloadBaseURL != "https://dl.example.com" {
		t.Errorf("config = %+v, %v", c, err)
	}
	for name, m := range map[string]map[string]string{
		"none":          {},
		"latest":        {EnvVersions: "latest"},
		"prerelease":    {EnvVersions: "1.18.0-beta1"},
		"twice":         {EnvVersions: "1.17.1,1.17.1"},
		"windows":       {EnvVersions: "1.17.1", EnvOSArch: "windows_amd64"},
		"http":          {EnvVersions: "1.17.1", EnvBaseURL: "http://releases.example.com"},
		"credentials":   {EnvVersions: "1.17.1", EnvBaseURL: "https://u:p@releases.example.com"},
		"query":         {EnvVersions: "1.17.1", EnvDownloadBaseURL: "https://dl.example.com/?x=1"},
		"empty os arch": {EnvVersions: "1.17.1", EnvOSArch: " , "},
	} {
		if _, err := ConfigFromEnv(env(m)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// sum is a recognizable SHA-256 in hex.
func sum(b byte) string { return strings.Repeat(fmt.Sprintf("%02x", b), 32) }

func sumsFor(version string, amd, arm byte) string {
	return sum(1) + "  terraform_" + version + "_darwin_arm64.zip\n" +
		sum(amd) + "  terraform_" + version + "_linux_amd64.zip\n" +
		sum(arm) + "  terraform_" + version + "_linux_arm64.zip\n"
}

func TestParseSums(t *testing.T) {
	got, err := ParseSums([]byte(sumsFor("1.17.1", 2, 3)), "1.17.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || hex.EncodeToString(got["linux_amd64"]) != sum(2) || hex.EncodeToString(got["linux_arm64"]) != sum(3) {
		t.Errorf("ParseSums = %v", got)
	}
	// Another version's files are not taken.
	if got, err := ParseSums([]byte(sumsFor("1.17.0", 2, 3)), "1.17.1"); err != nil || len(got) != 0 {
		t.Errorf("other version: %v, %v", got, err)
	}
	for name, s := range map[string]string{
		"one space":    sum(2) + " terraform_1.17.1_linux_amd64.zip\n",
		"short sum":    sum(2)[2:] + "  terraform_1.17.1_linux_amd64.zip\n",
		"upper hex":    strings.ToUpper(sum(10)) + "  terraform_1.17.1_linux_amd64.zip\n",
		"not hex":      strings.Repeat("zz", 32) + "  terraform_1.17.1_linux_amd64.zip\n",
		"path":         sum(2) + "  ../terraform_1.17.1_linux_amd64.zip\n",
		"listed twice": sum(2) + "  terraform_1.17.1_linux_amd64.zip\n" + sum(3) + "  terraform_1.17.1_linux_amd64.zip\n",
	} {
		if _, err := ParseSums([]byte(s), "1.17.1"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// fakeRelease serves SHA256SUMS and signatures by URL and counts fetches.
type fakeRelease struct {
	files   map[string]string
	fetches []string
}

func (f *fakeRelease) Fetch(_ context.Context, url string, max int64) ([]byte, error) {
	f.fetches = append(f.fetches, url)
	b, ok := f.files[url]
	if !ok {
		return nil, fmt.Errorf("fetching %s: status 404", url)
	}
	if int64(len(b)) > max {
		return nil, errors.New("too large")
	}
	return []byte(b), nil
}

func (f *fakeRelease) publish(version, sums string) {
	base := DefaultBaseURL + "/terraform/" + version + "/terraform_" + version + "_SHA256SUMS"
	f.files[base] = sums
	f.files[base+".sig"] = "signed:" + sums
}

// verifyFake accepts a signature "signed:" + sums.
func verifyFake(sums, sig []byte) (string, error) {
	if string(sig) != "signed:"+string(sums) {
		return "", errors.New("bad signature")
	}
	return "C820C6D5CD27AB87", nil
}

func TestSync(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	sync := dbtest.ConnectAs(t, admin, dbtest.ToolSyncRole)
	ctx := context.Background()
	rel := &fakeRelease{files: map[string]string{}}
	rel.publish("1.17.1", sumsFor("1.17.1", 2, 3))
	rel.publish("1.16.4", sumsFor("1.16.4", 4, 5))
	cfg := Config{Versions: []string{"1.17.1", "1.16.4"}, OSArch: OSArchs, BaseURL: DefaultBaseURL, DownloadBaseURL: "https://dl.example.com"}

	if _, err := Default(ctx, app); !errors.Is(err, ErrNoDefault) {
		t.Errorf("default before sync: %v", err)
	}
	changes, err := Sync(ctx, sync, cfg, rel, verifyFake)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 5 {
		t.Errorf("changes = %v", changes)
	}
	regs, def, err := List(ctx, app)
	if err != nil || len(regs) != 4 || def != "1.17.1" {
		t.Fatalf("List = %+v, %q, %v", regs, def, err)
	}
	for _, r := range regs {
		if r.Version == "1.17.1" && r.OSArch == "linux_amd64" &&
			(r.SHA256 != sum(2) || r.DownloadURL != "https://dl.example.com/terraform/1.17.1/terraform_1.17.1_linux_amd64.zip" || !r.Enabled) {
			t.Errorf("registration %+v", r)
		}
	}
	if v, err := Default(ctx, app); err != nil || v != "1.17.1" {
		t.Errorf("Default = %q, %v", v, err)
	}
	for v, want := range map[string]bool{"1.17.1": true, "1.16.4": true, "1.15.0": false} {
		if ok, err := Available(ctx, app, v); err != nil || ok != want {
			t.Errorf("Available(%s) = %v, %v", v, ok, err)
		}
	}
	var n int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'tool_version.register' AND principal_id = 'system' AND details->>'signing_key' = 'C820C6D5CD27AB87'`).Scan(&n); err != nil || n != 4 {
		t.Errorf("register audited %d times, %v", n, err)
	}

	// Again: nothing to fetch, nothing changes.
	rel.fetches = nil
	if changes, err := Sync(ctx, sync, cfg, rel, verifyFake); err != nil || len(changes) != 0 || len(rel.fetches) != 0 {
		t.Errorf("second sync: %v, %v, fetched %v", changes, err, rel.fetches)
	}

	// Dropping 1.17.1 disables it; the default moves to 1.16.4.
	cfg.Versions = []string{"1.16.4"}
	if changes, err := Sync(ctx, sync, cfg, rel, verifyFake); err != nil || len(changes) != 3 {
		t.Errorf("drop: %v, %v", changes, err)
	}
	if ok, _ := Available(ctx, app, "1.17.1"); ok {
		t.Error("1.17.1 still available")
	}
	if v, _ := Default(ctx, app); v != "1.16.4" {
		t.Errorf("default %q", v)
	}
	// Listing it again enables it without fetching.
	rel.fetches = nil
	cfg.Versions = []string{"1.17.1", "1.16.4"}
	if changes, err := Sync(ctx, sync, cfg, rel, verifyFake); err != nil || len(changes) != 3 || len(rel.fetches) != 0 {
		t.Errorf("re-add: %v, %v, fetched %v", changes, err, rel.fetches)
	}
}

func TestSyncRefuses(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	sync := dbtest.ConnectAs(t, admin, dbtest.ToolSyncRole)
	ctx := context.Background()
	cfg := Config{Versions: []string{"1.17.1"}, OSArch: OSArchs, BaseURL: DefaultBaseURL, DownloadBaseURL: DefaultBaseURL}
	nothing := func() {
		t.Helper()
		if regs, def, err := List(ctx, app); err != nil || len(regs) != 0 || def != "" {
			t.Errorf("registered: %+v, %q, %v", regs, def, err)
		}
	}

	rel := &fakeRelease{files: map[string]string{}}
	if _, err := Sync(ctx, sync, cfg, rel, verifyFake); err == nil {
		t.Error("synced an unpublished version")
	}
	rel.publish("1.17.1", sumsFor("1.17.1", 2, 3))
	sumsURL := DefaultBaseURL + "/terraform/1.17.1/terraform_1.17.1_SHA256SUMS"
	rel.files[sumsURL+".sig"] = "forged"
	if _, err := Sync(ctx, sync, cfg, rel, verifyFake); err == nil {
		t.Error("synced with a bad signature")
	}
	// A release without one of the platforms registers nothing at all,
	// not even the other version.
	rel.publish("1.17.1", sum(2)+"  terraform_1.17.1_linux_amd64.zip\n")
	rel.publish("1.16.4", sumsFor("1.16.4", 4, 5))
	cfg.Versions = []string{"1.16.4", "1.17.1"}
	if _, err := Sync(ctx, sync, cfg, rel, verifyFake); err == nil {
		t.Error("synced without linux_arm64")
	}
	nothing()

	// A registered sum that differs from the published one fails.
	cfg = Config{Versions: []string{"1.17.1"}, OSArch: []string{"linux_amd64"}, BaseURL: DefaultBaseURL, DownloadBaseURL: DefaultBaseURL}
	if _, err := Sync(ctx, sync, cfg, rel, verifyFake); err != nil {
		t.Fatal(err)
	}
	rel.publish("1.17.1", sumsFor("1.17.1", 9, 3))
	cfg.OSArch = OSArchs
	if _, err := Sync(ctx, sync, cfg, rel, verifyFake); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Errorf("replaced release: %v", err)
	}
	if regs, _, _ := List(ctx, app); len(regs) != 1 {
		t.Errorf("registrations after the refused sync: %+v", regs)
	}
}

// The application role only reads registrations, so a compromised API
// server cannot point runners at another binary (threat model RR-3).
func TestApplicationCannotRegister(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	sync := dbtest.ConnectAs(t, admin, dbtest.ToolSyncRole)
	ctx := context.Background()
	rel := &fakeRelease{files: map[string]string{}}
	rel.publish("1.17.1", sumsFor("1.17.1", 2, 3))
	rel.publish("1.16.4", sumsFor("1.16.4", 4, 5))
	cfg := Config{Versions: []string{"1.17.1"}, OSArch: OSArchs, BaseURL: DefaultBaseURL, DownloadBaseURL: DefaultBaseURL}
	if _, err := Sync(ctx, sync, cfg, rel, verifyFake); err != nil {
		t.Fatal(err)
	}

	cfg.Versions = []string{"1.16.4"}
	var pgErr *pgconn.PgError
	if _, err := Sync(ctx, app, cfg, rel, verifyFake); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("sync as the application: err = %v, want insufficient privilege", err)
	}
	for _, sql := range []string{
		`UPDATE tool_versions SET sha256 = '\x00'::bytea`,
		`UPDATE tool_default_versions SET version = '1.16.4'`,
		`INSERT INTO tool_versions (tool, version, os_arch, download_url, sha256, created_by)
VALUES ('terraform', '9.9.9', 'linux_amd64', 'https://example.com/t.zip', '\x00'::bytea, 'system')`,
	} {
		if _, err := app.Exec(ctx, sql); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("%s as the application: err = %v, want insufficient privilege", sql, err)
		}
	}
	if regs, def, err := List(ctx, app); err != nil || len(regs) != 2 || def != "1.17.1" {
		t.Errorf("List = %+v, %q, %v", regs, def, err)
	}
	// Nor can the registering role do anything else.
	if _, err := sync.Exec(ctx, `DELETE FROM tool_versions`); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("DELETE as %s: err = %v, want insufficient privilege", dbtest.ToolSyncRole, err)
	}
	if _, err := sync.Exec(ctx, `SELECT count(*) FROM audit_log`); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("reading audit_log as %s: err = %v, want insufficient privilege", dbtest.ToolSyncRole, err)
	}
}
