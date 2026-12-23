// Command statecairn-api is the API server and its administrative commands:
//
//	statecairn-api serve
//	statecairn-api migrate
//	statecairn-api bootstrap -organization NAME [-team NAME] [-token-ttl DURATION] [-tfrc FILE -hostname HOST]
//	statecairn-api list-tokens [-owner ID] [-inactive]
//	statecairn-api revoke-token -id ID
//	statecairn-api revoke-sessions -user ID [-tokens]
//	statecairn-api revoke-all-tokens [-sessions] [-confirm]
//	statecairn-api set-maintenance (-on -reason TEXT | -off [-process-held-events | -drop-held-events])
//	statecairn-api show-maintenance
//	statecairn-api link-team -team ID -org LOGIN:ID -github-team SLUG
//	statecairn-api unlink-team -team ID
//	statecairn-api create-team -organization NAME -name NAME
//	statecairn-api delete-team -team ID
//	statecairn-api list-teams -organization NAME
//	statecairn-api set-project-role -project ID -team ID -role read|plan|write|maintain|admin
//	statecairn-api remove-project-role -project ID -team ID
//	statecairn-api set-workspace-role -workspace ID -team ID -role none|read|plan|write|maintain|admin
//	statecairn-api remove-workspace-role -workspace ID -team ID
//	statecairn-api list-roles -organization NAME [-team ID]
//	statecairn-api create-team-token -team ID [-ttl DURATION] [-description TEXT]
//	statecairn-api sync-tool-versions
//	statecairn-api list-tool-versions
//	statecairn-api set-runner-scope -workspace ID -scope project|workspace
//	statecairn-api runner-service-accounts (-workspace ID | -organization NAME [-json])
//	statecairn-api set-project-limits -project ID -max-concurrent-runs N
//	statecairn-api delete-project -project ID [-dry-run]
//	statecairn-api set-provider-lock -workspace ID -required true|false
//	statecairn-api set-approval-policy (-workspace ID | -project ID) -approver-team ID [-required N] [-allow-self-approval] [-allow-auto-apply]
//	statecairn-api delete-approval-policy (-workspace ID | -project ID)
//	statecairn-api list-approval-policies -organization NAME
//	statecairn-api link-github-repo -workspace ID -repo OWNER/NAME -branch BRANCH [-working-directory DIR] [-trigger-prefix PATH]... [-no-pr-plans] [-no-apply-on-merge]
//	statecairn-api unlink-github-repo -workspace ID
//	statecairn-api list-github-repos -organization NAME
//	statecairn-api list-github-deliveries [-failed]
//	statecairn-api forget-github-delivery -delivery ID
//	statecairn-api set-project-github-app -project ID (-app NAME | -none)
//	statecairn-api list-github-apps -organization NAME
//	statecairn-api set-drift-check -workspace ID (-interval DURATION | -off)
//	statecairn-api list-drift-checks -organization NAME
//	statecairn-api add-module-repo -organization NAME -repo OWNER/NAME
//	statecairn-api remove-module-repo -organization NAME -repo OWNER/NAME
//	statecairn-api list-module-repos -organization NAME
//	statecairn-api list-state-versions -workspace ID [-limit N]
//	statecairn-api rollback-state -workspace ID -to ID -reason TEXT [-wait DURATION]
//	statecairn-api adopt-state-versions -audit FILE... -since TIME (-reason TEXT | -dry-run) [-wait DURATION]
//	statecairn-api set-gcp-credentials (-workspace ID | -project ID) -provider NAME -plan-service-account EMAIL -apply-service-account EMAIL [-audience AUD]
//	statecairn-api delete-gcp-credentials (-workspace ID | -project ID)
//	statecairn-api list-gcp-credentials -organization NAME
//	statecairn-api gcp-jwks < PUBLIC-KEYS
//	statecairn-api rewrap-keys -key state|secrets -from KEY-ARN -to KEY-ARN [-dry-run]
//	statecairn-api backup-db -file FILE [-max-bytes N]
//	statecairn-api restore-db-fetch -key KEY -file FILE [-max-bytes N]
//	statecairn-api config-plan -f FILE [-prune]
//	statecairn-api config-apply -f FILE [-prune]
//	statecairn-api config-vars -f FILE -address URL -token-file FILE [-apply] [-prune]
//
// All but gcp-jwks, config-vars (which calls the API), backup-db and
// restore-db-fetch connect to the database named by
// STATECAIRN_DATABASE_URL. serve reads the rest of its configuration from
// the environment too (see internal/server). The connection string is read from the environment rather than a flag so
// that the password does not appear in process listings. migrate needs
// the migration role, sync-tool-versions a member of statecairn_toolsync,
// the others the application role.
// link-team also needs
// STATECAIRN_GITHUB_CLIENT_ID and STATECAIRN_GITHUB_PRIVATE_KEY_FILE.
// sync-tool-versions reads STATECAIRN_TERRAFORM_VERSIONS and the
// STATECAIRN_TOOL_* settings (internal/toolversions) and fetches from the
// release site. rewrap-keys also needs STATECAIRN_AWS_REGION (and for the
// state key STATECAIRN_STATE_BUCKET) and AWS credentials from EKS Pod
// Identity or web identity, with a role made for the key change.
// backup-db and restore-db-fetch need
// STATECAIRN_AWS_REGION, STATECAIRN_BACKUP_BUCKET and
// STATECAIRN_STATE_KMS_KEY_ID and AWS credentials the same way, with the
// backup role and the restore role.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/migrate"
	"github.com/hirokimatsueda/statecairn/internal/server"
	"github.com/hirokimatsueda/statecairn/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const envDatabaseURL = server.EnvDatabaseURL

const envSlackWebhooksFile = server.EnvSlackWebhooksFile

const usage = `usage:
  statecairn-api serve
  statecairn-api migrate
  statecairn-api bootstrap -organization NAME [-team NAME] [-token-ttl DURATION] [-tfrc FILE -hostname HOST]
  statecairn-api list-tokens [-owner ID] [-inactive]
  statecairn-api revoke-token -id ID
  statecairn-api revoke-sessions -user ID [-tokens]
  statecairn-api revoke-all-tokens [-sessions] [-confirm]
  statecairn-api set-maintenance (-on -reason TEXT | -off [-process-held-events | -drop-held-events])
  statecairn-api show-maintenance
  statecairn-api link-team -team ID -org LOGIN:ID -github-team SLUG
  statecairn-api unlink-team -team ID
  statecairn-api create-team -organization NAME -name NAME
  statecairn-api delete-team -team ID
  statecairn-api list-teams -organization NAME
  statecairn-api set-project-role -project ID -team ID -role read|plan|write|maintain|admin
  statecairn-api remove-project-role -project ID -team ID
  statecairn-api set-workspace-role -workspace ID -team ID -role none|read|plan|write|maintain|admin
  statecairn-api remove-workspace-role -workspace ID -team ID
  statecairn-api list-roles -organization NAME [-team ID]
  statecairn-api create-team-token -team ID [-ttl DURATION] [-description TEXT]
  statecairn-api sync-tool-versions
  statecairn-api list-tool-versions
  statecairn-api set-runner-scope -workspace ID -scope project|workspace
  statecairn-api runner-service-accounts (-workspace ID | -organization NAME [-json])
  statecairn-api set-project-limits -project ID -max-concurrent-runs N
  statecairn-api delete-project -project ID [-dry-run]
  statecairn-api set-provider-lock -workspace ID -required true|false
  statecairn-api set-approval-policy (-workspace ID | -project ID) -approver-team ID [-required N] [-allow-self-approval] [-allow-auto-apply]
  statecairn-api delete-approval-policy (-workspace ID | -project ID)
  statecairn-api list-approval-policies -organization NAME
  statecairn-api set-notification (-workspace ID | -project ID) -destination NAME [-events LIST]
  statecairn-api remove-notification (-workspace ID | -project ID) -destination NAME
  statecairn-api list-notifications -organization NAME
  statecairn-api test-notification -destination NAME
  statecairn-api link-github-repo -workspace ID -repo OWNER/NAME -branch BRANCH [-working-directory DIR] [-trigger-prefix PATH]... [-no-pr-plans] [-no-apply-on-merge]
  statecairn-api unlink-github-repo -workspace ID
  statecairn-api list-github-repos -organization NAME
  statecairn-api list-github-deliveries [-failed]
  statecairn-api forget-github-delivery -delivery ID
  statecairn-api set-project-github-app -project ID (-app NAME | -none)
  statecairn-api list-github-apps -organization NAME
  statecairn-api set-drift-check -workspace ID (-interval DURATION | -off)
  statecairn-api list-drift-checks -organization NAME
  statecairn-api add-module-repo -organization NAME -repo OWNER/NAME
  statecairn-api remove-module-repo -organization NAME -repo OWNER/NAME
  statecairn-api list-module-repos -organization NAME
  statecairn-api list-state-versions -workspace ID [-limit N]
  statecairn-api rollback-state -workspace ID -to ID -reason TEXT [-wait DURATION]
  statecairn-api adopt-state-versions -audit FILE... -since TIME (-reason TEXT | -dry-run) [-wait DURATION]
  statecairn-api set-gcp-credentials (-workspace ID | -project ID) -provider NAME -plan-service-account EMAIL -apply-service-account EMAIL [-audience AUD]
  statecairn-api delete-gcp-credentials (-workspace ID | -project ID)
  statecairn-api list-gcp-credentials -organization NAME
  statecairn-api gcp-jwks < PUBLIC-KEYS
  statecairn-api rewrap-keys -key state|secrets -from KEY-ARN -to KEY-ARN [-dry-run]
  statecairn-api backup-db -file FILE [-max-bytes N]
  statecairn-api restore-db-fetch -key KEY -file FILE [-max-bytes N]
  statecairn-api config-plan -f FILE [-prune]
  statecairn-api config-apply -f FILE [-prune]
  statecairn-api config-vars -f FILE -address URL -token-file FILE [-apply] [-prune]
`

func main() {
	// Kubernetes stops a pod with SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "statecairn-api:", err)
		if errors.Is(err, flag.ErrHelp) || errors.Is(err, errUsage) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

var errUsage = errors.New("invalid arguments")

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}
	switch args[0] {
	case "serve":
		if len(args) != 1 {
			fmt.Fprint(stderr, usage)
			return errUsage
		}
		return runServe(ctx, stderr)
	case "migrate":
		if len(args) != 1 {
			fmt.Fprint(stderr, usage)
			return errUsage
		}
		return runMigrate(ctx, stderr)
	case "bootstrap":
		return runBootstrap(ctx, args[1:], stdout, stderr)
	case "list-tokens":
		return runListTokens(ctx, args[1:], stdout, stderr)
	case "revoke-token":
		return runRevokeToken(ctx, args[1:], stderr)
	case "revoke-all-tokens":
		return runRevokeAllTokens(ctx, args[1:], stderr)
	case "set-maintenance":
		return runSetMaintenance(ctx, args[1:], stderr)
	case "show-maintenance":
		return runShowMaintenance(ctx, args[1:], stdout, stderr)
	case "revoke-sessions":
		return runRevokeSessions(ctx, args[1:], stderr)
	case "link-team":
		return runLinkTeam(ctx, args[1:], stderr)
	case "unlink-team":
		return runUnlinkTeam(ctx, args[1:], stderr)
	case "create-team":
		return runCreateTeam(ctx, args[1:], stdout, stderr)
	case "delete-team":
		return runDeleteTeam(ctx, args[1:], stderr)
	case "list-teams":
		return runListTeams(ctx, args[1:], stdout, stderr)
	case "set-project-role":
		return runSetProjectRole(ctx, args[1:], stderr)
	case "remove-project-role":
		return runRemoveProjectRole(ctx, args[1:], stderr)
	case "set-workspace-role":
		return runSetWorkspaceRole(ctx, args[1:], stderr)
	case "remove-workspace-role":
		return runRemoveWorkspaceRole(ctx, args[1:], stderr)
	case "create-team-token":
		return runCreateTeamToken(ctx, args[1:], stdout, stderr)
	case "list-roles":
		return runListRoles(ctx, args[1:], stdout, stderr)
	case "sync-tool-versions":
		return runSyncToolVersions(ctx, args[1:], stderr)
	case "list-tool-versions":
		return runListToolVersions(ctx, args[1:], stdout, stderr)
	case "set-runner-scope":
		return runSetRunnerScope(ctx, args[1:], stdout, stderr)
	case "runner-service-accounts":
		return runRunnerServiceAccounts(ctx, args[1:], stdout, stderr)
	case "delete-project":
		return runDeleteProject(ctx, args[1:], stdout, stderr)
	case "set-project-limits":
		return runSetProjectLimits(ctx, args[1:], stderr)
	case "set-provider-lock":
		return runSetProviderLock(ctx, args[1:], stderr)
	case "set-approval-policy":
		return runSetApprovalPolicy(ctx, args[1:], stderr)
	case "delete-approval-policy":
		return runDeleteApprovalPolicy(ctx, args[1:], stderr)
	case "list-approval-policies":
		return runListApprovalPolicies(ctx, args[1:], stdout, stderr)
	case "set-notification":
		return runSetNotification(ctx, args[1:], stderr)
	case "remove-notification":
		return runRemoveNotification(ctx, args[1:], stderr)
	case "list-notifications":
		return runListNotifications(ctx, args[1:], stdout, stderr)
	case "test-notification":
		return runTestNotification(ctx, args[1:], stdout, stderr)
	case "link-github-repo":
		return runLinkGitHubRepo(ctx, args[1:], stderr)
	case "unlink-github-repo":
		return runUnlinkGitHubRepo(ctx, args[1:], stderr)
	case "list-github-deliveries":
		return runListGitHubDeliveries(ctx, args[1:], stdout, stderr)
	case "forget-github-delivery":
		return runForgetGitHubDelivery(ctx, args[1:], stdout, stderr)
	case "list-github-repos":
		return runListGitHubRepos(ctx, args[1:], stdout, stderr)
	case "set-project-github-app":
		return runSetProjectGitHubApp(ctx, args[1:], stderr)
	case "list-github-apps":
		return runListGitHubApps(ctx, args[1:], stdout, stderr)
	case "set-drift-check":
		return runSetDriftCheck(ctx, args[1:], stderr)
	case "list-drift-checks":
		return runListDriftChecks(ctx, args[1:], stdout, stderr)
	case "add-module-repo":
		return runAddModuleRepo(ctx, args[1:], stderr)
	case "remove-module-repo":
		return runRemoveModuleRepo(ctx, args[1:], stderr)
	case "list-module-repos":
		return runListModuleRepos(ctx, args[1:], stdout, stderr)
	case "list-state-versions":
		return runListStateVersions(ctx, args[1:], stdout, stderr)
	case "adopt-state-versions":
		return runAdoptStateVersions(ctx, args[1:], stdout, stderr)
	case "rollback-state":
		return runRollbackState(ctx, args[1:], stdout, stderr)
	case "set-gcp-credentials":
		return runSetGCPCredentials(ctx, args[1:], stderr)
	case "delete-gcp-credentials":
		return runDeleteGCPCredentials(ctx, args[1:], stderr)
	case "list-gcp-credentials":
		return runListGCPCredentials(ctx, args[1:], stdout, stderr)
	case "gcp-jwks":
		return runGCPJWKS(args[1:], os.Stdin, stdout, stderr)
	case "rewrap-keys":
		return runRewrapKeys(ctx, args[1:], stdout, stderr)
	case "backup-db":
		return runBackupDB(ctx, args[1:], stdout, stderr)
	case "restore-db-fetch":
		return runRestoreDBFetch(ctx, args[1:], stdout, stderr)
	case "config-plan":
		return runConfigPlan(ctx, args[1:], stdout, stderr)
	case "config-apply":
		return runConfigApply(ctx, args[1:], stdout, stderr)
	case "config-vars":
		return runConfigVars(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprint(stderr, usage)
		return errUsage
	}
}

func connect(ctx context.Context) (*pgx.Conn, error) {
	url := os.Getenv(envDatabaseURL)
	if url == "" {
		return nil, fmt.Errorf("%s is not set", envDatabaseURL)
	}
	return pgx.Connect(ctx, url)
}

// The deploy Jobs (migrate, sync-tool-versions) wait this long for the
// database to become reachable, trying every waitEvery, each try bounded
// by waitTry.
const (
	waitFor   = 60 * time.Second
	waitEvery = 2 * time.Second
	waitTry   = 10 * time.Second
)

// connectWait is connect for the deploy Jobs. A new Pod may start before
// the network plugin allows its traffic (Kubernetes docs, Network
// Policies, "Pod lifecycle"; seen on k3s, where the first connection of
// a Job was refused for a few seconds: docs/operations/k3s.md), so a
// failure to reach the server is tried again for a while. Other failures
// (authentication, a bad connection string) are returned at once.
func connectWait(ctx context.Context, stderr io.Writer) (*pgx.Conn, error) {
	return waitReachable(ctx, waitFor, waitEvery, waitTry, connect, func(err error) {
		fmt.Fprintln(stderr, "database not reachable yet, trying again:", err)
	})
}

// waitReachable calls try until it succeeds, fails with an error other
// than unreachable, or total has passed.
func waitReachable[T any](ctx context.Context, total, every, each time.Duration, try func(context.Context) (T, error), retrying func(error)) (T, error) {
	return waitWhile(ctx, total, every, each, unreachable, try, retrying)
}

// waitWhile calls try until it succeeds, fails with an error that retry
// rejects, or total has passed. Each try is bounded by each, and tries are
// every apart.
func waitWhile[T any](ctx context.Context, total, every, each time.Duration, retry func(error) bool, try func(context.Context) (T, error), retrying func(error)) (T, error) {
	end := time.Now().Add(total)
	for {
		tctx, cancel := context.WithTimeout(ctx, each)
		v, err := try(tctx)
		cancel()
		if err == nil || ctx.Err() != nil || !retry(err) || time.Now().Add(every).After(end) {
			return v, err
		}
		retrying(err)
		select {
		case <-ctx.Done():
			return v, err
		case <-time.After(every):
		}
	}
}

// unreachable reports whether err is a failure to reach the database
// server (refused, timed out, name not resolved), as opposed to an
// answer from it.
func unreachable(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return false
	}
	var opErr *net.OpError
	var dnsErr *net.DNSError
	return errors.As(err, &opErr) || errors.As(err, &dnsErr) || errors.Is(err, context.DeadlineExceeded)
}

func runMigrate(ctx context.Context, stderr io.Writer) error {
	conn, err := connectWait(ctx, stderr)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	applied, err := migrate.Apply(ctx, conn, migrations.FS)
	for _, name := range applied {
		fmt.Fprintln(stderr, "applied", name)
	}
	if err == nil && len(applied) == 0 {
		fmt.Fprintln(stderr, "schema is up to date")
	}
	return err
}

func runBootstrap(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization to create (required)")
	team := fs.String("team", "owners", "name of the owner team to create")
	ttl := fs.Duration("token-ttl", auth.DefaultTokenTTL, "lifetime of the owner team's token (at most 8760h)")
	tfrc := fs.String("tfrc", "", "write the token to this new terraform CLI configuration file instead of printing it (needs -hostname)")
	host := fs.String("hostname", "", "with -tfrc: the hostname[:port] the CLI connects to")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || fs.NArg() != 0 || (*tfrc == "") != (*host == "") {
		fs.Usage()
		return errUsage
	}
	if *host != "" && !cliHostname.MatchString(*host) {
		return fmt.Errorf("-hostname must be a host name or IPv4 address with an optional port: %q", *host)
	}

	// Create the file first, so that a token is never issued that cannot
	// be stored. O_EXCL: never overwrite another configuration.
	var out *os.File
	if *tfrc != "" {
		f, err := os.OpenFile(*tfrc, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		out = f
		defer func() {
			if out != nil {
				out.Close()
				os.Remove(*tfrc)
			}
		}()
	}

	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	res, err := bootstrap.Run(ctx, conn, bootstrap.Options{Organization: *org, Team: *team, TokenTTL: *ttl})
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "created organization %s (%s), owner team %s (%s), project %q (%s)\n",
		*org, res.OrganizationID, *team, res.TeamID, bootstrap.DefaultProjectName, res.ProjectID)
	if out == nil {
		fmt.Fprintf(stderr, "token %s expires at %s; it is printed below once and cannot be shown again\n",
			res.TokenID, res.ExpiresAt.UTC().Format(time.RFC3339))
		_, err = fmt.Fprintln(stdout, res.Token)
		return err
	}
	if !tokenChars.MatchString(res.Token) {
		return errors.New("the token has unexpected characters; revoke it with revoke-token -id " + res.TokenID)
	}
	if _, err := fmt.Fprintf(out, "credentials %q {\n  token = %q\n}\n", *host, res.Token); err != nil {
		return fmt.Errorf("%w; revoke the token with revoke-token -id %s", err, res.TokenID)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("%w; revoke the token with revoke-token -id %s", err, res.TokenID)
	}
	out = nil
	fmt.Fprintf(stderr, "token %s expires at %s; written to %s (TF_CLI_CONFIG_FILE)\n",
		res.TokenID, res.ExpiresAt.UTC().Format(time.RFC3339), *tfrc)
	return nil
}

var (
	// cliHostname is what bootstrap -hostname accepts: the host part of
	// STATECAIRN_PUBLIC_URL, optionally with a port.
	cliHostname = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	// tokenChars are the characters of a token (auth: prefix and
	// base64url), which need no quoting in the configuration file.
	tokenChars = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// runServe serves the API until ctx is done. Logs are JSON lines on
// stderr.
func runServe(ctx context.Context, stderr io.Writer) error {
	cfg, err := server.FromEnv(os.Getenv)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	slog.SetDefault(logger)
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	return server.Run(ctx, cfg, ln, logger)
}
