// Package server runs the API server: it reads the configuration from the
// environment, connects to the database and serves HTTP until it is told
// to stop.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/api"
	"github.com/hirokimatsueda/statecairn/internal/auditexport"
	"github.com/hirokimatsueda/statecairn/internal/awsapi"
	"github.com/hirokimatsueda/statecairn/internal/configarchive"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/idtoken"
	"github.com/hirokimatsueda/statecairn/internal/kube"
	"github.com/hirokimatsueda/statecairn/internal/notify"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runnerapi"
	"github.com/hirokimatsueda/statecairn/internal/runs/kubeexec"
	"github.com/hirokimatsueda/statecairn/internal/stateadopt"
	"github.com/hirokimatsueda/statecairn/internal/staterollback"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/hirokimatsueda/statecairn/internal/ui"
	"github.com/hirokimatsueda/statecairn/internal/vcsrun"
	"github.com/hirokimatsueda/statecairn/internal/webhook"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Environment variables read by FromEnv. Secrets are read from the
// environment rather than flags so that they do not appear in process
// listings.
const (
	EnvDatabaseURL       = "STATECAIRN_DATABASE_URL"
	EnvListenAddr        = "STATECAIRN_LISTEN_ADDR"
	EnvTrustedProxyCIDRs = "STATECAIRN_TRUSTED_PROXY_CIDRS"
	EnvTLSCertFile       = "STATECAIRN_TLS_CERT_FILE"
	EnvTLSKeyFile        = "STATECAIRN_TLS_KEY_FILE"
	EnvPublicURL         = "STATECAIRN_PUBLIC_URL"
	// GitHub sign-in: all four or none. Allowed organizations are given as
	// login:id (comma-separated). The secrets are files (mounted
	// Kubernetes Secrets), not values.
	EnvGitHubClientID         = "STATECAIRN_GITHUB_CLIENT_ID"
	EnvGitHubClientSecretFile = "STATECAIRN_GITHUB_CLIENT_SECRET_FILE"
	EnvGitHubPrivateKeyFile   = "STATECAIRN_GITHUB_PRIVATE_KEY_FILE"
	EnvGitHubAllowedOrgs      = "STATECAIRN_GITHUB_ALLOWED_ORGS"
	// The file holding the GitHub App's webhook secret.
	// Unset, /webhooks/github is not served.
	EnvGitHubWebhookSecretFile = "STATECAIRN_GITHUB_WEBHOOK_SECRET_FILE"
	// The file of the GitHub Apps of projects: name -> client ID, private
	// key and webhook secret. Unset, no
	// project App is used.
	EnvGitHubProjectAppsFile = "STATECAIRN_GITHUB_PROJECT_APPS_FILE"
	// Runs created from GitHub events per repository and minute.
	// Unset takes 30; 0 disables the
	// limit.
	EnvGitHubRunCreatePerMinute = "STATECAIRN_GITHUB_RUN_CREATE_PER_MINUTE"
	// State storage: all three or none.
	// Credentials come only from EKS Pod Identity or, on k3s, web identity
	// (awsapi.NewCredentials).
	EnvAWSRegion     = "STATECAIRN_AWS_REGION"
	EnvStateBucket   = "STATECAIRN_STATE_BUCKET"
	EnvStateKMSKeyID = "STATECAIRN_STATE_KMS_KEY_ID"
	// The key run variables are sealed under (alias/statecairn-secrets, a
	// key or alias ARN). It needs the
	// State storage settings. Unset, runs with variables answer 503.
	EnvSecretsKMSKeyID = "STATECAIRN_SECRETS_KMS_KEY_ID"
	// The asymmetric key that signs the tokens runs exchange for Google
	// Cloud credentials (alias/statecairn-token).
	// It needs STATECAIRN_AWS_REGION and run execution. Unset, runs of
	// workspaces with Google Cloud settings fail.
	EnvTokenKMSKeyID = "STATECAIRN_TOKEN_KMS_KEY_ID"
	// The bucket the audit log is exported to (Object Lock in compliance
	// mode, with a default retention; T5). It needs STATECAIRN_AWS_REGION.
	EnvAuditBucket = "STATECAIRN_AUDIT_BUCKET"
	// The file of Slack incoming webhooks, a JSON object from a
	// destination's name to its URL.
	// It is a mounted Kubernetes Secret: the URLs contain secrets.
	// Unset, no notification is sent.
	EnvSlackWebhooksFile = "STATECAIRN_SLACK_WEBHOOKS_FILE"
	// Size limits of uploaded configuration archives, in bytes.
	// Unset takes the defaults
	// (64 MiB and 256 MiB). The compressed limit cannot exceed 64 MiB.
	EnvConfigMaxCompressed   = "STATECAIRN_CONFIG_MAX_COMPRESSED_BYTES"
	EnvConfigMaxUncompressed = "STATECAIRN_CONFIG_MAX_UNCOMPRESSED_BYTES"
	// Concurrency limits of runs:
	// plans and applies of runs that hold their workspace, and plans of
	// plan-only and save-plan runs. Unset takes 10 and 5.
	EnvMaxConcurrentRuns        = "STATECAIRN_MAX_CONCURRENT_RUNS"
	EnvMaxConcurrentSpeculative = "STATECAIRN_MAX_CONCURRENT_SPECULATIVE"
	// Creation rate limits per principal and minute.
	// Unset takes 30 and 60; 0
	// disables the limit.
	EnvRunCreatePerMinute           = "STATECAIRN_RUN_CREATE_PER_MINUTE"
	EnvConfigVersionCreatePerMinute = "STATECAIRN_CONFIG_VERSION_CREATE_PER_MINUTE"
	// How old a configuration version must be before it is archived and
	// its archive deleted, as a Go
	// duration of at least 1h. Unset takes 720h (30 days).
	EnvConfigVersionRetention = "STATECAIRN_CONFIG_VERSION_RETENTION"
	// How many of a workspace's newest configuration versions used by an
	// applied run are kept whatever their age. Unset
	// takes 10; 0 keeps none.
	EnvConfigVersionKeepApplied = "STATECAIRN_CONFIG_VERSION_KEEP_APPLIED"
	// Running phases as Kubernetes Jobs: the
	// image, the runner API's URL, certificate and key, and the CA
	// ConfigMap are all set or none. Unset, runs answer 503. The namespace
	// defaults to statecairn-runners and the listener to :8443.
	EnvRunnerNamespace      = "STATECAIRN_RUNNER_NAMESPACE"
	EnvRunnerImage          = "STATECAIRN_RUNNER_IMAGE"
	EnvRunnerAPIURL         = "STATECAIRN_RUNNER_API_URL"
	EnvRunnerAPIListenAddr  = "STATECAIRN_RUNNER_API_LISTEN_ADDR"
	EnvRunnerAPITLSCertFile = "STATECAIRN_RUNNER_API_TLS_CERT_FILE"
	EnvRunnerAPITLSKeyFile  = "STATECAIRN_RUNNER_API_TLS_KEY_FILE"
	EnvRunnerCAConfigMap    = "STATECAIRN_RUNNER_CA_CONFIGMAP"
	// On k3s: the runner roles' ARN up to the
	// ServiceAccount's name, which gives runner Pods AWS credentials by web
	// identity instead of EKS Pod Identity; and "true" to run
	// the phases on one node, without node pools.
	EnvRunnerRoleARNPrefix = "STATECAIRN_RUNNER_ROLE_ARN_PREFIX"
	EnvRunnerSingleNode    = "STATECAIRN_RUNNER_SINGLE_NODE"
)

// maxConcurrentSetting bounds the concurrency settings.
const maxConcurrentSetting = 1000

// maxUncompressedSetting bounds EnvConfigMaxUncompressed (4 GiB), so that
// a typo cannot lift the bound altogether.
const maxUncompressedSetting = 4 << 30

// Timeouts of the HTTP server. ReadHeaderTimeout bounds slow clients that
// hold connections open. The read and write timeouts bound whole requests;
// they will be revisited for state uploads and log streaming (phases 2
// and 3).
const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 2 * time.Minute
	writeTimeout      = 2 * time.Minute
	idleTimeout       = 2 * time.Minute
	maxHeaderBytes    = 64 << 10
	shutdownTimeout   = 30 * time.Second
)

// Config is the server's configuration.
type Config struct {
	DatabaseURL    string
	ListenAddr     string
	TrustedProxies []netip.Prefix
	// TLS is used when both files are set; otherwise the server speaks
	// plain HTTP and expects TLS to end at the load balancer.
	TLSCertFile, TLSKeyFile string
	// PublicURL is the URL users open (https://…). The UI accepts
	// state-changing requests only from its origin.
	PublicURL string

	// GitHub sign-in; empty ClientID disables it.
	GitHubClientID, GitHubClientSecretFile, GitHubPrivateKeyFile string
	GitHubAllowedOrgs                                            []githubapp.Org
	// GitHubWebhookSecretFile enables the webhook receiver. It needs the
	// GitHub App, state storage and run execution.
	GitHubWebhookSecretFile string
	// GitHubProjectAppsFile adds the GitHub Apps of projects; it needs the
	// webhook receiver.
	GitHubProjectAppsFile string
	// GitHubRunsPerMinute limits runs from GitHub per repository and
	// minute: 0 takes the default, -1 disables the limit.
	GitHubRunsPerMinute int

	// State storage; empty Region disables it, and the State endpoints
	// answer 503.
	AWSRegion, StateBucket, StateKMSKeyID string

	// SecretsKMSKeyID is the key of run variables; empty disables them.
	SecretsKMSKeyID string

	// TokenKMSKeyID signs Google Cloud tokens; empty disables them.
	TokenKMSKeyID string

	// AuditBucket enables the audit log export; empty disables it.
	AuditBucket string

	// SlackWebhooksFile enables notifications; empty disables them.
	SlackWebhooksFile string

	// ConfigMaxCompressed and ConfigMaxUncompressed bound configuration
	// archives; zero takes the defaults.
	ConfigMaxCompressed, ConfigMaxUncompressed int64

	// MaxConcurrentRuns and MaxConcurrentSpeculative limit the phases run
	// at once; zero takes the defaults. They take effect with the
	// Kubernetes executor; without it the server runs no phases and refuses
	// to create runs.
	MaxConcurrentRuns, MaxConcurrentSpeculative int

	// CreateLimits bound creations per principal and minute: zero takes
	// the defaults, negative disables a limit.
	CreateLimits api.CreateLimits

	// ConfigRetention is how old a configuration version must be before it
	// is archived; zero takes the default.
	ConfigRetention time.Duration
	// KeepApplied is how many applied configuration versions are kept per
	// workspace: zero takes the default, negative keeps none.
	KeepApplied int

	// Runner is how phases run as Kubernetes Jobs; a zero Image disables it.
	Runner kubeexec.Config
	// The runner API's listener (TLS only).
	RunnerAPIListenAddr, RunnerAPITLSCertFile, RunnerAPITLSKeyFile string
}

// FromEnv reads the configuration with getenv (os.Getenv in production).
// Errors name the variable but never its value.
func FromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		DatabaseURL:             getenv(EnvDatabaseURL),
		ListenAddr:              getenv(EnvListenAddr),
		TLSCertFile:             getenv(EnvTLSCertFile),
		TLSKeyFile:              getenv(EnvTLSKeyFile),
		PublicURL:               getenv(EnvPublicURL),
		GitHubClientID:          getenv(EnvGitHubClientID),
		GitHubClientSecretFile:  getenv(EnvGitHubClientSecretFile),
		GitHubPrivateKeyFile:    getenv(EnvGitHubPrivateKeyFile),
		GitHubWebhookSecretFile: getenv(EnvGitHubWebhookSecretFile),
		GitHubProjectAppsFile:   getenv(EnvGitHubProjectAppsFile),
		AWSRegion:               getenv(EnvAWSRegion),
		StateBucket:             getenv(EnvStateBucket),
		StateKMSKeyID:           getenv(EnvStateKMSKeyID),
		SecretsKMSKeyID:         getenv(EnvSecretsKMSKeyID),
		TokenKMSKeyID:           getenv(EnvTokenKMSKeyID),
		AuditBucket:             getenv(EnvAuditBucket),
		SlackWebhooksFile:       getenv(EnvSlackWebhooksFile),
	}
	if n := countSet(c.AWSRegion, c.StateBucket, c.StateKMSKeyID); n != 0 && n != 3 {
		return c, fmt.Errorf("set all of %s, %s and %s, or none", EnvAWSRegion, EnvStateBucket, EnvStateKMSKeyID)
	}
	if c.SecretsKMSKeyID != "" && c.AWSRegion == "" {
		return c, fmt.Errorf("%s needs %s, %s and %s", EnvSecretsKMSKeyID, EnvAWSRegion, EnvStateBucket, EnvStateKMSKeyID)
	}
	if c.TokenKMSKeyID != "" && c.AWSRegion == "" {
		return c, fmt.Errorf("%s needs %s", EnvTokenKMSKeyID, EnvAWSRegion)
	}
	if c.AuditBucket != "" && c.AWSRegion == "" {
		return c, fmt.Errorf("%s needs %s", EnvAuditBucket, EnvAWSRegion)
	}
	if c.DatabaseURL == "" {
		return c, fmt.Errorf("%s is not set", EnvDatabaseURL)
	}
	if c.ListenAddr == "" {
		c.ListenAddr = ":8080"
	}
	for _, v := range strings.Split(getenv(EnvTrustedProxyCIDRs), ",") {
		if v = strings.TrimSpace(v); v == "" {
			continue
		}
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return c, fmt.Errorf("%s: %q is not an address range such as 10.0.0.0/16", EnvTrustedProxyCIDRs, v)
		}
		if p.Bits() == 0 {
			// 0.0.0.0/0 would let any client set its own address.
			return c, fmt.Errorf("%s: %q trusts every address", EnvTrustedProxyCIDRs, v)
		}
		c.TrustedProxies = append(c.TrustedProxies, p.Masked())
	}
	if c.PublicURL == "" {
		return c, fmt.Errorf("%s is not set; give the URL users open, such as https://statecairn.example.com", EnvPublicURL)
	}
	if _, _, err := ui.ParseOrigin(c.PublicURL); err != nil {
		return c, fmt.Errorf("%s: %w", EnvPublicURL, err)
	}
	for _, o := range strings.Split(getenv(EnvGitHubAllowedOrgs), ",") {
		if o = strings.TrimSpace(o); o != "" {
			org, err := githubapp.ParseOrg(o)
			if err != nil {
				return c, fmt.Errorf("%s: %w", EnvGitHubAllowedOrgs, err)
			}
			c.GitHubAllowedOrgs = append(c.GitHubAllowedOrgs, org)
		}
	}
	set := 0
	for _, v := range []bool{c.GitHubClientID != "", c.GitHubClientSecretFile != "", c.GitHubPrivateKeyFile != "", len(c.GitHubAllowedOrgs) > 0} {
		if v {
			set++
		}
	}
	if set != 0 && set != 4 {
		return c, fmt.Errorf("set all of %s, %s, %s and %s, or none", EnvGitHubClientID, EnvGitHubClientSecretFile, EnvGitHubPrivateKeyFile, EnvGitHubAllowedOrgs)
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return c, fmt.Errorf("set both %s and %s, or neither", EnvTLSCertFile, EnvTLSKeyFile)
	}
	var err error
	if c.ConfigMaxCompressed, err = positiveSetting(getenv, EnvConfigMaxCompressed, statestore.MaxObject); err != nil {
		return c, err
	}
	if c.ConfigMaxUncompressed, err = positiveSetting(getenv, EnvConfigMaxUncompressed, maxUncompressedSetting); err != nil {
		return c, err
	}
	n, err := positiveSetting(getenv, EnvMaxConcurrentRuns, maxConcurrentSetting)
	if err != nil {
		return c, err
	}
	c.MaxConcurrentRuns = int(n)
	if n, err = positiveSetting(getenv, EnvMaxConcurrentSpeculative, maxConcurrentSetting); err != nil {
		return c, err
	}
	c.MaxConcurrentSpeculative = int(n)
	if c.CreateLimits.Runs, err = rateSetting(getenv, EnvRunCreatePerMinute); err != nil {
		return c, err
	}
	if c.CreateLimits.ConfigVersions, err = rateSetting(getenv, EnvConfigVersionCreatePerMinute); err != nil {
		return c, err
	}
	if v := strings.TrimSpace(getenv(EnvConfigVersionRetention)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Hour {
			return c, fmt.Errorf("%s must be a duration of at least 1h, such as 720h", EnvConfigVersionRetention)
		}
		c.ConfigRetention = d
	}
	if c.KeepApplied, err = zeroOrPositiveSetting(getenv, EnvConfigVersionKeepApplied, maxKeepApplied); err != nil {
		return c, err
	}
	if err := runnerFromEnv(getenv, &c); err != nil {
		return c, err
	}
	if c.GitHubRunsPerMinute, err = rateSetting(getenv, EnvGitHubRunCreatePerMinute); err != nil {
		return c, err
	}
	// Events are processed with the App's installation tokens into stored
	// configurations and runs.
	if c.GitHubWebhookSecretFile != "" && (c.GitHubClientID == "" || c.Runner.Image == "") {
		return c, fmt.Errorf("%s needs the GitHub App settings (%s and the others) and the runner settings (%s and the others)",
			EnvGitHubWebhookSecretFile, EnvGitHubClientID, EnvRunnerImage)
	}
	if c.GitHubProjectAppsFile != "" && c.GitHubWebhookSecretFile == "" {
		return c, fmt.Errorf("%s needs the webhook receiver (%s)", EnvGitHubProjectAppsFile, EnvGitHubWebhookSecretFile)
	}
	return c, nil
}

// positiveSetting reads a positive whole number no greater than limit (a
// byte count or a number of runs); unset is 0.
func positiveSetting(getenv func(string) string, name string, limit int64) (int64, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 || n > limit {
		return 0, fmt.Errorf("%s must be a whole number from 1 to %d", name, limit)
	}
	return n, nil
}

// maxRateSetting bounds the creation rate settings.
const maxRateSetting = 10000

// rateSetting reads a creation rate limit: unset is 0 (the default), "0"
// is -1 (no limit), otherwise a whole number up to maxRateSetting.
func rateSetting(getenv func(string) string, name string) (int, error) {
	if strings.TrimSpace(getenv(name)) == "0" {
		return -1, nil
	}
	n, err := positiveSetting(getenv, name, maxRateSetting)
	if err != nil {
		return 0, fmt.Errorf("%s must be a whole number from 0 (no limit) to %d", name, maxRateSetting)
	}
	return int(n), nil
}

// maxKeepApplied bounds EnvConfigVersionKeepApplied.
const maxKeepApplied = 1000

// zeroOrPositiveSetting reads a count where 0 means none: unset is 0
// (the default), "0" is -1, otherwise a whole number up to limit.
func zeroOrPositiveSetting(getenv func(string) string, name string, limit int64) (int, error) {
	if strings.TrimSpace(getenv(name)) == "0" {
		return -1, nil
	}
	n, err := positiveSetting(getenv, name, limit)
	if err != nil {
		return 0, fmt.Errorf("%s must be a whole number from 0 (none) to %d", name, limit)
	}
	return int(n), nil
}

// minPoolConns is the least size of the connection pool. The reconciler,
// the notifier, the check run syncer, the drift checks and the processing
// of a push each keep one connection for their session-level advisory lock
// while they work through the pool. A pool no larger than their number
// (pgx's default is the greater of 4 and the CPUs) can be used up by the
// locks alone: each holder then waits for a connection forever, and since
// the locks stay taken, no other process does the work either. The rest
// is for requests.
const minPoolConns = 16

// poolConfig is the configuration of the connection pool for url, with at
// least minPoolConns connections even if url asks for fewer.
func poolConfig(url string) (*pgxpool.Config, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		// pgx's message may quote the connection string, password included.
		return nil, fmt.Errorf("%s is not a valid connection string", EnvDatabaseURL)
	}
	cfg.MaxConns = max(cfg.MaxConns, minPoolConns)
	return cfg, nil
}

// Run connects to the database and serves on ln until ctx is done, then
// waits up to 30 seconds for requests in progress. The database user
// needs only the privileges of the application role.
func Run(ctx context.Context, c Config, ln net.Listener, logger *slog.Logger) error {
	poolCfg, err := poolConfig(c.DatabaseURL)
	if err != nil {
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return fmt.Errorf("connect to the database: %w", err)
	}
	defer pool.Close()

	states, secrets, err := stateStore(c)
	if err != nil {
		return err
	}
	uiOpts := ui.Options{PublicURL: c.PublicURL, Secrets: secrets}
	if c.GitHubClientID != "" {
		if uiOpts.GitHub, err = gitHubLogin(c); err != nil {
			return err
		}
		stale, err := ui.StaleTeamLinks(ctx, pool, c.GitHubAllowedOrgs)
		if err != nil {
			return err
		}
		if len(stale) > 0 {
			logger.Warn("teams name a GitHub team but are not synchronized; link them with statecairn-api link-team or unlink them",
				"teams", stale)
		}
	}
	// The UI confirms, discards and approves runs through the queue,
	// so the queue comes first.
	runner, err := newRunnerExecution(ctx, c, pool, states, secrets, logger)
	if err != nil {
		return err
	}
	uiOpts.Queue = runner.queueOrNil()
	uiOpts.RunsPerMinute = c.CreateLimits.Runs
	// Project Apps link workspaces from the UI and receive their own
	// deliveries; they ride on the webhook.
	var apps *githubapp.ProjectApps
	if c.GitHubWebhookSecretFile != "" {
		if apps, err = projectApps(ctx, c, pool, logger); err != nil {
			return err
		}
		uiOpts.ProjectApps = repoFinders(apps)
	}
	uiHandler, err := ui.NewHandler(pool, uiOpts)
	if err != nil {
		return err
	}
	if states != nil && secrets == nil {
		logger.Warn("run variables are not configured; runs with variables answer 503", "variables", []string{EnvSecretsKMSKeyID})
	}
	if states == nil {
		logger.Warn("state storage is not configured; the State endpoints answer 503",
			"variables", []string{EnvAWSRegion, EnvStateBucket, EnvStateKMSKeyID})
	} else {
		// Rollbacks requested with statecairn-api rollback-state.
		// Without state storage the
		// requests expire.
		go (&staterollback.Worker{DB: pool, Store: states, Logger: logger}).Run(ctx)
		// Versions adopted with statecairn-api adopt-state-versions after a
		// database restore.
		go (&stateadopt.Worker{DB: pool, Store: states, Logger: logger}).Run(ctx)
	}
	if c.AuditBucket == "" {
		logger.Warn("the audit log is not exported; set " + EnvAuditBucket)
	} else {
		exporter, err := auditExporter(c, pool, logger)
		if err != nil {
			return err
		}
		go exporter.Run(ctx)
	}
	// Notifications. The notifier runs without
	// the file too, marking runs as decided, so that configuring it later
	// does not send their past.
	notifier := &notify.Notifier{DB: pool, Client: notify.NewClient(), PublicURL: c.PublicURL, Logger: logger}
	if c.SlackWebhooksFile == "" {
		logger.Warn("notifications are not configured; set " + EnvSlackWebhooksFile)
	} else {
		if notifier.Destinations, err = notify.LoadDestinations(c.SlackWebhooksFile); err != nil {
			return fmt.Errorf("%s: %w", EnvSlackWebhooksFile, err)
		}
		logger.Info("notification destinations", "names", notifier.Destinations.Names())
	}
	go notifier.Run(ctx)
	if runner == nil {
		logger.Warn("running phases is not configured; creating runs answers 503", "variables", []string{EnvRunnerImage, EnvRunnerAPIURL, EnvRunnerCAConfigMap})
	}
	hook, err := githubWebhook(ctx, c, pool, states, runner.queueOrNil(), apps, logger)
	if err != nil {
		return err
	}
	handler := api.NewHandler(pool, api.Options{
		PublicURL:      c.PublicURL,
		States:         states,
		Secrets:        secrets,
		Queue:          runner.queueOrNil(),
		UI:             uiHandler,
		Webhook:        hook,
		TrustedProxies: c.TrustedProxies,
		ArchiveLimits:  configarchive.Limits{MaxCompressed: c.ConfigMaxCompressed, MaxUncompressed: c.ConfigMaxUncompressed},
		CreateLimits:   c.CreateLimits,
		Notifications:  notifier.Destinations != nil,
		Logger:         logger,
		Ready: func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			return pool.Ping(ctx)
		},
	})
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	if c.TLSCertFile != "" {
		cert, err := tls.LoadX509KeyPair(c.TLSCertFile, c.TLSKeyFile)
		if err != nil {
			return fmt.Errorf("load TLS certificate: %w", err)
		}
		srv.TLSConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		ln = tls.NewListener(ln, srv.TLSConfig)
	}

	errc := make(chan error, 2)
	servers := []*http.Server{srv}
	go func() { errc <- srv.Serve(ln) }()
	logger.Info("serving", "addr", ln.Addr().String(), "tls", c.TLSCertFile != "")
	queueDone := make(chan struct{})
	if runner != nil {
		servers = append(servers, runner.srv)
		go func() { errc <- runner.srv.Serve(runner.ln) }()
		go func() {
			defer close(queueDone)
			runner.queue.Run(ctx)
		}()
		logger.Info("serving the runner API", "addr", runner.ln.Addr().String(), "namespace", c.Runner.Namespace)
	} else {
		close(queueDone)
	}

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	logger.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	for _, s := range servers {
		if err := s.Shutdown(sctx); err != nil {
			return err
		}
	}
	for range servers {
		if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	<-queueDone
	return nil
}

// runnerExecution is what running phases as Kubernetes Jobs needs: the
// queue with the Kubernetes executor, and the runner API on its own TLS
// listener.
type runnerExecution struct {
	queue *queue.Queue
	srv   *http.Server
	ln    net.Listener
}

func (r *runnerExecution) queueOrNil() *queue.Queue {
	if r == nil {
		return nil
	}
	return r.queue
}

// Timeouts of the runner API, whose requests carry States and plan files
// of up to 64 MiB.
const (
	runnerReadTimeout  = 10 * time.Minute
	runnerWriteTimeout = 10 * time.Minute
)

// newRunnerExecution builds the runner execution, or returns nil when it
// is not configured.
func newRunnerExecution(ctx context.Context, c Config, pool *pgxpool.Pool, states *statestore.Store, secrets *envelope.Envelope, logger *slog.Logger) (*runnerExecution, error) {
	if c.Runner.Image == "" {
		return nil, nil
	}
	k, err := kube.InCluster(os.Getenv)
	if err != nil {
		return nil, err
	}
	exec, err := kubeexec.New(pool, k, c.Runner)
	if err != nil {
		return nil, err
	}
	q, err := queue.New(pool, queue.Config{
		Executor:         exec,
		MaxRuns:          c.MaxConcurrentRuns,
		MaxSpeculative:   c.MaxConcurrentSpeculative,
		HeartbeatTimeout: 2 * time.Minute,
		Artifacts:        states,
		ConfigRetention:  c.ConfigRetention,
		KeepApplied:      c.KeepApplied,
		Logger:           logger,
	})
	if err != nil {
		return nil, err
	}
	// The App gives runners the tokens of private module repositories;
	// without it they get none.
	var moduleTokens runnerapi.ModuleTokens
	if c.GitHubClientID != "" && c.GitHubPrivateKeyFile != "" {
		key, err := os.ReadFile(c.GitHubPrivateKeyFile)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", EnvGitHubPrivateKeyFile, err)
		}
		app, err := githubapp.New(githubapp.Config{ClientID: c.GitHubClientID, PrivateKeyPEM: key})
		if err != nil {
			return nil, err
		}
		moduleTokens = app
	}
	var tokens runnerapi.Tokens
	if c.TokenKMSKeyID != "" {
		if tokens, err = tokenIssuer(ctx, c); err != nil {
			return nil, fmt.Errorf("%s: %w", EnvTokenKMSKeyID, err)
		}
	}
	h, err := runnerapi.NewHandler(pool, runnerapi.Options{
		Auth:         &runnerapi.TokenReviewAuth{Kube: k, Namespace: c.Runner.Namespace, JobName: queue.JobName},
		Queue:        q,
		States:       states,
		Secrets:      secrets,
		ModuleTokens: moduleTokens,
		Tokens:       tokens,
		Logger:       logger,
	})
	if err != nil {
		return nil, err
	}
	certs, err := newCertReloader(c.RunnerAPITLSCertFile, c.RunnerAPITLSKeyFile, logger)
	if err != nil {
		return nil, fmt.Errorf("load the runner API certificate: %w", err)
	}
	tlsConfig := &tls.Config{GetCertificate: certs.GetCertificate, MinVersion: tls.VersionTLS12}
	ln, err := net.Listen("tcp", c.RunnerAPIListenAddr)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvRunnerAPIListenAddr, err)
	}
	return &runnerExecution{queue: q, ln: tls.NewListener(ln, tlsConfig), srv: &http.Server{
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       runnerReadTimeout,
		WriteTimeout:      runnerWriteTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}}, nil
}

// tokenIssuer signs Google Cloud tokens with the KMS key, for the public
// URL as the issuer. It reads the public key once,
// so that a key that is not an RSA signing key stops the server here, and
// the kid and the check of each signature use it.
func tokenIssuer(ctx context.Context, c Config) (*idtoken.Issuer, error) {
	creds, err := awsapi.NewCredentials(os.Getenv, c.AWSRegion, nil)
	if err != nil {
		return nil, err
	}
	kms, err := awsapi.NewKMS(awsapi.KMSConfig{Region: c.AWSRegion, Credentials: creds})
	if err != nil {
		return nil, err
	}
	der, err := kms.RSASigningPublicKey(ctx, c.TokenKMSKeyID)
	if err != nil {
		return nil, err
	}
	pub, err := idtoken.ParsePublicKey(der)
	if err != nil {
		return nil, err
	}
	keyID := c.TokenKMSKeyID
	return idtoken.NewIssuer(strings.TrimSuffix(c.PublicURL, "/"), pub, func(ctx context.Context, digest []byte) ([]byte, error) {
		return kms.SignRS256(ctx, keyID, digest)
	})
}

func countSet(values ...string) int {
	n := 0
	for _, v := range values {
		if v != "" {
			n++
		}
	}
	return n
}

// auditExporter builds the audit log export to the audit bucket, with
// credentials from EKS Pod Identity or web identity. The API's role needs
// only s3:PutObject and s3:GetBucketObjectLockConfiguration there.
func auditExporter(c Config, pool *pgxpool.Pool, logger *slog.Logger) (*auditexport.Exporter, error) {
	creds, err := awsapi.NewCredentials(os.Getenv, c.AWSRegion, nil)
	if err != nil {
		return nil, err
	}
	bucket, err := awsapi.NewS3(awsapi.S3Config{Region: c.AWSRegion, Bucket: c.AuditBucket, Credentials: creds})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvAuditBucket, err)
	}
	return auditexport.New(pool, bucket, logger), nil
}

// stateStore builds the State storage from S3 and KMS with credentials from
// EKS Pod Identity or web identity, and the envelope of run variables under
// the secrets key; each is nil when it is not configured.
func stateStore(c Config) (*statestore.Store, *envelope.Envelope, error) {
	if c.AWSRegion == "" {
		return nil, nil, nil
	}
	creds, err := awsapi.NewCredentials(os.Getenv, c.AWSRegion, nil)
	if err != nil {
		return nil, nil, err
	}
	s3, err := awsapi.NewS3(awsapi.S3Config{Region: c.AWSRegion, Bucket: c.StateBucket, Credentials: creds})
	if err != nil {
		return nil, nil, fmt.Errorf("%s / %s: %w", EnvAWSRegion, EnvStateBucket, err)
	}
	kms, err := awsapi.NewKMS(awsapi.KMSConfig{Region: c.AWSRegion, Credentials: creds})
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", EnvAWSRegion, err)
	}
	env, err := envelope.New(kms, c.StateKMSKeyID)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", EnvStateKMSKeyID, err)
	}
	store, err := statestore.New(s3, env)
	if err != nil {
		return nil, nil, err
	}
	var secrets *envelope.Envelope
	if c.SecretsKMSKeyID != "" {
		if secrets, err = envelope.New(kms, c.SecretsKMSKeyID); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", EnvSecretsKMSKeyID, err)
		}
	}
	return store, secrets, nil
}

// githubWebhook reads the webhook secret and starts the worker that turns
// queued events into runs, and the check run syncer; nil without the
// setting.
func githubWebhook(ctx context.Context, c Config, pool *pgxpool.Pool, states *statestore.Store, q *queue.Queue, apps *githubapp.ProjectApps, logger *slog.Logger) (http.Handler, error) {
	if c.GitHubWebhookSecretFile == "" {
		return nil, nil
	}
	b, err := os.ReadFile(c.GitHubWebhookSecretFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", EnvGitHubWebhookSecretFile, err)
	}
	secret := []byte(strings.TrimSpace(string(b)))
	if len(secret) == 0 {
		return nil, fmt.Errorf("%s is empty", EnvGitHubWebhookSecretFile)
	}
	if states == nil || q == nil {
		return nil, fmt.Errorf("%s needs state storage and run execution", EnvGitHubWebhookSecretFile)
	}
	key, err := os.ReadFile(c.GitHubPrivateKeyFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", EnvGitHubPrivateKeyFile, err)
	}
	app, err := githubapp.New(githubapp.Config{ClientID: c.GitHubClientID, PrivateKeyPEM: key})
	if err != nil {
		return nil, err
	}
	registry, err := githubapp.NewRegistry(app, apps, vcsrun.InstallationApps(pool))
	if err != nil {
		return nil, err
	}
	perMinute := c.GitHubRunsPerMinute
	switch perMinute {
	case 0:
		perMinute = vcsrun.DefaultRunsPerMinute
	case -1:
		perMinute = 0
	}
	p := &vcsrun.Processor{DB: pool, GitHub: registry, States: states, Queue: q, PublicURL: c.PublicURL, Logger: logger, RunsPerMinute: perMinute,
		Limits: api.ArchiveLimits(configarchive.Limits{MaxCompressed: c.ConfigMaxCompressed, MaxUncompressed: c.ConfigMaxUncompressed})}
	w := &webhook.Worker{DB: pool, Logger: logger, Process: p.Process}
	go w.Run(ctx)
	go p.RunSync(ctx)
	go p.RunDriftChecks(ctx)
	return &webhook.Handler{DB: pool, Secret: secret, Apps: webhookSecrets(apps), Logger: logger}, nil
}

// repoFinders gives the UI the project Apps to look repositories up with,
// by name; nil without project Apps.
func repoFinders(apps *githubapp.ProjectApps) func(string) (ui.RepoFinder, bool) {
	if apps == nil {
		return nil
	}
	return func(name string) (ui.RepoFinder, bool) {
		p, ok := apps.Lookup(name)
		if !ok {
			return nil, false
		}
		return p.App(), true
	}
}

// webhookSecrets gives the webhook receiver the project Apps' secrets by
// name; nil without project Apps.
func webhookSecrets(apps *githubapp.ProjectApps) func(string) ([]byte, bool) {
	if apps == nil {
		return nil
	}
	return func(name string) ([]byte, bool) {
		p, ok := apps.Lookup(name)
		if !ok {
			return nil, false
		}
		return p.WebhookSecret(), true
	}
}

// projectApps reads the project Apps file, if there is one.
// An App may not share the main App's client
// ID, which would let one webhook secret speak for both. Apps that the
// database names but the file lacks are logged: their links make no runs
// until the file has them again.
func projectApps(ctx context.Context, c Config, pool *pgxpool.Pool, logger *slog.Logger) (*githubapp.ProjectApps, error) {
	var apps *githubapp.ProjectApps
	if c.GitHubProjectAppsFile != "" {
		var err error
		if apps, err = githubapp.LoadProjectApps(c.GitHubProjectAppsFile, githubapp.Config{}); err != nil {
			return nil, fmt.Errorf("%s: %w", EnvGitHubProjectAppsFile, err)
		}
		if apps.HasClientID(c.GitHubClientID) {
			return nil, fmt.Errorf("%s: a project App has the client ID of %s", EnvGitHubProjectAppsFile, EnvGitHubClientID)
		}
		logger.Info("project GitHub Apps", "apps", apps.Names())
	}
	rows, err := pool.Query(ctx, `SELECT app FROM project_github_apps UNION SELECT app FROM github_installations WHERE app IS NOT NULL ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	named, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, n := range named {
		if _, ok := apps.Lookup(n); !ok {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		logger.Warn("project GitHub Apps are named in the database but not in "+EnvGitHubProjectAppsFile+"; their links make no runs", "apps", missing)
	}
	return apps, nil
}

// gitHubLogin reads the App's secrets from their files.
func gitHubLogin(c Config) (*ui.GitHubLogin, error) {
	secret, err := os.ReadFile(c.GitHubClientSecretFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", EnvGitHubClientSecretFile, err)
	}
	key, err := os.ReadFile(c.GitHubPrivateKeyFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", EnvGitHubPrivateKeyFile, err)
	}
	oauth, err := githubapp.NewOAuth(githubapp.OAuthConfig{ClientID: c.GitHubClientID, ClientSecret: strings.TrimSpace(string(secret))})
	if err != nil {
		return nil, err
	}
	app, err := githubapp.New(githubapp.Config{ClientID: c.GitHubClientID, PrivateKeyPEM: key})
	if err != nil {
		return nil, err
	}
	return &ui.GitHubLogin{OAuth: oauth, App: app, AllowedOrgs: c.GitHubAllowedOrgs}, nil
}

// runnerFromEnv reads the Kubernetes executor's settings: all or none.
func runnerFromEnv(getenv func(string) string, c *Config) error {
	c.Runner = kubeexec.Config{
		Namespace:   getenv(EnvRunnerNamespace),
		Image:       getenv(EnvRunnerImage),
		APIURL:      getenv(EnvRunnerAPIURL),
		CAConfigMap: getenv(EnvRunnerCAConfigMap),
		// Checked with the rest in Check.
		RoleARNPrefix: getenv(EnvRunnerRoleARNPrefix),
	}
	switch v := getenv(EnvRunnerSingleNode); v {
	case "", "false":
	case "true":
		c.Runner.SingleNode = true
	default:
		return fmt.Errorf("%s must be true or false", EnvRunnerSingleNode)
	}
	c.RunnerAPIListenAddr = getenv(EnvRunnerAPIListenAddr)
	c.RunnerAPITLSCertFile, c.RunnerAPITLSKeyFile = getenv(EnvRunnerAPITLSCertFile), getenv(EnvRunnerAPITLSKeyFile)
	n := countSet(c.Runner.Image, c.Runner.APIURL, c.Runner.CAConfigMap, c.RunnerAPITLSCertFile, c.RunnerAPITLSKeyFile)
	if n == 0 {
		if c.Runner.Namespace != "" || c.RunnerAPIListenAddr != "" || c.Runner.RoleARNPrefix != "" || c.Runner.SingleNode {
			return fmt.Errorf("%s, %s, %s and %s need the other runner settings", EnvRunnerNamespace, EnvRunnerAPIListenAddr, EnvRunnerRoleARNPrefix, EnvRunnerSingleNode)
		}
		return nil
	}
	if n != 5 {
		return fmt.Errorf("set all of %s, %s, %s, %s and %s, or none", EnvRunnerImage, EnvRunnerAPIURL, EnvRunnerCAConfigMap, EnvRunnerAPITLSCertFile, EnvRunnerAPITLSKeyFile)
	}
	if c.AWSRegion == "" {
		return fmt.Errorf("running phases needs the state storage settings (%s and the others)", EnvAWSRegion)
	}
	if c.Runner.Namespace == "" {
		c.Runner.Namespace = "statecairn-runners"
	}
	if c.RunnerAPIListenAddr == "" {
		c.RunnerAPIListenAddr = ":8443"
	}
	return c.Runner.Check()
}
