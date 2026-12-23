package githubapp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"sort"
)

// Project Apps are GitHub Apps that projects use to link their workspaces
// to repositories. They ask for
// repository permissions only, so that the administrators of a repository
// can install one on it. Their secrets come only from a file that
// the operator mounts from a Kubernetes Secret; the database
// knows a project App by its name. Nothing here puts a secret into an
// error, a log record or a string form of a value.

// Limits on the project Apps file. A private key is under 4 KiB, so they
// leave room for about 20 teams' Apps and keep a wrong file from being read
// in full.
const (
	maxProjectAppsBytes = 1 << 20
	maxProjectApps      = 200
	// MinWebhookSecret is the shortest webhook secret taken. GitHub sets
	// no length; a short secret would let a forged delivery be guessed.
	MinWebhookSecret = 16
)

// projectAppName is what a project App's name may be; the database
// checks the same pattern.
var projectAppName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// clientIDPattern is what a client ID may be: it goes into the JWT's iss
// claim and into logs.
var clientIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidProjectAppName reports whether name may name a project App.
func ValidProjectAppName(name string) bool { return projectAppName.MatchString(name) }

// ProjectApp is a project App from the file. Its string forms and its log
// value show only its name and client ID.
type ProjectApp struct {
	name, clientID string
	app            *App
	webhookSecret  []byte
}

// Name returns the App's name in the file.
func (p *ProjectApp) Name() string { return p.name }

// ClientID returns the App's client ID.
func (p *ProjectApp) ClientID() string { return p.clientID }

// App returns the App, to call GitHub with.
func (p *ProjectApp) App() *App { return p.app }

// WebhookSecret returns the secret that the App's webhook deliveries are
// signed with.
func (p *ProjectApp) WebhookSecret() []byte { return p.webhookSecret }

// String returns the name and the client ID.
func (p *ProjectApp) String() string { return p.name + " (" + p.clientID + ")" }

// GoString does the same for %#v.
func (p *ProjectApp) GoString() string { return "githubapp.ProjectApp(" + p.String() + ")" }

// LogValue does the same for log/slog.
func (p *ProjectApp) LogValue() slog.Value {
	return slog.GroupValue(slog.String("name", p.name), slog.String("client_id", p.clientID))
}

// ProjectApps are the project Apps from the file, by name.
type ProjectApps struct {
	byName map[string]*ProjectApp
}

// Lookup returns the project App with the name, if the file has one.
func (ps *ProjectApps) Lookup(name string) (*ProjectApp, bool) {
	if ps == nil {
		return nil, false
	}
	p, ok := ps.byName[name]
	return p, ok
}

// Names returns the names of the project Apps, sorted.
func (ps *ProjectApps) Names() []string {
	if ps == nil {
		return nil
	}
	names := make([]string, 0, len(ps.byName))
	for n := range ps.byName {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// HasClientID reports whether a project App has the client ID.
func (ps *ProjectApps) HasClientID(id string) bool {
	if ps == nil {
		return false
	}
	for _, p := range ps.byName {
		if p.clientID == id {
			return true
		}
	}
	return false
}

// LoadProjectApps reads the project Apps file (see ParseProjectApps). base
// gives the REST API's URL and the HTTP client of every App; its ClientID
// and PrivateKeyPEM are not used.
func LoadProjectApps(path string, base Config) (*ProjectApps, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("githubapp: open the project Apps file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxProjectAppsBytes+1))
	if err != nil {
		return nil, fmt.Errorf("githubapp: read the project Apps file: %w", err)
	}
	if len(data) > maxProjectAppsBytes {
		return nil, fmt.Errorf("githubapp: the project Apps file is larger than %d bytes", maxProjectAppsBytes)
	}
	return ParseProjectApps(data, base)
}

// ParseProjectApps checks and reads the contents of a project Apps file: a
// JSON object from an App's name to an object with exactly the strings
// client_id, private_key (PEM) and webhook_secret. Anything that
// does not pass the checks fails the whole file, so that a mistake is found
// at start-up; two Apps may not share a client ID. Errors name the App and
// the key but never show a value.
func ParseProjectApps(data []byte, base Config) (*ProjectApps, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	notJSON := errors.New("githubapp: the project Apps file is not valid JSON")
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("githubapp: the project Apps file is not a JSON object")
	}
	ps := &ProjectApps{byName: map[string]*ProjectApp{}}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, notJSON
		}
		name, _ := tok.(string)
		if !ValidProjectAppName(name) {
			// The name is shown only when it passes the pattern; a value
			// pasted in the place of a name could be a secret.
			return nil, errors.New("githubapp: a project App's name must match " + projectAppName.String())
		}
		if _, dup := ps.byName[name]; dup {
			return nil, fmt.Errorf("githubapp: project App %q appears more than once", name)
		}
		fields, err := readStrings(dec, name)
		if err != nil {
			return nil, err
		}
		p, err := newProjectApp(name, fields, base)
		if err != nil {
			return nil, err
		}
		if ps.HasClientID(p.clientID) {
			return nil, fmt.Errorf("githubapp: project App %q: another App has the same client_id", name)
		}
		if len(ps.byName) == maxProjectApps {
			return nil, fmt.Errorf("githubapp: the project Apps file has more than %d Apps", maxProjectApps)
		}
		ps.byName[name] = p
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, notJSON
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("githubapp: the project Apps file has more than one JSON value")
	}
	return ps, nil
}

// projectAppKeys are the keys of a project App's object.
var projectAppKeys = []string{"client_id", "private_key", "webhook_secret"}

// readStrings reads the object of App name: each of projectAppKeys once,
// as a string, and nothing else.
func readStrings(dec *json.Decoder, name string) (map[string]string, error) {
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("githubapp: project App %q must be a JSON object", name)
	}
	fields := map[string]string{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, errors.New("githubapp: the project Apps file is not valid JSON")
		}
		key, _ := tok.(string)
		known := false
		for _, k := range projectAppKeys {
			known = known || k == key
		}
		if !known {
			// Unknown keys are not shown: they could be a value.
			return nil, fmt.Errorf("githubapp: project App %q has a key other than client_id, private_key and webhook_secret", name)
		}
		if _, dup := fields[key]; dup {
			return nil, fmt.Errorf("githubapp: project App %q: %s appears more than once", name, key)
		}
		tok, err = dec.Token()
		if err != nil {
			return nil, errors.New("githubapp: the project Apps file is not valid JSON")
		}
		v, ok := tok.(string)
		if !ok {
			// A nested object or array would leave its tokens behind.
			return nil, fmt.Errorf("githubapp: project App %q: %s must be a string", name, key)
		}
		fields[key] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, errors.New("githubapp: the project Apps file is not valid JSON")
	}
	for _, k := range projectAppKeys {
		if fields[k] == "" {
			return nil, fmt.Errorf("githubapp: project App %q: %s is missing or empty", name, k)
		}
	}
	return fields, nil
}

func newProjectApp(name string, fields map[string]string, base Config) (*ProjectApp, error) {
	id := fields["client_id"]
	if !clientIDPattern.MatchString(id) {
		return nil, fmt.Errorf("githubapp: project App %q: client_id must match %s", name, clientIDPattern)
	}
	if len(fields["webhook_secret"]) < MinWebhookSecret {
		return nil, fmt.Errorf("githubapp: project App %q: webhook_secret must be at least %d bytes", name, MinWebhookSecret)
	}
	c := base
	c.ClientID, c.PrivateKeyPEM = id, []byte(fields["private_key"])
	app, err := New(c)
	if err != nil {
		// ParsePrivateKey's errors do not contain the key.
		return nil, fmt.Errorf("githubapp: project App %q: private_key: %w", name, err)
	}
	return &ProjectApp{name: name, clientID: id, app: app, webhookSecret: []byte(fields["webhook_secret"])}, nil
}
