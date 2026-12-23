package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for statecairn-runner as git's
// credential helper (git runs "'<binary>' git-credential '<file>' get").
func TestMain(m *testing.M) {
	if os.Getenv("STATECAIRN_TEST_GIT_HELPER") == "1" && len(os.Args) == 4 && os.Args[1] == "git-credential" {
		if err := GitCredentialHelper(os.Args[2], os.Args[3], os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func writeCreds(t *testing.T, creds []GitCredential) string {
	t.Helper()
	b, err := json.Marshal(creds)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestGitCredentialHelper(t *testing.T) {
	file := writeCreds(t, []GitCredential{{Owner: "Example-Org", Token: "ghs_one"}, {Owner: "other", Token: "bad\ntoken"}})
	for _, tc := range []struct {
		op, in, want string
	}{
		{"get", "protocol=https\nhost=github.com\npath=example-org/infra.git\n\n", "username=x-access-token\npassword=ghs_one\n"},
		{"get", "protocol=https\nhost=github.com\npath=EXAMPLE-ORG/modules\n", "username=x-access-token\npassword=ghs_one\n"},
		{"get", "protocol=https\nhost=github.com\npath=someone-else/infra.git\n\n", ""}, // no token for the owner
		{"get", "protocol=https\nhost=github.com\npath=other/x.git\n\n", ""},            // a token that would break the output
		{"get", "protocol=https\nhost=github.com\n\n", ""},                              // no path
		{"get", "protocol=http\nhost=github.com\npath=example-org/infra.git\n\n", ""},
		{"get", "protocol=https\nhost=gitlab.example.com\npath=example-org/infra.git\n\n", ""},
		{"get", "protocol=https\nhost=github.com.example.com\npath=example-org/infra.git\n\n", ""},
		{"store", "protocol=https\nhost=github.com\npath=example-org/infra.git\nusername=x\npassword=y\n\n", ""},
		{"erase", "protocol=https\nhost=github.com\n\n", ""},
	} {
		var out bytes.Buffer
		if err := GitCredentialHelper(file, tc.op, strings.NewReader(tc.in), &out); err != nil {
			t.Errorf("%s %q: %v", tc.op, tc.in, err)
		}
		if out.String() != tc.want {
			t.Errorf("%s %q: wrote %q, want %q", tc.op, tc.in, out.String(), tc.want)
		}
	}
	if err := GitCredentialHelper(file, "get", strings.NewReader("no equals sign\n"), &bytes.Buffer{}); err == nil {
		t.Error("malformed input accepted")
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GitCredentialHelper(bad, "get", strings.NewReader("protocol=https\nhost=github.com\npath=a/b\n\n"), &bytes.Buffer{}); err == nil {
		t.Error("a broken file accepted")
	}
}

// git itself asks the helper, through the shell, with the configuration
// the runner gives terraform, and only for https://github.com.
func TestGitAsksTheHelper(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	file := writeCreds(t, []GitCredential{{Owner: "example-org", Token: "ghs_one"}})
	helper := "!'" + self + "' git-credential '" + file + "'" // as run.gitCredentials makes it
	fill := func(input string) string {
		t.Helper()
		cmd := exec.Command(gitBin, "credential", "fill")
		cmd.Env = append(gitEnv(helper), "HOME="+t.TempDir(), "PATH="+os.Getenv("PATH"), "STATECAIRN_TEST_GIT_HELPER=1", "GIT_CONFIG_NOSYSTEM=1")
		cmd.Stdin = strings.NewReader(input)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output() // fails when nothing gives a password
		t.Logf("git: %v\n%s", err, stderr.String())
		return string(out)
	}
	if got := fill("protocol=https\nhost=github.com\npath=example-org/infra.git\n\n"); !strings.Contains(got, "username=x-access-token\npassword=ghs_one\n") {
		t.Errorf("github.com: %q", got)
	}
	if got := fill("protocol=https\nhost=gitlab.example.com\npath=example-org/infra.git\n\n"); strings.Contains(got, "ghs_one") {
		t.Errorf("another host got the token: %q", got)
	}
}

// The runner asks for git credentials before terraform init, keeps them
// in a file only it can read, and points git at itself as the helper.
func TestPlanGitCredentials(t *testing.T) {
	s := newSetup(t, PlanPhase)
	envOut := filepath.Join(t.TempDir(), "env")
	s.o.Self = "/statecairn-runner"
	s.c.gitCreds = []GitCredential{{Owner: "example-org", Token: "ghs_secret", ExpiresAt: time.Now().Add(time.Hour)}}
	s.c.job.Env = []Variable{{Key: "FAKE_ENV_OUT", Value: envOut}}
	if res := s.run(t); !res.Succeeded {
		t.Fatalf("result = %+v\n%s", res, s.c.log())
	}
	file := filepath.Join(s.work, "git-credentials.json")
	b, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	env := "\n" + string(b)
	for _, want := range []string{
		"\nGIT_CONFIG_COUNT=4\n",
		"\nGIT_CONFIG_KEY_2=credential.https://github.com.helper\n",
		"\nGIT_CONFIG_VALUE_2=!'/statecairn-runner' git-credential '" + file + "'\n",
		"\nGIT_CONFIG_KEY_3=credential.https://github.com.useHttpPath\n",
		"\nGIT_CONFIG_VALUE_3=true\n",
	} {
		if !strings.Contains(env, want) {
			t.Errorf("environment lacks %q:\n%s", want, b)
		}
	}
	if strings.Contains(env, "ghs_secret") || strings.Contains(s.c.log(), "ghs_secret") {
		t.Error("the token is in the environment or the log")
	}
	fi, err := os.Stat(file)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file %v, %v", fi, err)
	}
	if c, _ := os.ReadFile(file); !strings.Contains(string(c), "ghs_secret") {
		t.Errorf("credentials file %s", c)
	}
}

// Without credentials, or when they cannot be read, the run goes on and
// git gets no helper.
func TestPlanWithoutGitCredentials(t *testing.T) {
	for name, set := range map[string]func(*setup){
		"none":          func(s *setup) { s.o.Self = "/statecairn-runner" },
		"no self":       func(s *setup) { s.c.gitCreds = []GitCredential{{Owner: "o", Token: "t"}} },
		"quote in path": func(s *setup) { s.o.Self = "/odd'name"; s.c.gitCreds = []GitCredential{{Owner: "o", Token: "t"}} },
		"api fails":     func(s *setup) { s.o.Self = "/statecairn-runner"; s.c.gitCredsE = errors.New("502") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSetup(t, PlanPhase)
			envOut := filepath.Join(t.TempDir(), "env")
			s.c.job.Env = []Variable{{Key: "FAKE_ENV_OUT", Value: envOut}}
			set(s)
			if res := s.run(t); !res.Succeeded {
				t.Fatalf("result = %+v\n%s", res, s.c.log())
			}
			b, err := os.ReadFile(envOut)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(b), "GIT_CONFIG_COUNT=2\n") || strings.Contains(string(b), "credential.") {
				t.Errorf("environment:\n%s", b)
			}
			if _, err := os.Stat(filepath.Join(s.work, "git-credentials.json")); !os.IsNotExist(err) {
				t.Errorf("credentials file: %v", err)
			}
			if name == "api fails" && !strings.Contains(s.c.log(), "reading git credentials failed") {
				t.Errorf("log:\n%s", s.c.log())
			}
		})
	}
}
