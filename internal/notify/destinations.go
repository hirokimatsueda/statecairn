// Package notify sends notifications about runs to Slack incoming webhooks.
//
// A webhook URL contains a secret (Slack's "Sending messages using
// incoming webhooks"). The URLs come only from a file that the operator
// mounts from a Kubernetes Secret; the database keeps a
// destination's name, never its URL. Nothing in this package puts a URL
// into an error, a log record or a string form of a value.
package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"sort"
)

// SlackHost is the only host a webhook URL may name. The API's Pod
// may reach most of the internet, so a mistake in the file must not make it
// send elsewhere.
const SlackHost = "hooks.slack.com"

// Limits on the destinations file. They are generous for about 20 teams and
// keep a wrong file (a log, a binary) from being read in full.
const (
	maxFileBytes    = 64 << 10
	maxDestinations = 500
)

// namePattern is what a destination's name may be; the database
// checks the same pattern.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// webhookPath is what the path of a webhook URL may be: /services/
// followed by segments of letters, digits, "_" and "-". Slack's example is
// /services/T…/B…/…; no percent-encoding, dots or empty segments.
var webhookPath = regexp.MustCompile(`^/services/[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*$`)

// ValidName reports whether name may name a destination.
func ValidName(name string) bool { return namePattern.MatchString(name) }

// Destination is a named Slack incoming webhook. Its string forms and its
// log value show only the name.
type Destination struct {
	name string
	url  string
}

// Name returns the destination's name.
func (d *Destination) Name() string { return d.name }

// String returns the name, so that printing a Destination by mistake does
// not show its URL.
func (d *Destination) String() string { return d.name }

// GoString does the same for %#v.
func (d *Destination) GoString() string { return "notify.Destination(" + d.name + ")" }

// LogValue does the same for log/slog.
func (d *Destination) LogValue() slog.Value { return slog.StringValue(d.name) }

// Destinations are the destinations from the file, by name.
type Destinations struct {
	byName map[string]*Destination
}

// Lookup returns the destination with the name, if the file has one.
func (ds *Destinations) Lookup(name string) (*Destination, bool) {
	if ds == nil {
		return nil, false
	}
	d, ok := ds.byName[name]
	return d, ok
}

// Names returns the names of the destinations, sorted.
func (ds *Destinations) Names() []string {
	if ds == nil {
		return nil
	}
	names := make([]string, 0, len(ds.byName))
	for n := range ds.byName {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// LoadDestinations reads the destinations file: a JSON object from a
// destination's name to its webhook URL. Any name or URL that does not
// pass these checks fails the whole file, so that a mistake is found at
// start-up. Errors name the destination but never show its URL.
func LoadDestinations(path string) (*Destinations, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("notify: open the destinations file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("notify: read the destinations file: %w", err)
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("notify: the destinations file is larger than %d bytes", maxFileBytes)
	}
	return ParseDestinations(data)
}

// ParseDestinations checks and reads the contents of a destinations file
// (see LoadDestinations).
func ParseDestinations(data []byte) (*Destinations, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("notify: the destinations file is not a JSON object")
	}
	ds := &Destinations{byName: map[string]*Destination{}}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, errors.New("notify: the destinations file is not valid JSON")
		}
		name, _ := tok.(string)
		if !ValidName(name) {
			// The name is shown only when it passes the pattern; a
			// value pasted in the place of a name could be a URL.
			return nil, errors.New("notify: a destination's name must match " + namePattern.String())
		}
		if _, dup := ds.byName[name]; dup {
			return nil, fmt.Errorf("notify: destination %q appears more than once", name)
		}
		tok, err = dec.Token()
		if err != nil {
			return nil, errors.New("notify: the destinations file is not valid JSON")
		}
		raw, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("notify: destination %q: the URL must be a string", name)
		}
		if why := checkWebhookURL(raw); why != "" {
			return nil, fmt.Errorf("notify: destination %q: the URL %s", name, why)
		}
		if len(ds.byName) == maxDestinations {
			return nil, fmt.Errorf("notify: the destinations file has more than %d destinations", maxDestinations)
		}
		ds.byName[name] = &Destination{name: name, url: raw}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, errors.New("notify: the destinations file is not valid JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("notify: the destinations file has more than one JSON value")
	}
	return ds, nil
}

// checkWebhookURL says what is wrong with raw as a webhook URL, or "" if
// nothing is. The answer never contains raw.
func checkWebhookURL(raw string) string {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return "cannot be parsed"
	case u.Scheme != "https":
		return "must use https"
	case u.Opaque != "":
		return "must be a hierarchical URL"
	case u.User != nil:
		return "must not contain user information"
	case u.Host != SlackHost:
		// u.Host keeps a port, so this also refuses one.
		return "must name the host " + SlackHost + " without a port"
	case u.RawQuery != "" || u.ForceQuery:
		return "must not have a query"
	case u.Fragment != "" || u.RawFragment != "":
		return "must not have a fragment"
	case u.RawPath != "" || !webhookPath.MatchString(u.Path):
		return "must have a path /services/… of letters, digits, \"_\" and \"-\""
	case u.String() != raw:
		// For example an empty fragment ("…#"): what is sent must be
		// exactly what the checks saw.
		return "must be written in its plain form"
	}
	return ""
}
