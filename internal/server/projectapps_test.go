package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
)

// The project Apps file is read at start-up; an App with the main App's
// client ID is refused, and Apps the database names but the file lacks are
// logged.
func TestProjectApps(t *testing.T) {
	ctx := context.Background()
	admin, pool := dbtest.Migrated(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	file := func(clientID string) string {
		b, err := json.Marshal(map[string]any{"team-a": map[string]string{"client_id": clientID, "private_key": keyPEM, "webhook_secret": "a-webhook-secret-of-team-a"}})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "apps.json")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if _, err := admin.Exec(ctx, `INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'platform')`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO project_github_apps (project_id, app) VALUES ('prj-1', 'team-b')`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO github_installations (installation_id, account_login, account_id, app) VALUES (9, 'example-org', 1001, 'team-a'), (10, 'example-org', 1001, 'team-c')`); err != nil {
		t.Fatal(err)
	}

	var logged bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logged, nil))
	c := Config{GitHubClientID: "Iv23.main", GitHubProjectAppsFile: file("Iv23.team-a")}
	apps, err := projectApps(ctx, c, pool, logger)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(apps.Names(), ",") != "team-a" {
		t.Errorf("apps %v", apps.Names())
	}
	if !strings.Contains(logged.String(), `"apps":["team-b","team-c"]`) || strings.Contains(logged.String(), "a-webhook-secret") {
		t.Errorf("log:\n%s", logged.String())
	}

	// Without the file, every App the database names is missing.
	logged.Reset()
	if apps, err := projectApps(ctx, Config{GitHubClientID: "Iv23.main"}, pool, logger); err != nil || apps != nil {
		t.Errorf("without the file: %v %v", apps, err)
	}
	if !strings.Contains(logged.String(), `"apps":["team-a","team-b","team-c"]`) {
		t.Errorf("log:\n%s", logged.String())
	}

	if _, err := projectApps(ctx, Config{GitHubClientID: "Iv23.team-a", GitHubProjectAppsFile: file("Iv23.team-a")}, pool, logger); err == nil {
		t.Error("a project App with the main App's client ID: accepted")
	}
	if _, err := projectApps(ctx, Config{GitHubClientID: "Iv23.main", GitHubProjectAppsFile: filepath.Join(t.TempDir(), "missing.json")}, pool, logger); err == nil {
		t.Error("a missing file: accepted")
	}
}

// The receiver gets each project App's webhook secret by name.
func TestWebhookSecrets(t *testing.T) {
	if webhookSecrets(nil) != nil {
		t.Error("secrets without project Apps")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"team-a": map[string]string{"client_id": "Iv23.team-a",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		"webhook_secret": "a-webhook-secret-of-team-a"}})
	apps, err := githubapp.ParseProjectApps(b, githubapp.Config{})
	if err != nil {
		t.Fatal(err)
	}
	secrets := webhookSecrets(apps)
	if s, ok := secrets("team-a"); !ok || string(s) != "a-webhook-secret-of-team-a" {
		t.Errorf("team-a: %q %v", s, ok)
	}
	if _, ok := secrets("team-b"); ok {
		t.Error("team-b has a secret")
	}

	// The UI looks repositories up with the same Apps.
	if repoFinders(nil) != nil {
		t.Error("finders without project Apps")
	}
	finders := repoFinders(apps)
	if f, ok := finders("team-a"); !ok || f == nil {
		t.Errorf("team-a: %v %v", f, ok)
	}
	if _, ok := finders("team-b"); ok {
		t.Error("team-b has a finder")
	}
}
