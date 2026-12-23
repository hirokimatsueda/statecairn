// Command statecairn-runner executes one phase of one run inside a
// Kubernetes Job. It is PID 1 of the Job's
// container and runs terraform as its child.
//
// It reads its configuration from the environment:
//
//	STATECAIRN_RUNNER_API         the runner API, https://… (required)
//	STATECAIRN_RUNNER_TOKEN_FILE  the token it presents (default
//	                              /var/run/secrets/statecairn/token)
//	STATECAIRN_RUNNER_CA_FILE     PEM certificates trusted besides the
//	                              system's (the API's internal CA, a mirror's)
//	STATECAIRN_RUNNER_WORK_DIR    where it works (default /work)
//	HOME                          terraform's HOME
//
// Which run and phase it does is decided by the API from the token.
//
// git, which terraform runs to install modules, runs it again as its
// credential helper (statecairn-runner git-credential FILE OPERATION) to
// read the tokens of private module repositories.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/hirokimatsueda/statecairn/internal/runner"
)

// The environment variables read.
const (
	envAPI       = "STATECAIRN_RUNNER_API"
	envTokenFile = "STATECAIRN_RUNNER_TOKEN_FILE"
	envCAFile    = "STATECAIRN_RUNNER_CA_FILE"
	envWorkDir   = "STATECAIRN_RUNNER_WORK_DIR"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "statecairn-runner:", err)
		os.Exit(1)
	}
}

func run() error {
	// git runs the runner as its credential helper:
	// statecairn-runner git-credential FILE OPERATION.
	if len(os.Args) == 4 && os.Args[1] == "git-credential" {
		return runner.GitCredentialHelper(os.Args[2], os.Args[3], os.Stdin, os.Stdout)
	}
	if len(os.Args) != 1 {
		return fmt.Errorf("takes no arguments; see %s and the other variables", envAPI)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	tokenFile := os.Getenv(envTokenFile)
	if tokenFile == "" {
		tokenFile = "/var/run/secrets/statecairn/token"
	}
	workDir := os.Getenv(envWorkDir)
	if workDir == "" {
		workDir = "/work"
	}
	home := os.Getenv("HOME")
	if home == "" {
		return fmt.Errorf("HOME is not set")
	}
	client, err := runner.NewClient(os.Getenv(envAPI), tokenFile, os.Getenv(envCAFile))
	if err != nil {
		return err
	}
	// SIGTERM comes when the Job is deleted (a cancel); SIGINT when
	// run by hand. The first stops terraform gracefully, the second kills.
	stop := make(chan os.Signal, 2)
	signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
	return runner.Run(context.Background(), client, runner.Options{
		WorkDir: workDir,
		Home:    home,
		OSArch:  runtime.GOOS + "_" + runtime.GOARCH,
		Fetch:   runner.NewHTTPFetch(client.TLSConfig()),
		Env:     runner.AllowedEnv(os.Environ()),
		Self:    self,
		Stop:    stop,
	})
}
