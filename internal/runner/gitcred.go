package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Git credentials for private module repositories.
// The runner gets, from the runner API,
// a token per GitHub account whose module repositories are registered;
// each may only read those repositories. It keeps them in a file of the
// work directory and has git ask for them through a credential helper,
// itself (statecairn-runner git-credential FILE), since git runs helpers
// as separate processes.

// GitCredential is the token for one GitHub account's module repositories
// (GET /git-credentials).
type GitCredential struct {
	Owner     string    `json:"owner"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// gitHost is the only host the helper answers for; the runner configures
// git to ask it only for https://github.com.
const gitHost = "github.com"

// maxCredentialInput bounds what git sends the helper.
const maxCredentialInput = 64 << 10

// GitCredentialHelper is the credential helper: git runs it with an
// operation (get, store, erase) and the request on in, as key=value lines
// (git "gitcredentials"). For get of https://github.com/OWNER/…, it writes
// the token of OWNER from file as the password; for anything else it
// writes nothing, and git goes on without credentials. store and erase do
// nothing.
func GitCredentialHelper(file, op string, in io.Reader, out io.Writer) error {
	if op != "get" {
		return nil
	}
	attrs := map[string]string{}
	sc := bufio.NewScanner(io.LimitReader(in, maxCredentialInput))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return errors.New("git-credential: malformed input")
		}
		attrs[k] = v
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if attrs["protocol"] != "https" || attrs["host"] != gitHost {
		return nil
	}
	owner, _, ok := strings.Cut(attrs["path"], "/")
	if !ok || owner == "" {
		return nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var creds []GitCredential
	if err := json.Unmarshal(b, &creds); err != nil {
		return errors.New("git-credential: the credentials file is not valid")
	}
	for _, c := range creds {
		if strings.EqualFold(c.Owner, owner) && validToken(c.Token) {
			_, err := fmt.Fprintf(out, "username=x-access-token\npassword=%s\n", c.Token)
			return err
		}
	}
	return nil
}

// validToken keeps a token that could break the helper's output out of it.
func validToken(t string) bool {
	return t != "" && !strings.ContainsAny(t, "\r\n\x00")
}

// credentialsFile is where the runner keeps the git credentials.
func (r *run) credentialsFile() string { return filepath.Join(r.o.WorkDir, "git-credentials.json") }

// gitCredentials asks the API for the git credentials and, if there are
// any and the runner knows its own path, writes them for the helper and
// returns the helper's command for git (shell syntax: git runs helpers
// with the shell). Failing to get them is not fatal: only private modules
// need them, and terraform init says so if one cannot be installed.
func (r *run) gitCredentials(ctx context.Context) string {
	if r.o.Self == "" || strings.ContainsAny(r.o.Self+r.credentialsFile(), "'\n") {
		return ""
	}
	creds, err := r.c.GitCredentials(ctx)
	if err != nil {
		r.logf("reading git credentials failed; modules in private repositories cannot be installed")
		return ""
	}
	if len(creds) == 0 {
		return ""
	}
	b, err := json.Marshal(creds)
	if err != nil {
		return ""
	}
	if err := os.WriteFile(r.credentialsFile(), b, 0o600); err != nil {
		r.logf("writing git credentials failed; modules in private repositories cannot be installed")
		return ""
	}
	// "!": a shell snippet. A value that is not an absolute path would get
	// "git credential-" prefixed (git "gitcredentials"); the quotes keep
	// the paths whole.
	return "!'" + r.o.Self + "' git-credential '" + r.credentialsFile() + "'"
}
