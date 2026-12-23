package githubapp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	secretA = "webhook-secret-of-team-a"
	secretB = "webhook-secret-of-team-b"
)

// appsFile writes a project Apps file the way docs/operations/github-app.md §7.2 shows it.
func appsFile(t *testing.T, apps map[string]map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(apps)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func twoApps(t *testing.T) []byte {
	return appsFile(t, map[string]map[string]any{
		"team-a": {"client_id": "Iv23.team-a", "private_key": string(pkcs1PEM(testKey)), "webhook_secret": secretA},
		"team-b": {"client_id": "Iv23.team-b", "private_key": string(pkcs1PEM(testKey)), "webhook_secret": secretB},
	})
}

func TestParseProjectApps(t *testing.T) {
	ps, err := ParseProjectApps(twoApps(t), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ps.Names(), ","); got != "team-a,team-b" {
		t.Errorf("names %s", got)
	}
	a, ok := ps.Lookup("team-a")
	if !ok || a.Name() != "team-a" || a.ClientID() != "Iv23.team-a" || string(a.WebhookSecret()) != secretA || a.App() == nil || a.App().clientID != "Iv23.team-a" {
		t.Errorf("team-a: %v %v", a, ok)
	}
	if _, ok := ps.Lookup("team-c"); ok {
		t.Error("team-c found")
	}
	if !ps.HasClientID("Iv23.team-b") || ps.HasClientID("Iv23.main") {
		t.Error("HasClientID")
	}
	var none *ProjectApps
	if _, ok := none.Lookup("team-a"); ok || none.Names() != nil || none.HasClientID("x") {
		t.Error("a nil ProjectApps has Apps")
	}

	// The string forms and the log value show the name and client ID only.
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("app", "app", a)
	for _, s := range []string{a.String(), fmt.Sprintf("%v %+v %#v %s", a, a, a, a), logged.String()} {
		if !strings.Contains(s, "team-a") || strings.Contains(s, secretA) || strings.Contains(s, "PRIVATE KEY") {
			t.Errorf("shown: %s", s)
		}
	}

	path := filepath.Join(t.TempDir(), "apps.json")
	if err := os.WriteFile(path, twoApps(t), 0o600); err != nil {
		t.Fatal(err)
	}
	if ps, err := LoadProjectApps(path, Config{}); err != nil || len(ps.Names()) != 2 {
		t.Errorf("load: %v", err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte(" "), maxProjectAppsBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProjectApps(path, Config{}); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("large file: %v", err)
	}
}

// A mistake fails the whole file, and no error shows a secret.
func TestParseProjectAppsRefuses(t *testing.T) {
	key := string(pkcs1PEM(testKey))
	good := func() map[string]any {
		return map[string]any{"client_id": "Iv23.team-a", "private_key": key, "webhook_secret": secretA}
	}
	with := func(k string, v any) []byte {
		m := good()
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		return appsFile(t, map[string]map[string]any{"team-a": m})
	}
	cases := map[string]struct {
		data []byte
		want string
	}{
		"array":            {[]byte(`[]`), "not a JSON object"},
		"two values":       {[]byte(`{} {}`), "more than one"},
		"broken":           {[]byte(`{"team-a": {"client_id": "x"`), "not valid JSON"},
		"name":             {appsFile(t, map[string]map[string]any{"Team_A": good()}), "must match"},
		"secret as a name": {[]byte(`{"Pasted/Secret+Value==": {}}`), "must match"},
		"not an object":    {[]byte(`{"team-a": "` + secretA + `"}`), "must be a JSON object"},
		"unknown key":      {with("installation_id", "1"), "a key other than"},
		"missing key":      {with("webhook_secret", nil), "webhook_secret is missing"},
		"empty value":      {with("client_id", ""), "client_id is missing"},
		"not a string":     {with("webhook_secret", map[string]any{"v": secretA}), "webhook_secret must be a string"},
		"number":           {with("client_id", 12), "client_id must be a string"},
		"client ID":        {with("client_id", "Iv23 team"), "client_id must match"},
		"short secret":     {with("webhook_secret", "short"), "at least 16"},
		"private key":      {with("private_key", "not a key "+secretA), "private_key"},
		"same client IDs":  {[]byte(strings.Replace(string(twoApps(t)), "Iv23.team-b", "Iv23.team-a", 1)), "same client_id"},
	}
	// Duplicate names and keys, written by hand since a map cannot hold
	// them.
	obj, _ := json.Marshal(good())
	cases["duplicate name"] = struct {
		data []byte
		want string
	}{[]byte(`{"team-a": ` + string(obj) + `, "team-a": ` + string(obj) + `}`), "more than once"}
	cases["duplicate key"] = struct {
		data []byte
		want string
	}{[]byte(`{"team-a": {"client_id": "Iv23.a", "client_id": "Iv23.b", "private_key": "k", "webhook_secret": "` + secretA + `"}}`), "client_id appears more than once"}
	for name, c := range cases {
		_, err := ParseProjectApps(c.data, Config{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error with %q", name, err, c.want)
			continue
		}
		if strings.Contains(err.Error(), secretA) || strings.Contains(err.Error(), "PRIVATE KEY") || strings.Contains(err.Error(), "Pasted") {
			t.Errorf("%s: the error shows a secret: %v", name, err)
		}
	}
}
