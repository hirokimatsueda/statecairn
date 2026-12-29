// Package api implements the HTTP API served to the Terraform CLI.
//
// Only the endpoints recorded in docs/reference/compat-matrix.md are implemented.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/capability"
	"github.com/hirokimatsueda/statecairn/internal/configarchive"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/hirokimatsueda/statecairn/internal/webhook"
)

// APIVersion is sent in the TFP-API-Version header of the ping response.
// Terraform 1.17 rejects the server when the value is missing or lower
// than 2.5 (docs/reference/compat-matrix.md §1). Higher values enable
// optional CLI behavior, so raise it only together with the feature.
const APIVersion = "2.5"

// discoveryDocument advertises only tfe.v2, the sole key the cloud block
// reads (docs/reference/compat-matrix.md D-1). login.v1 is not advertised,
// so terraform login falls back to the manual token flow.
const discoveryDocument = `{"tfe.v2":"/api/v2/"}` + "\n"

// maxRequestBody limits JSON:API request documents.
const maxRequestBody = 64 << 10

// Options configure the API.
type Options struct {
	// TrustedProxies are the address ranges of the proxies in front of the
	// server (such as the load balancer's subnets), which append the client
	// address to X-Forwarded-For. Empty trusts none.
	TrustedProxies []netip.Prefix

	// Logger receives one line per request. nil discards them.
	Logger *slog.Logger

	// UI, when set, is served at /app/ (internal/ui), with the same request
	// log and request IDs as the API.
	UI http.Handler

	// Webhook receives GitHub's deliveries at webhook.Path and
	// webhook.AppsPattern; nil leaves the paths unserved (404).
	Webhook http.Handler

	// Ready reports whether the server can serve, for /readyz; it should
	// check the database. nil means always ready.
	Ready func(context.Context) error

	// PublicURL is the server's URL as the CLI reaches it, without a
	// trailing slash. Capability URLs (uploads and downloads) start with
	// it.
	PublicURL string

	// States keeps State bodies. nil means state storage is not
	// configured: the State endpoints answer 503 and nothing is stored
	// anywhere else.
	States *statestore.Store

	// Secrets seals run variables under the secrets key
	// (alias/statecairn-secrets). nil means it is not
	// configured: a run with variables answers 503.
	Secrets *envelope.Envelope

	// ArchiveLimits bound uploaded configuration archives.
	// Zero fields take the defaults
	// of configarchive.DefaultLimits; MaxCompressed is capped at
	// statestore.MaxObject.
	ArchiveLimits configarchive.Limits

	// CreateLimits bounds the runs and configuration versions each
	// principal creates per minute.
	CreateLimits CreateLimits

	// Queue moves runs through their phases with an executor. nil means
	// run execution is not configured: creating a run answers 503 instead
	// of leaving it queued for ever.
	Queue *queue.Queue

	// Notifications says whether the Slack destinations file is
	// configured. Without it, deleting a workspace queues no
	// notification, as the notifier queues none for runs.
	Notifications bool

	// bodyBudget overrides defaultBodyBudget; tests only.
	bodyBudget int64
}

type server struct {
	db             db.Querier
	trustedProxies []netip.Prefix
	logger         *slog.Logger
	publicURL      string
	states         *statestore.Store
	secrets        *envelope.Envelope
	bodies         *byteBudget
	archiveLimits  configarchive.Limits
	createLimits   CreateLimits
	queue          *queue.Queue
	notifications  bool
}

// ArchiveLimits fills zero fields of l with the defaults, as the API does
// for uploads; GitHub's archives are bound the same way.
func ArchiveLimits(l configarchive.Limits) configarchive.Limits { return archiveLimits(l) }

// archiveLimits fills zero fields of l with the defaults.
func archiveLimits(l configarchive.Limits) configarchive.Limits {
	d := configarchive.DefaultLimits()
	if l.MaxCompressed <= 0 || l.MaxCompressed > statestore.MaxObject {
		l.MaxCompressed = min(d.MaxCompressed, statestore.MaxObject)
	}
	if l.MaxUncompressed <= 0 {
		l.MaxUncompressed = d.MaxUncompressed
	}
	if l.MaxEntries <= 0 {
		l.MaxEntries = d.MaxEntries
	}
	if l.MaxNameLen <= 0 {
		l.MaxNameLen = d.MaxNameLen
	}
	if l.MaxDepth <= 0 {
		l.MaxDepth = d.MaxDepth
	}
	return l
}

// NewHandler returns the handler for the CLI-facing API. q must be safe
// for concurrent use (a connection pool) and have the privileges of the
// application role.
func NewHandler(q db.Querier, opts Options) http.Handler {
	s := &server{db: q, trustedProxies: slices.Clone(opts.TrustedProxies), logger: opts.Logger,
		publicURL: strings.TrimSuffix(opts.PublicURL, "/"), states: opts.States, bodies: newByteBudget(defaultBodyBudget),
		archiveLimits: archiveLimits(opts.ArchiveLimits), createLimits: opts.CreateLimits.withDefaults(), queue: opts.Queue, secrets: opts.Secrets, notifications: opts.Notifications}
	if opts.bodyBudget > 0 {
		s.bodies = newByteBudget(opts.bodyBudget)
	}
	if s.logger == nil {
		s.logger = slog.New(slog.DiscardHandler)
	}

	// Every route under /api/v2/ except ping requires a bearer token.
	// Routes wrapped in s.changes are refused in maintenance mode; unlock,
	// discard and cancel stop things, so they are not.
	authed := http.NewServeMux()
	authed.HandleFunc("GET /api/v2/account/details", s.accountDetails)
	authed.HandleFunc("GET /api/v2/organizations", s.listOrganizations)
	authed.HandleFunc("GET /api/v2/organizations/{org}/entitlement-set", s.entitlementSet)
	authed.HandleFunc("GET /api/v2/organizations/{org}/projects", s.listProjects)
	authed.HandleFunc("POST /api/v2/organizations/{org}/projects", s.changes(s.createProject))
	authed.HandleFunc("GET /api/v2/organizations/{org}/workspaces", s.listWorkspaces)
	authed.HandleFunc("POST /api/v2/organizations/{org}/workspaces", s.changes(s.createWorkspace))
	authed.HandleFunc("GET /api/v2/organizations/{org}/workspaces/{name}", s.getWorkspace)
	authed.HandleFunc("DELETE /api/v2/organizations/{org}/workspaces/{name}", s.changes(s.deleteWorkspace(false)))
	authed.HandleFunc("POST /api/v2/organizations/{org}/workspaces/{name}/actions/safe-delete", s.changes(s.deleteWorkspace(true)))
	authed.HandleFunc("PATCH /api/v2/workspaces/{id}", s.changes(s.updateWorkspace))
	authed.HandleFunc("GET /api/v2/workspaces/{id}/tag-bindings", s.listTagBindings)
	authed.HandleFunc("PATCH /api/v2/workspaces/{id}/tag-bindings", s.changes(s.addTagBindings))
	authed.HandleFunc("POST /api/v2/workspaces/{id}/actions/lock", s.changes(s.lockWorkspace))
	authed.HandleFunc("POST /api/v2/workspaces/{id}/actions/unlock", s.unlockWorkspace)
	authed.HandleFunc("POST /api/v2/workspaces/{id}/actions/force-unlock", s.forceUnlockWorkspace)
	authed.HandleFunc("POST /api/v2/workspaces/{id}/state-versions", s.changes(s.createStateVersion))
	authed.HandleFunc("GET /api/v2/workspaces/{id}/current-state-version", s.currentStateVersion)
	authed.HandleFunc("GET /api/v2/state-versions/{id}", s.getStateVersion)
	authed.HandleFunc("GET /api/v2/workspaces/{id}/current-state-version-outputs", s.currentOutputs)
	authed.HandleFunc("GET /api/v2/state-version-outputs/{id}", s.getOutput)
	authed.HandleFunc("POST /api/v2/workspaces/{id}/vars", s.changes(s.createVariable))
	authed.HandleFunc("GET /api/v2/workspaces/{id}/vars", s.listVariables)
	authed.HandleFunc("GET /api/v2/workspaces/{id}/vars/{var_id}", s.getVariable)
	authed.HandleFunc("PATCH /api/v2/workspaces/{id}/vars/{var_id}", s.changes(s.updateVariable))
	authed.HandleFunc("DELETE /api/v2/workspaces/{id}/vars/{var_id}", s.changes(s.deleteVariable))
	authed.HandleFunc("POST /api/v2/workspaces/{id}/configuration-versions", s.changes(s.createConfigurationVersion))
	authed.HandleFunc("GET /api/v2/configuration-versions/{id}", s.getConfigurationVersion)
	authed.HandleFunc("POST /api/v2/runs", s.changes(s.createRun))
	authed.HandleFunc("GET /api/v2/runs/{id}", s.getRun)
	authed.HandleFunc("GET /api/v2/runs/{id}/run-events", s.listRunEvents)
	authed.HandleFunc("POST /api/v2/runs/{id}/actions/apply", s.changes(s.applyRun))
	authed.HandleFunc("POST /api/v2/runs/{id}/actions/discard", s.discardRun)
	authed.HandleFunc("POST /api/v2/runs/{id}/actions/cancel", s.cancelRun)
	authed.HandleFunc("GET /api/v2/workspaces/{id}/runs", s.listWorkspaceRuns)
	authed.HandleFunc("GET /api/v2/organizations/{org}/runs/queue", s.runQueue)
	authed.HandleFunc("GET /api/v2/plans/{id}", s.getPlan)
	authed.HandleFunc("GET /api/v2/applies/{id}", s.getApply)
	// Every other path or method answers with the same JSON:API 404, so
	// that responses do not reveal which routes exist.
	authed.HandleFunc("/", jsonapi.NotFound)

	mux := http.NewServeMux()
	// The CLI sends its token to discovery and ping too (docs/reference/compat-matrix.md
	// §1), but neither needs it.
	mux.HandleFunc("GET /.well-known/terraform.json", serveDiscovery)
	mux.HandleFunc("GET /api/v2/ping", servePing)
	mux.Handle("/api/v2/", auth.Middleware(q, authed))
	// Capability URLs (internal/capability). Uploads carry no Bearer token
	// (compat S-7); State downloads carry one and need it (S-5).
	mux.HandleFunc("PUT "+capability.PathPrefix+"{token}", s.uploadObject)
	// Log reads (R-11) carry no Bearer token; State downloads (S-5) need one
	// as well as the URL (getCapability).
	download := auth.Middleware(q, http.HandlerFunc(s.downloadState))
	mux.HandleFunc("GET "+capability.PathPrefix+"{token}", s.getCapability(download))
	if opts.UI != nil {
		mux.Handle("/app/", opts.UI)
	}
	// GitHub's deliveries carry no bearer token: the receiver checks their
	// signature.
	if opts.Webhook != nil {
		mux.Handle(webhook.Path, opts.Webhook)
		mux.Handle(webhook.AppsPattern, opts.Webhook)
	}

	// Probes for Kubernetes, outside the request log so that they do not
	// flood it.
	top := http.NewServeMux()
	top.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	top.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if opts.Ready != nil {
			if err := opts.Ready(r.Context()); err != nil {
				s.logger.ErrorContext(r.Context(), "not ready", "err", err)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	top.Handle("/", s.observe(mux))
	return top
}

func serveDiscovery(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(discoveryDocument))
}

// servePing answers the request the CLI client makes when it is
// initialized (docs/reference/compat-matrix.md D-2). TFP-AppName is deliberately
// not sent.
func servePing(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("TFP-API-Version", APIVersion)
	w.WriteHeader(http.StatusNoContent)
}

// fail writes err as a JSON:API error. Errors that are not *jsonapi.Error
// are logged here, because the response does not contain them.
func fail(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *jsonapi.Error
	if !errors.As(err, &apiErr) {
		// The route pattern rather than the path, which may later carry
		// capability tokens.
		slog.ErrorContext(r.Context(), "request failed", "route", r.Pattern, "err", err)
	}
	jsonapi.WriteError(w, err)
}

// principal returns the caller set by auth.Middleware.
func principal(r *http.Request) *auth.Principal {
	p, ok := auth.FromContext(r.Context())
	if !ok {
		// Only reachable if a route is registered outside the middleware.
		panic("api: request without a principal")
	}
	return p
}
