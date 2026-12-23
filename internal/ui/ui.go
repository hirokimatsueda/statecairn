// Package ui serves the browser UI under /app/: server-rendered HTML forms
// with no JavaScript, signed in with a session cookie.
// The log page alone loads one script,
// the UI's own static/log.js.
//
// The UI accepts only its cookie, never a bearer token, and every request
// that changes state must come from the UI's own origin and carry the
// session's CSRF token.
package ui

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/createrate"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/queue"
)

//go:embed templates/*.html static/*
var files embed.FS

// Options configure the UI.
type Options struct {
	// PublicURL is the URL users open, such as https://statecairn.example.com.
	// Its origin is the only one allowed to send state-changing requests.
	PublicURL string

	// GitHub enables signing in with GitHub. Without it the login page
	// says that sign-in is not configured.
	GitHub *GitHubLogin

	// Secrets opens workspace variables to show their non-sensitive
	// values. Without it the values are not shown.
	Secrets *envelope.Envelope

	// Queue confirms, discards, approves and rejects runs from the run
	// page. Without it the page offers no buttons.
	Queue *queue.Queue

	// RunsPerMinute limits the runs each user starts per minute, counted
	// with those created through the API.
	// Zero takes the default; negative disables.
	RunsPerMinute int

	// ProjectApps gives a project App by its name, for project
	// administrators to link workspaces to repositories it reaches.
	// nil offers no linking.
	ProjectApps func(name string) (RepoFinder, bool)
}

type handler struct {
	// projectApps is Options.ProjectApps; linkLimit bounds the links each
	// user makes, each of which calls GitHub.
	projectApps func(name string) (RepoFinder, bool)
	linkLimit   *limiter
	queue       *queue.Queue
	// runsPerMinute is Options.RunsPerMinute with its default.
	runsPerMinute int
	db            db.Querier
	origin        string // scheme://host[:port] of PublicURL
	https         bool
	pages         map[string]*template.Template
	github        *GitHubLogin
	// secrets opens workspace variables.
	secrets *envelope.Envelope
	// loginLimit bounds sign-in attempts per client address.
	loginLimit *limiter
}

// contentSecurityPolicy allows only the UI's own files: no inline or
// third-party scripts or styles, no framing, and forms that post back to
// the UI only.
const contentSecurityPolicy = "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// ParseOrigin checks a public URL and returns its origin. It must be https,
// or http on a loopback host for local use: the session cookie is Secure,
// which browsers honor over http only for localhost.
func ParseOrigin(publicURL string) (origin string, https bool, err error) {
	u, err := url.Parse(publicURL)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", false, errors.New("the public URL must be a scheme and host, such as https://statecairn.example.com")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"):
	default:
		return "", false, errors.New("the public URL must use https (http only for localhost)")
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), u.Scheme == "https", nil
}

// NewHandler returns the UI's handler, to be served at /app/. q has the
// application role's privileges.
func NewHandler(q db.Querier, opts Options) (http.Handler, error) {
	origin, https, err := ParseOrigin(opts.PublicURL)
	if err != nil {
		return nil, err
	}
	h := &handler{db: q, origin: origin, https: https, pages: map[string]*template.Template{}, github: opts.GitHub, secrets: opts.Secrets, queue: opts.Queue,
		loginLimit: newLimiter(loginBurst, loginInterval), runsPerMinute: opts.RunsPerMinute,
		projectApps: opts.ProjectApps, linkLimit: newLimiter(linkBurst, linkInterval)}
	if h.runsPerMinute == 0 {
		h.runsPerMinute = createrate.DefaultRunsPerMinute
	}
	if g := opts.GitHub; g != nil && (g.OAuth == nil || g.App == nil || len(g.AllowedOrgs) == 0) {
		return nil, errors.New("ui: GitHub sign-in needs OAuth, the App and at least one allowed organization")
	}
	for _, page := range []string{"home", "login", "error", "tokens", "runlog", "workspaces", "overview", "runs", "run", "variables", "access", "states"} {
		t, err := template.New(page).Funcs(templateFuncs).ParseFS(files, "templates/layout.html", "templates/"+page+".html")
		if err != nil {
			return nil, err
		}
		h.pages[page] = t
	}
	static, err := fs.Sub(files, "static")
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	// Only files directly in static/, never a directory listing.
	// /app/static/ itself falls to the 404 below.
	mux.HandleFunc("GET /app/static/{file}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("file")
		if st, err := fs.Stat(static, name); err != nil || st.IsDir() {
			h.render(w, r, http.StatusNotFound, "error", pageData{Message: "Page not found."})
			return
		}
		http.ServeFileFS(w, r, static, name)
	})
	mux.HandleFunc("GET /app/login", h.login)
	if h.github != nil {
		mux.HandleFunc("POST /app/login/github", h.limited(h.startLogin))
		mux.HandleFunc("GET "+callbackPath, h.limited(h.callback))
	}
	mux.HandleFunc("GET /app/{$}", h.signedIn(h.home))
	mux.HandleFunc("POST /app/logout", h.signedIn(h.logout))
	mux.HandleFunc("GET "+tokensPath, h.signedIn(h.tokens))
	mux.HandleFunc("POST "+tokensPath, h.signedIn(h.createToken))
	mux.HandleFunc("POST "+tokensPath+"/revoke", h.signedIn(h.revokeToken))
	mux.HandleFunc("POST "+tokensPath+"/revoke-all", h.signedIn(h.revokeAllTokens))
	mux.HandleFunc("GET /app/orgs/{org}/workspaces", h.signedIn(h.workspaces))
	mux.HandleFunc("POST /app/orgs/{org}/workspaces", h.signedIn(h.createLinked))
	mux.HandleFunc("POST /app/orgs/{org}/projects/{project}/notifications/{destination}", h.signedIn(h.setNotificationEvents))
	mux.HandleFunc("GET /app/orgs/{org}/access", h.signedIn(h.access))
	mux.HandleFunc("GET /app/orgs/{org}/workspaces/{ws}", h.signedIn(h.overview))
	mux.HandleFunc("POST /app/orgs/{org}/workspaces/{ws}/tags", h.signedIn(h.editTag(false)))
	mux.HandleFunc("POST /app/orgs/{org}/workspaces/{ws}/tags/remove", h.signedIn(h.editTag(true)))
	mux.HandleFunc("POST /app/orgs/{org}/workspaces/{ws}/github", h.signedIn(h.linkRepo))
	mux.HandleFunc("GET /app/orgs/{org}/workspaces/{ws}/runs", h.signedIn(h.runs))
	mux.HandleFunc("POST /app/orgs/{org}/workspaces/{ws}/runs", h.signedIn(h.startRun))
	mux.HandleFunc("GET /app/orgs/{org}/workspaces/{ws}/variables", h.signedIn(h.variables))
	mux.HandleFunc("GET /app/orgs/{org}/workspaces/{ws}/states", h.signedIn(h.states))
	mux.HandleFunc("GET /app/runs/{id}", h.signedIn(h.run))
	mux.HandleFunc("POST /app/runs/{id}/{action}", h.signedIn(h.runAction))
	mux.HandleFunc("GET /app/runs/{id}/{phase}/log", h.signedIn(h.logPage))
	mux.HandleFunc("GET /app/runs/{id}/{phase}/log.json", h.signedIn(h.logDiff))
	mux.HandleFunc("GET /app/runs/{id}/{phase}/log.txt", h.signedIn(h.logText))
	mux.HandleFunc("/app/", func(w http.ResponseWriter, r *http.Request) {
		if target, ok := cliRunPage(r); ok {
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		h.render(w, r, http.StatusNotFound, "error", pageData{Message: "Page not found."})
	})
	return h.secure(mux), nil
}

// secure sets the security headers of every response and rejects
// state-changing requests from other origins.
func (h *handler) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", contentSecurityPolicy)
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("X-Content-Type-Options", "nosniff")
		// same-origin, not no-referrer: under no-referrer, browsers send
		// "Origin: null" with form posts (Fetch, "serializing a request
		// origin"), which sameOrigin must reject. same-origin still sends
		// nothing to other sites.
		hd.Set("Referrer-Policy", "same-origin")
		hd.Set("Cross-Origin-Opener-Policy", "same-origin")
		hd.Set("Cache-Control", "no-store")
		if h.https {
			hd.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if !safeMethod(r.Method) && !h.sameOrigin(r) {
			slog.WarnContext(r.Context(), "ui: cross-origin request rejected", "method", r.Method, "path", r.URL.Path)
			h.render(w, r, http.StatusForbidden, "error", pageData{Message: "This request was refused. Reload the page and try again."})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// sameOrigin tells whether a state-changing request comes from the UI
// itself: by Origin when the browser sends it, otherwise by
// Sec-Fetch-Site. A request with neither is rejected.
func (h *handler) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		return strings.EqualFold(o, h.origin)
	}
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

type sessionKey struct{}

// signedIn runs next with the session, or sends the browser to the login
// page. For state-changing requests it also checks the CSRF token.
func (h *handler) signedIn(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, err := lookupSession(r.Context(), h.db, r)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if s == nil {
			if safeMethod(r.Method) {
				http.Redirect(w, r, "/app/login?next="+url.QueryEscape(safeNext(r.URL.RequestURI())), http.StatusSeeOther)
				return
			}
			h.render(w, r, http.StatusForbidden, "error", pageData{Message: "Sign in again."})
			return
		}
		if !safeMethod(r.Method) {
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
			if !s.validCSRF(r.PostFormValue(csrfField)) {
				slog.WarnContext(r.Context(), "ui: CSRF token mismatch", "method", r.Method, "path", r.URL.Path)
				h.render(w, r, http.StatusForbidden, "error", pageData{Message: "This request was refused. Reload the page and try again."})
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, s)))
	}
}

func sessionFrom(r *http.Request) *session { return r.Context().Value(sessionKey{}).(*session) }

// pageData is what the templates see.
type pageData struct {
	Login     string // signed-in user, if any
	CSRFToken string
	Message   string
	// LoginEnabled shows the GitHub sign-in button.
	LoginEnabled bool
	// Next is where to return after signing in.
	Next string
	// Tokens is the token page's data.
	Tokens *tokensPage
	// Log is the log page's data.
	Log *runLog
	// The pages of organizations, workspaces and runs (runs.go).
	Orgs           []orgItem
	Org, Workspace string
	Workspaces     []workspaceItem
	More           bool // the workspace list was cut
	// Projects are the choices of the workspace list's project filter,
	// and Project the chosen one ("" for all).
	Projects []string
	Project  string
	// Create is the workspace list's form to create a linked workspace.
	Create *createView
	// Tab is the workspace tab the page belongs to: "overview", "runs" or
	// "variables" or "states" ("" outside a workspace). Overview is the overview's
	// data (workspace.go).
	Tab      string
	Overview *workspaceOverview
	Runs     []runItem
	Before   string // the before= of the next page of runs
	Run      *runItem
	// GitHub is where the run on the run page came from, for runs from
	// GitHub.
	GitHub *githubView
	// Variables is the variables page's data.
	Variables []variableItem
	// Controls are the run page's approvals and buttons; Policy is the
	// approval policy on the overview.
	Controls *runControls
	Policy   *policyView
	// Maintenance shows the maintenance banner on every signed-in page.
	Maintenance bool
	// Access is the teams and roles page's data (access.go).
	Access *accessPage
	// Expiring tells of the user's tokens that expire soon, on the home
	// and token pages (tokens.go).
	Expiring *expiringTokens
	// States is the workspace's state versions page (states.go).
	States []stateItem
	// Notifications are the chosen project's subscriptions on the
	// workspace list (notifications.go).
	Notifications *notificationsView
}

func (h *handler) render(w http.ResponseWriter, r *http.Request, status int, page string, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := h.pages[page].ExecuteTemplate(w, "layout", d); err != nil {
		slog.ErrorContext(r.Context(), "ui: render", "page", page, "err", err)
	}
}

func (h *handler) internalError(w http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "ui: request failed", "path", r.URL.Path, "err", err)
	h.render(w, r, http.StatusInternalServerError, "error", pageData{Message: "Something went wrong."})
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	if h.github != nil {
		// The sign-in button posts to /app/login/github, which redirects
		// to GitHub. Browsers check that redirect against form-action, so
		// this page alone also allows GitHub's origin.
		if o := h.github.OAuth.WebOrigin(); o != "" {
			w.Header().Set("Content-Security-Policy", strings.Replace(contentSecurityPolicy, "form-action 'self'", "form-action 'self' "+o, 1))
		}
	}
	h.render(w, r, http.StatusOK, "login", pageData{LoginEnabled: h.github != nil, Next: safeNext(r.URL.Query().Get("next"))})
}

// logout ends the session and records it in the audit log.
func (h *handler) logout(w http.ResponseWriter, r *http.Request) {
	s := sessionFrom(r)
	ctx := r.Context()
	tx, err := h.db.Begin(ctx)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE id_sha256 = $1`, s.idHash); err != nil {
		h.internalError(w, r, err)
		return
	}
	err = audit.Record(ctx, tx, audit.Entry{PrincipalID: s.userID, Action: "session.logout", TargetType: "user", TargetID: s.userID, Outcome: audit.Success})
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		h.internalError(w, r, fmt.Errorf("logout: %w", err))
		return
	}
	http.SetCookie(w, sessionCookie("", time.Time{}))
	http.Redirect(w, r, "/app/login", http.StatusSeeOther)
}
