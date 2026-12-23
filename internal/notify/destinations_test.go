package notify

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// secretPart is in every webhook URL of these tests, so that a test can
// check that no error or string form shows it.
const secretPart = "S3cr3tT0kenValue"

const goodURL = "https://hooks.slack.com/services/T0001/B0002/" + secretPart

func TestParseDestinations(t *testing.T) {
	ds, err := ParseDestinations([]byte(`{"team-a": "` + goodURL + `", "platform-alerts": "https://hooks.slack.com/services/T9/B8/x_y-z"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ds.Names(), ","); got != "platform-alerts,team-a" {
		t.Errorf("names: %s", got)
	}
	d, ok := ds.Lookup("team-a")
	if !ok || d.Name() != "team-a" || d.url != goodURL {
		t.Errorf("lookup: %v %v", d, ok)
	}
	if _, ok := ds.Lookup("team-b"); ok {
		t.Error("lookup of a missing name succeeded")
	}
	empty, err := ParseDestinations([]byte(` {} `))
	if err != nil || len(empty.Names()) != 0 {
		t.Errorf("empty object: %v %v", empty, err)
	}
	var none *Destinations
	if _, ok := none.Lookup("team-a"); ok || none.Names() != nil {
		t.Error("nil destinations")
	}
}

func TestParseDestinationsRefuses(t *testing.T) {
	cases := map[string]string{
		"not an object":    `["` + goodURL + `"]`,
		"not JSON":         `{"team-a": "` + goodURL + `"`,
		"two values":       `{"team-a": "` + goodURL + `"} {}`,
		"trailing garbage": `{"team-a": "` + goodURL + `"} x`,
		"number value":     `{"team-a": 1}`,
		"object value":     `{"team-a": {"url": "` + goodURL + `"}}`,
		"upper case name":  `{"Team-a": "` + goodURL + `"}`,
		"leading dash":     `{"-team": "` + goodURL + `"}`,
		"empty name":       `{"": "` + goodURL + `"}`,
		"long name":        `{"` + strings.Repeat("a", 64) + `": "` + goodURL + `"}`,
		"URL as name":      `{"` + goodURL + `": "` + goodURL + `"}`,
		"duplicate name":   `{"team-a": "` + goodURL + `", "team-a": "https://hooks.slack.com/services/T/B/` + secretPart + `2"}`,
		"http":             `{"team-a": "http://hooks.slack.com/services/T/B/` + secretPart + `"}`,
		"other host":       `{"team-a": "https://hooks.example.com/services/T/B/` + secretPart + `"}`,
		"suffix host":      `{"team-a": "https://hooks.slack.com.example.com/services/T/B/` + secretPart + `"}`,
		"upper case host":  `{"team-a": "https://HOOKS.slack.com/services/T/B/` + secretPart + `"}`,
		"port":             `{"team-a": "https://hooks.slack.com:443/services/T/B/` + secretPart + `"}`,
		"user info":        `{"team-a": "https://u:p@hooks.slack.com/services/T/B/` + secretPart + `"}`,
		"query":            `{"team-a": "` + goodURL + `?a=b"}`,
		"empty query":      `{"team-a": "` + goodURL + `?"}`,
		"fragment":         `{"team-a": "` + goodURL + `#x"}`,
		"empty fragment":   `{"team-a": "` + goodURL + `#"}`,
		"other path":       `{"team-a": "https://hooks.slack.com/workflows/T/B/` + secretPart + `"}`,
		"bare services":    `{"team-a": "https://hooks.slack.com/services/"}`,
		"dot segment":      `{"team-a": "https://hooks.slack.com/services/../T/` + secretPart + `"}`,
		"empty segment":    `{"team-a": "https://hooks.slack.com/services/T//` + secretPart + `"}`,
		"trailing slash":   `{"team-a": "` + goodURL + `/"}`,
		"percent encoding": `{"team-a": "https://hooks.slack.com/services/T/%42/` + secretPart + `"}`,
		"opaque":           `{"team-a": "https:hooks.slack.com/services/T/B/` + secretPart + `"}`,
		"not a URL":        `{"team-a": "%zz` + secretPart + `"}`,
		"relative":         `{"team-a": "/services/T/B/` + secretPart + `"}`,
		"space":            `{"team-a": " ` + goodURL + `"}`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			ds, err := ParseDestinations([]byte(in))
			if err == nil {
				t.Fatalf("accepted: %v", ds.Names())
			}
			if strings.Contains(err.Error(), secretPart) || strings.Contains(err.Error(), "hooks.slack.com/services") {
				t.Errorf("the error shows the URL: %v", err)
			}
		})
	}
}

func TestParseDestinationsLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString("{")
	for i := range maxDestinations + 1 {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"d%d": "%s"`, i, goodURL)
	}
	b.WriteString("}")
	if _, err := ParseDestinations([]byte(b.String())); err == nil {
		t.Error("more than the limit was accepted")
	}
}

func TestLoadDestinations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "webhooks.json")
	if err := os.WriteFile(path, []byte(`{"team-a": "`+goodURL+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ds, err := LoadDestinations(path)
	if err != nil || strings.Join(ds.Names(), ",") != "team-a" {
		t.Fatalf("%v %v", ds, err)
	}
	if _, err := LoadDestinations(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("a missing file was accepted")
	}
	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, bytes.Repeat([]byte(" "), maxFileBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDestinations(big); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("a large file: %v", err)
	}
}

// TestDestinationHidesURL: the forms a Destination is printed or logged in
// show the name only.
func TestDestinationHidesURL(t *testing.T) {
	d := &Destination{name: "team-a", url: goodURL}
	var logged bytes.Buffer
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "destination", d)
	for _, s := range []string{fmt.Sprint(d), fmt.Sprintf("%v %+v %s %#v", d, d, d, d), logged.String()} {
		if strings.Contains(s, secretPart) || !strings.Contains(s, "team-a") {
			t.Errorf("%q", s)
		}
	}
}
