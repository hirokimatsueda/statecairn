package runner

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Bounds of the terraform release.
const (
	MaxZip       = 256 << 20
	MaxBinary    = 512 << 20
	fetchTimeout = 10 * time.Minute
)

var errChecksum = errors.New("the SHA-256 of the download does not match the registered one")

// NewHTTPFetch returns a Fetch over HTTPS that does not follow redirects,
// trusting tlsConfig's roots (nil: the system's).
func NewHTTPFetch(tlsConfig *tls.Config) func(ctx context.Context, url string, max int64) ([]byte, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tlsConfig
	client := &http.Client{
		Transport:     transport,
		Timeout:       fetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return func(ctx context.Context, url string, max int64) ([]byte, error) {
		if !strings.HasPrefix(url, "https://") {
			return nil, errors.New("the download URL is not https")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("download status %d", resp.StatusCode)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > max {
			return nil, fmt.Errorf("download larger than %d bytes", max)
		}
		return b, nil
	}
}

// installTerraform downloads the release, checks its SHA-256 against the
// registered one before anything else, and writes the zip's terraform
// entry to path.
func installTerraform(ctx context.Context, fetch func(context.Context, string, int64) ([]byte, error), b Binary, path string) error {
	want, err := hex.DecodeString(b.SHA256)
	if err != nil || len(want) != sha256.Size {
		return errors.New("the registered SHA-256 is malformed")
	}
	zipped, err := fetch(ctx, b.DownloadURL, MaxZip)
	if err != nil {
		return err
	}
	got := sha256.Sum256(zipped)
	if subtle.ConstantTimeCompare(got[:], want) != 1 {
		return errChecksum
	}
	zr, err := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	if err != nil {
		return errors.New("the download is not a zip")
	}
	for _, f := range zr.File {
		if f.Name != "terraform" {
			continue
		}
		if f.UncompressedSize64 > MaxBinary {
			return errors.New("terraform is too large")
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		defer rc.Close()
		out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
		if err != nil {
			return err
		}
		n, err := io.Copy(out, io.LimitReader(rc, MaxBinary+1))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err == nil && n > MaxBinary {
			err = errors.New("terraform is too large")
		}
		return err
	}
	return errors.New("the zip holds no terraform")
}

// terraform runs terraform in the configuration directory with the output
// to stdout (the log when nil) and errors to the log, and returns its exit
// code (-1 when it could not run). After a cancel, only show runs, for
// the final State.
func (r *run) terraform(stdout io.Writer, args ...string) int {
	if stdout == nil {
		stdout = r.out
	}
	cmd := exec.Command(r.bin, args...)
	cmd.Dir = r.dir
	cmd.Env = r.env()
	cmd.Stdout, cmd.Stderr = stdout, r.out
	// show runs next to the apply (the State watcher) and after a cancel
	// (the final State); it is short and not the process cancel stops.
	tracked := args[0] != "show"
	r.mu.Lock()
	if r.canceled && tracked {
		r.mu.Unlock()
		return -1
	}
	err := cmd.Start()
	if err == nil && tracked {
		r.proc = cmd.Process
	}
	r.mu.Unlock()
	if err != nil {
		r.logf("running terraform failed")
		return -1
	}
	// No context ends the process: stopping goes through cancel, which lets
	// terraform finish gracefully.
	err = cmd.Wait()
	if tracked {
		r.mu.Lock()
		r.proc = nil
		r.mu.Unlock()
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exitErr):
		return exitErr.ExitCode()
	}
	r.logf("running terraform failed")
	return -1
}

// env is terraform's environment: fixed settings and what Options.Env
// passes on.
func (r *run) env() []string {
	env := []string{
		"HOME=" + r.o.Home,
		"PATH=" + filepath.Dir(r.bin) + ":/usr/bin:/bin",
		"TF_IN_AUTOMATION=1",
		"TF_INPUT=0",
		"CHECKPOINT_DISABLE=1",
	}
	env = append(env, gitEnv(r.gitHelper)...)
	env = append(env, r.gcpEnv...)
	env = append(env, r.o.Env...)
	// The workspace's environment variables come last: os/exec uses the
	// last value of a duplicate key, so they may set AWS_REGION. The API
	// refuses the names the runner decides (threat-model.md §6.4); the
	// runner also drops those it sets itself, so that a variable stored
	// before a name was refused cannot replace them.
	for _, v := range r.job.Env {
		if protectedEnv(v.Key) {
			continue
		}
		env = append(env, v.Key+"="+v.Value)
	}
	return env
}

// gitEnv configures git, which terraform runs to install modules from Git
// sources. The runner image has no SSH
// client and the network policy opens only port 443, so the SSH forms of
// GitHub addresses are rewritten to HTTPS (url.<base>.insteadOf, set
// through git's GIT_CONFIG_COUNT/KEY/VALUE environment). git never prompts:
// there is no terminal, and a private repository it cannot read fails.
// With a helper, git asks it, and only it, for the
// credentials of https://github.com, giving the repository's path.
func gitEnv(helper string) []string {
	config := [][2]string{
		{"url.https://github.com/.insteadOf", "git@github.com:"},
		{"url.https://github.com/.insteadOf", "ssh://git@github.com/"},
	}
	if helper != "" {
		config = append(config,
			[2]string{"credential.https://" + gitHost + ".helper", helper},
			[2]string{"credential.https://" + gitHost + ".useHttpPath", "true"})
	}
	env := []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=" + strconv.Itoa(len(config))}
	for i, kv := range config {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return env
}

// protectedEnv reports whether key, without regard to case, is one the
// runner sets: the fixed settings above, git's (GIT_*),
// the Pod Identity credentials, web identity's and Google
// Cloud's (the credential variables the google
// provider reads, which would hold a static key or replace the run's).
func protectedEnv(key string) bool {
	k := strings.ToUpper(key)
	switch k {
	case "HOME", "PATH", "TF_IN_AUTOMATION", "TF_INPUT", "CHECKPOINT_DISABLE",
		"AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_SESSION_NAME":
		return true
	}
	if googleCredentialEnv[k] {
		return true
	}
	return strings.HasPrefix(k, "AWS_CONTAINER_") || strings.HasPrefix(k, "GIT_")
}

// allowedEnv names what the runner passes on from its own environment:
// the credentials EKS Pod Identity adds, those for web identity that the
// Job sets on k3s, the Region and proxy settings.
var allowedEnv = map[string]bool{
	"AWS_CONTAINER_CREDENTIALS_FULL_URI":     true,
	"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": true,
	"AWS_ROLE_ARN":                           true,
	"AWS_WEB_IDENTITY_TOKEN_FILE":            true,
	"AWS_ROLE_SESSION_NAME":                  true,
	"AWS_REGION":                             true,
	"AWS_DEFAULT_REGION":                     true,
	"HTTPS_PROXY":                            true,
	"https_proxy":                            true,
	"NO_PROXY":                               true,
	"no_proxy":                               true,
}

// AllowedEnv keeps the entries of environ that terraform may see. The
// runner's own settings (STATECAIRN_*) are not among them.
func AllowedEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if ok && allowedEnv[k] {
			out = append(out, kv)
		}
	}
	return out
}
