package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/capability"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/logs"
	"github.com/jackc/pgx/v5"
)

// Plans, applies and their logs: compat R-10, R-11, R-13.

// logURLLifetime outlasts the longest phase, since the CLI reads a whole
// plan or apply through one URL.
const logURLLifetime = 3 * time.Hour

type phaseAttrs struct {
	Status               string          `json:"status"`
	HasChanges           *bool           `json:"has-changes,omitempty"` // plans only
	ResourceAdditions    int             `json:"resource-additions"`
	ResourceChanges      int             `json:"resource-changes"`
	ResourceDestructions int             `json:"resource-destructions"`
	ResourceImports      int             `json:"resource-imports"`
	StatusTimestamps     json.RawMessage `json:"status-timestamps"`
	LogReadURL           *string         `json:"log-read-url"`
}

// phaseResource renders a plan or an apply with a new log URL for the
// caller (r carries an authenticated principal).
func (s *server) phaseResource(r *http.Request, id string) (jsonapi.Resource, error) {
	ctx := r.Context()
	typ, query := "plans", `SELECT r.workspace_id, p.status, coalesce(p.has_changes, false), coalesce(p.resource_additions, 0),
  coalesce(p.resource_changes, 0), coalesce(p.resource_destructions, 0), coalesce(p.resource_imports, 0)
FROM plans p JOIN runs r ON r.id = p.run_id WHERE p.id = $1`
	if len(id) > 6 && id[:6] == "apply-" {
		typ, query = "applies", `SELECT r.workspace_id, a.status, false, 0, 0, 0, 0 FROM applies a JOIN runs r ON r.id = a.run_id WHERE a.id = $1`
	}
	a := phaseAttrs{StatusTimestamps: json.RawMessage(`{}`)}
	var wsID string
	var hasChanges bool
	err := s.db.QueryRow(ctx, query, id).Scan(&wsID, &a.Status, &hasChanges, &a.ResourceAdditions, &a.ResourceChanges, &a.ResourceDestructions, &a.ResourceImports)
	if errors.Is(err, pgx.ErrNoRows) {
		return jsonapi.Resource{}, jsonapi.ErrNotFound
	} else if err != nil {
		return jsonapi.Resource{}, err
	}
	if typ == "plans" {
		a.HasChanges = &hasChanges
	}
	token, err := capability.Issue(ctx, s.db, capability.LogRead, id, logURLLifetime, principal(r).ID)
	if err != nil {
		return jsonapi.Resource{}, err
	}
	a.LogReadURL = s.capabilityURL(token)
	return jsonapi.Resource{Type: typ, ID: id, Attributes: a}, nil
}

// planResource renders a plan as included in R-5. The caller has checked
// that the principal may read the run's workspace.
func (s *server) planResource(r *http.Request, planID string) (jsonapi.Resource, error) {
	return s.phaseResource(r, planID)
}

// getPhase serves R-10 and R-13 for callers who may read the workspace.
func (s *server) getPhase(w http.ResponseWriter, r *http.Request, prefix string) {
	id := r.PathValue("id")
	if len(id) <= len(prefix) || id[:len(prefix)] != prefix {
		fail(w, r, jsonapi.ErrNotFound)
		return
	}
	// The workspace is checked before a URL is issued.
	var wsID string
	q := `SELECT r.workspace_id FROM plans p JOIN runs r ON r.id = p.run_id WHERE p.id = $1`
	if prefix == "apply-" {
		q = `SELECT r.workspace_id FROM applies a JOIN runs r ON r.id = a.run_id WHERE a.id = $1`
	}
	if err := s.db.QueryRow(r.Context(), q, id).Scan(&wsID); errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	if _, err := auth.AuthorizeRole(r.Context(), s.db, principal(r), auth.ReadWorkspace, wsID); err != nil {
		fail(w, r, err)
		return
	}
	res, err := s.phaseResource(r, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, http.StatusOK, res, nil)
}

func (s *server) getPlan(w http.ResponseWriter, r *http.Request)  { s.getPhase(w, r, "plan-") }
func (s *server) getApply(w http.ResponseWriter, r *http.Request) { s.getPhase(w, r, "apply-") }

// getCapability serves GET on capability URLs: log reads (R-11), which the
// CLI sends without a Bearer token, and State downloads (S-5), which need
// one as well and go through download. Redeeming a token of these kinds
// does not use it up, so download may redeem it again.
func (s *server) getCapability(download http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g, err := capability.Redeem(r.Context(), s.db, r.PathValue("token"), capability.LogRead, capability.StateDownload)
		if errors.Is(err, capability.ErrInvalid) {
			fail(w, r, jsonapi.ErrNotFound)
			return
		} else if err != nil {
			fail(w, r, err)
			return
		}
		if g.Kind == capability.StateDownload {
			download.ServeHTTP(w, r)
			return
		}
		s.readLog(w, r, g.Target)
	}
}

// readLog serves R-11: limit bytes of the log stream from offset
// (logs.Read).
func (s *server) readLog(w http.ResponseWriter, r *http.Request, logID string) {
	q := r.URL.Query()
	offset, limit := int64(0), int64(logs.DefaultRead)
	for _, p := range []struct {
		name string
		dst  *int64
		min  int64
	}{{"offset", &offset, 0}, {"limit", &limit, 1}} {
		v := q.Get(p.name)
		if v == "" {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < p.min {
			fail(w, r, &jsonapi.Error{Status: http.StatusBadRequest, Title: "invalid parameter", Detail: p.name + " must be a non-negative integer"})
			return
		}
		*p.dst = n
	}
	data, err := logs.Read(r.Context(), s.db, logID, offset, min(limit, logs.MaxRead))
	if errors.Is(err, logs.ErrNotFound) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
