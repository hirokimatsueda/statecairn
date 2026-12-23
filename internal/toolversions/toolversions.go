// Package toolversions keeps the terraform releases runners may use:
// the configured list, the parsing of a
// release's SHA256SUMS, the sync that registers the list in the database,
// and the reads the API uses for workspaces' terraform-version.
//
// It does not check signatures itself: Sync takes a Verifier, which the
// sync-tool-versions command builds from internal/toolversions/pgpverify.
// Keeping OpenPGP out of this package keeps it out of the API server.
package toolversions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// Terraform is the only tool registered for now (the table leaves room
// for tofu).
const Terraform = "terraform"

// Environment variables read by ConfigFromEnv.
const (
	EnvVersions        = "STATECAIRN_TERRAFORM_VERSIONS"
	EnvOSArch          = "STATECAIRN_TOOL_OS_ARCH"
	EnvBaseURL         = "STATECAIRN_TOOL_BASE_URL"
	EnvDownloadBaseURL = "STATECAIRN_TOOL_DOWNLOAD_BASE_URL"
)

// DefaultBaseURL is where releases are fetched from unless configured.
const DefaultBaseURL = "https://releases.hashicorp.com"

// Bounds of what is fetched.
const (
	MaxSums      = 64 << 10
	MaxSignature = 16 << 10
	fetchTimeout = 30 * time.Second
)

// syncLockKey keeps two syncs from running at once. Like the queue's, it
// must not be reused for another purpose.
const syncLockKey int64 = 0x5c_0004

var (
	// VersionPattern accepts release versions such as 1.17.1.
	VersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	// OSArchs are the platforms that can be registered.
	OSArchs = []string{"linux_amd64", "linux_arm64"}
)

// Config is what the sync registers.
type Config struct {
	Versions        []string // the first is the default
	OSArch          []string
	BaseURL         string // SHA256SUMS and signatures come from here
	DownloadBaseURL string // runners download the zips from here
}

// ConfigFromEnv reads the configuration with getenv. Errors name the
// variable and the value, which are not secrets.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	var c Config
	for _, v := range strings.Split(getenv(EnvVersions), ",") {
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		if !VersionPattern.MatchString(v) {
			return c, fmt.Errorf("%s: %q is not a version such as 1.17.1", EnvVersions, v)
		}
		if slices.Contains(c.Versions, v) {
			return c, fmt.Errorf("%s: %s is listed twice", EnvVersions, v)
		}
		c.Versions = append(c.Versions, v)
	}
	if len(c.Versions) == 0 {
		return c, fmt.Errorf("%s is not set; list the terraform versions, the default first", EnvVersions)
	}
	osArch := getenv(EnvOSArch)
	if strings.TrimSpace(osArch) == "" {
		osArch = strings.Join(OSArchs, ",")
	}
	for _, p := range strings.Split(osArch, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if !slices.Contains(OSArchs, p) {
			return c, fmt.Errorf("%s: %q is not one of %s", EnvOSArch, p, strings.Join(OSArchs, ", "))
		}
		if !slices.Contains(c.OSArch, p) {
			c.OSArch = append(c.OSArch, p)
		}
	}
	if len(c.OSArch) == 0 {
		return c, fmt.Errorf("%s lists no platform", EnvOSArch)
	}
	var err error
	if c.BaseURL, err = baseURL(getenv(EnvBaseURL), DefaultBaseURL); err != nil {
		return c, fmt.Errorf("%s: %w", EnvBaseURL, err)
	}
	if c.DownloadBaseURL, err = baseURL(getenv(EnvDownloadBaseURL), c.BaseURL); err != nil {
		return c, fmt.Errorf("%s: %w", EnvDownloadBaseURL, err)
	}
	return c, nil
}

// baseURL checks an https URL without query, fragment or credentials, and
// returns it without a trailing slash.
func baseURL(s, def string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		s = def
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must be an https URL without credentials, query or fragment")
	}
	return strings.TrimSuffix(s, "/"), nil
}

// releaseURL is where a release's file is under base.
func releaseURL(base, version, file string) string {
	return base + "/terraform/" + version + "/" + file
}

func sumsFile(version string) string { return "terraform_" + version + "_SHA256SUMS" }

func zipFile(version, osArch string) string {
	return "terraform_" + version + "_" + osArch + ".zip"
}

// ParseSums reads a release's SHA256SUMS and returns the SHA-256 of each
// of its terraform zips for version, by platform. Every line must be a
// 64-digit hex sum, two spaces and a file name; a file listed twice is
// refused.
func ParseSums(sums []byte, version string) (map[string][]byte, error) {
	out := map[string][]byte{}
	seen := map[string]bool{}
	prefix, suffix := "terraform_"+version+"_", ".zip"
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		sum, file, ok := strings.Cut(line, "  ")
		if !ok || len(sum) != 64 || file == "" || strings.ContainsAny(file, " /\\") {
			return nil, errors.New("SHA256SUMS has a malformed line")
		}
		b, err := hex.DecodeString(sum)
		if err != nil || strings.ToLower(sum) != sum {
			return nil, errors.New("SHA256SUMS has a malformed sum")
		}
		if seen[file] {
			return nil, fmt.Errorf("SHA256SUMS lists %s twice", file)
		}
		seen[file] = true
		if p, ok := strings.CutPrefix(file, prefix); ok {
			if osArch, ok := strings.CutSuffix(p, suffix); ok {
				out[osArch] = b
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, errors.New("SHA256SUMS cannot be read")
	}
	return out, nil
}

// Fetcher gets a file by URL, refusing one larger than max bytes.
type Fetcher interface {
	Fetch(ctx context.Context, url string, max int64) ([]byte, error)
}

// HTTPFetcher fetches over HTTPS without following redirects.
type HTTPFetcher struct{ Client *http.Client }

// NewHTTPFetcher returns a fetcher with a timeout that does not follow
// redirects.
func NewHTTPFetcher() *HTTPFetcher {
	return &HTTPFetcher{Client: &http.Client{
		Timeout:       fetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Fetch implements Fetcher.
func (f *HTTPFetcher) Fetch(ctx context.Context, rawURL string, max int64) ([]byte, error) {
	if !strings.HasPrefix(rawURL, "https://") {
		return nil, fmt.Errorf("refusing to fetch %s: not https", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching %s: status %d", rawURL, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", rawURL, err)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("fetching %s: larger than %d bytes", rawURL, max)
	}
	return b, nil
}

// Verifier checks the signature of a SHA256SUMS and returns the ID of the
// key that made it.
type Verifier func(sums, signature []byte) (keyID string, err error)

// row is one registered platform of a version.
type row struct {
	version, osArch, downloadURL string
	sha256                       []byte
	enabled                      bool
}

func readRows(ctx context.Context, q db.Querier) (map[string]map[string]row, error) {
	rows, err := q.Query(ctx, `SELECT version, os_arch, download_url, sha256, enabled FROM tool_versions WHERE tool = $1`, Terraform)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]row{}
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.version, &r.osArch, &r.downloadURL, &r.sha256, &r.enabled); err != nil {
			return nil, err
		}
		if out[r.version] == nil {
			out[r.version] = map[string]row{}
		}
		out[r.version][r.osArch] = r
	}
	return out, rows.Err()
}

// fetched is what was verified for one version.
type fetched struct {
	sums  map[string][]byte
	keyID string
}

// Sync makes the database match c: it fetches
// and verifies the releases that miss a platform, registers them, enables
// the listed versions, disables the others and sets the default to the
// first. It changes nothing unless everything succeeds.
func Sync(ctx context.Context, q db.Querier, c Config, f Fetcher, verify Verifier) (changes []string, err error) {
	existing, err := readRows(ctx, q)
	if err != nil {
		return nil, err
	}
	got := map[string]fetched{}
	for _, v := range c.Versions {
		missing := false
		for _, p := range c.OSArch {
			if _, ok := existing[v][p]; !ok {
				missing = true
			}
		}
		if !missing {
			continue
		}
		fv, err := fetchRelease(ctx, c, f, verify, v)
		if err != nil {
			return nil, err
		}
		got[v] = fv
	}

	err = pgx.BeginFunc(ctx, q, func(tx pgx.Tx) error {
		changes = nil
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, syncLockKey); err != nil {
			return err
		}
		// Read again under the lock: another sync may have run meanwhile.
		existing, err := readRows(ctx, tx)
		if err != nil {
			return err
		}
		record := func(action, target string, details map[string]any) error {
			changes = append(changes, action+" "+target)
			details["source"] = "sync"
			return audit.Record(ctx, tx, audit.Entry{PrincipalID: audit.System, Action: action, TargetType: "tool_version",
				TargetID: target, Outcome: audit.Success, Details: details})
		}
		for _, v := range c.Versions {
			if fv, ok := got[v]; ok {
				// The new sums must agree with what is registered.
				for p, r := range existing[v] {
					if s, ok := fv.sums[p]; ok && !bytes.Equal(s, r.sha256) {
						return fmt.Errorf("terraform %s %s: the published SHA-256 differs from the registered one; the release may have been replaced", v, p)
					}
				}
			}
			for _, p := range c.OSArch {
				dl := releaseURL(c.DownloadBaseURL, v, zipFile(v, p))
				target := Terraform + "@" + v + "/" + p
				r, ok := existing[v][p]
				if !ok {
					fv, fetchedOK := got[v]
					if !fetchedOK {
						return fmt.Errorf("terraform %s %s was not fetched; run the sync again", v, p)
					}
					if _, err := tx.Exec(ctx, `INSERT INTO tool_versions (tool, version, os_arch, download_url, sha256, created_by) VALUES ($1, $2, $3, $4, $5, $6)`,
						Terraform, v, p, dl, fv.sums[p], audit.System); err != nil {
						return err
					}
					if err := record("tool_version.register", target, map[string]any{"sha256": hex.EncodeToString(fv.sums[p]), "signing_key": fv.keyID, "download_url": dl}); err != nil {
						return err
					}
					continue
				}
				if !r.enabled || r.downloadURL != dl {
					if _, err := tx.Exec(ctx, `UPDATE tool_versions SET enabled = true, download_url = $4 WHERE tool = $1 AND version = $2 AND os_arch = $3`,
						Terraform, v, p, dl); err != nil {
						return err
					}
					if err := record("tool_version.enable", target, map[string]any{"download_url": dl}); err != nil {
						return err
					}
				}
			}
		}
		for v, platforms := range existing {
			for p, r := range platforms {
				if r.enabled && (!slices.Contains(c.Versions, v) || !slices.Contains(c.OSArch, p)) {
					if _, err := tx.Exec(ctx, `UPDATE tool_versions SET enabled = false WHERE tool = $1 AND version = $2 AND os_arch = $3`, Terraform, v, p); err != nil {
						return err
					}
					if err := record("tool_version.disable", Terraform+"@"+v+"/"+p, map[string]any{}); err != nil {
						return err
					}
				}
			}
		}
		var current *string
		if err := tx.QueryRow(ctx, `SELECT version FROM tool_default_versions WHERE tool = $1`, Terraform).Scan(&current); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if current == nil || *current != c.Versions[0] {
			if _, err := tx.Exec(ctx, `INSERT INTO tool_default_versions (tool, version) VALUES ($1, $2)
ON CONFLICT (tool) DO UPDATE SET version = EXCLUDED.version`, Terraform, c.Versions[0]); err != nil {
				return err
			}
			if err := record("tool_version.set_default", Terraform+"@"+c.Versions[0], map[string]any{}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return changes, nil
}

// fetchRelease fetches a release's SHA256SUMS and signature, verifies
// them and reads the sums of the configured platforms.
func fetchRelease(ctx context.Context, c Config, f Fetcher, verify Verifier, version string) (fetched, error) {
	sums, err := f.Fetch(ctx, releaseURL(c.BaseURL, version, sumsFile(version)), MaxSums)
	if err != nil {
		return fetched{}, err
	}
	sig, err := f.Fetch(ctx, releaseURL(c.BaseURL, version, sumsFile(version)+".sig"), MaxSignature)
	if err != nil {
		return fetched{}, err
	}
	keyID, err := verify(sums, sig)
	if err != nil {
		return fetched{}, fmt.Errorf("terraform %s: %w", version, err)
	}
	parsed, err := ParseSums(sums, version)
	if err != nil {
		return fetched{}, fmt.Errorf("terraform %s: %w", version, err)
	}
	for _, p := range c.OSArch {
		if _, ok := parsed[p]; !ok {
			return fetched{}, fmt.Errorf("terraform %s: SHA256SUMS has no %s", version, zipFile(version, p))
		}
	}
	return fetched{sums: parsed, keyID: keyID}, nil
}

// ErrNoDefault is returned by Default before any version is registered.
var ErrNoDefault = errors.New("no terraform version is registered")

// Default returns the version new workspaces get.
func Default(ctx context.Context, q db.Querier) (string, error) {
	var v string
	err := q.QueryRow(ctx, `SELECT d.version FROM tool_default_versions d
WHERE d.tool = $1 AND EXISTS (SELECT 1 FROM tool_versions t WHERE t.tool = d.tool AND t.version = d.version AND t.enabled)`, Terraform).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNoDefault
	}
	return v, err
}

// Available reports whether workspaces may use version: it has an
// enabled registration.
func Available(ctx context.Context, q db.Querier, version string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tool_versions WHERE tool = $1 AND version = $2 AND enabled)`, Terraform, version).Scan(&ok)
	return ok, err
}

// Registration is one registered platform of a version, for listing.
type Registration struct {
	Version, OSArch, DownloadURL, SHA256 string
	Enabled                              bool
}

// List returns the registrations, newest version first by registration
// time, and the default version ("" when none).
func List(ctx context.Context, q db.Querier) ([]Registration, string, error) {
	rows, err := q.Query(ctx, `SELECT version, os_arch, download_url, sha256, enabled FROM tool_versions WHERE tool = $1
ORDER BY created_at DESC, version DESC, os_arch`, Terraform)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []Registration
	for rows.Next() {
		var r Registration
		var sum []byte
		if err := rows.Scan(&r.Version, &r.OSArch, &r.DownloadURL, &sum, &r.Enabled); err != nil {
			return nil, "", err
		}
		r.SHA256 = hex.EncodeToString(sum)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var def string
	if err := q.QueryRow(ctx, `SELECT version FROM tool_default_versions WHERE tool = $1`, Terraform).Scan(&def); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, "", err
	}
	return out, def, nil
}
