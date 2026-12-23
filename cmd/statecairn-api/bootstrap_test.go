package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

func TestBootstrapTfrcArguments(t *testing.T) {
	t.Setenv(envDatabaseURL, "")
	dir := t.TempDir()
	for _, args := range [][]string{
		{"bootstrap", "-organization", "o", "-tfrc", filepath.Join(dir, "a")},
		{"bootstrap", "-organization", "o", "-hostname", "statecairn.example.com"},
	} {
		if err := run(context.Background(), args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%q: err = %v, want usage error", args, err)
		}
	}
	for _, h := range []string{"https://statecairn.example.com", "a b", "x\"y", "host:", "-x.example.com"} {
		err := run(context.Background(), []string{"bootstrap", "-organization", "o", "-tfrc", filepath.Join(dir, "b"), "-hostname", h}, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "-hostname") {
			t.Errorf("hostname %q: err = %v", h, err)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("files were created: %v", entries)
	}
}

func TestBootstrapTfrc(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	dir := t.TempDir()

	// An existing file is never overwritten, and nothing is created.
	existing := filepath.Join(dir, "existing.tfrc")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"bootstrap", "-organization", "example-org", "-tfrc", existing, "-hostname", "statecairn.example.com:30443"}, io.Discard, io.Discard); err == nil {
		t.Fatal("bootstrap overwrote an existing file")
	}
	if b, _ := os.ReadFile(existing); string(b) != "keep" {
		t.Errorf("existing file changed: %q", b)
	}
	var orgs int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM organizations").Scan(&orgs); err != nil || orgs != 0 {
		t.Fatalf("organizations = %d, %v", orgs, err)
	}

	// A failed bootstrap (the organization exists) leaves no file.
	if err := run(ctx, []string{"bootstrap", "-organization", "example-org"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	failed := filepath.Join(dir, "failed.tfrc")
	if err := run(ctx, []string{"bootstrap", "-organization", "example-org", "-tfrc", failed, "-hostname", "statecairn.example.com"}, io.Discard, io.Discard); err == nil {
		t.Fatal("bootstrap of an existing organization succeeded")
	}
	if _, err := os.Stat(failed); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file left after a failure: %v", err)
	}

	// Success: the token goes to the file only.
	path := filepath.Join(dir, "verify.tfrc")
	var out, errOut strings.Builder
	if err := run(ctx, []string{"bootstrap", "-organization", "other-org", "-tfrc", path, "-hostname", "statecairn.example.com:30443"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`^credentials "statecairn\.example\.com:30443" \{\n  token = "(sc1_[A-Za-z0-9_-]+)"\n\}\n$`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("file:\n%s", b)
	}
	tok := string(m[1])
	if out.Len() != 0 || strings.Contains(errOut.String(), tok) {
		t.Errorf("the token was printed: stdout %q, stderr %q", out.String(), errOut.String())
	}
	if _, err := auth.Authenticate(ctx, app, "Bearer "+tok); err != nil {
		t.Errorf("the written token does not work: %v", err)
	}
}
