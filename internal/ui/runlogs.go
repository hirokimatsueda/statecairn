package ui

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/logs"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/jackc/pgx/v5"
)

// The logs of a run's plan and apply: on the run's page, which polls
// log.json with the one script the UI has, and the whole text as log.txt
// for browsers without it.

// runPageCSP is the UI's policy plus the UI's own script and its requests
// for log.json. Only the run page, and only when it shows a log, gets them.
const runPageCSP = contentSecurityPolicy + "; script-src 'self'; connect-src 'self'"

// logTextTimeout is how long writing log.txt may take: up to 50 MiB,
// past the server's 2-minute write timeout for everything else.
const logTextTimeout = 10 * time.Minute

// runLog is a plan's or apply's log that the signed-in user may read.
type runLog struct {
	RunID, Phase, LogID string
	orgID               string
	// RunStatus is the run's status.
	RunStatus string
	// Current marks the log of the run's latest phase, which the run page
	// shows open. Live says that the run moves on without anyone acting on
	// its page, which then follows this log.
	Current, Live bool
}

// shownLogs are the logs that the run page shows: the plan's, and the
// apply's once there is an apply. There are none for a run that ended
// before its plan started. The run page has checked that the user may
// read the run.
func shownLogs(ri runItem, orgID, planID, applyID string) []*runLog {
	status := runs.Status(ri.Status)
	live := !status.Final() && status != runs.Planned && status != runs.PlannedAndSaved
	var ls []*runLog
	if ri.PlanStatus != "pending" || live {
		ls = append(ls, &runLog{RunID: ri.ID, Phase: "plan", LogID: planID, orgID: orgID, RunStatus: ri.Status})
	}
	if ri.ApplyStatus != "pending" && ri.ApplyStatus != "unreachable" {
		ls = append(ls, &runLog{RunID: ri.ID, Phase: "apply", LogID: applyID, orgID: orgID, RunStatus: ri.Status})
	}
	if len(ls) > 0 {
		last := ls[len(ls)-1]
		last.Current, last.Live = true, live
	}
	return ls
}

// findRunLog looks up the log of the run and phase in the path. It
// answers 404, and returns nil, when there is none or the user may not
// read the run's workspace.
func (h *handler) findRunLog(w http.ResponseWriter, r *http.Request, notFound func()) *runLog {
	ctx := r.Context()
	l := &runLog{RunID: r.PathValue("id"), Phase: r.PathValue("phase")}
	if l.Phase != "plan" && l.Phase != "apply" {
		notFound()
		return nil
	}
	var wsID string
	var logID *string
	err := h.db.QueryRow(ctx, `SELECT r.workspace_id, r.status, w.organization_id, CASE $2 WHEN 'plan' THEN p.id ELSE a.id END
FROM runs r JOIN workspaces w ON w.id = r.workspace_id
LEFT JOIN plans p ON p.run_id = r.id LEFT JOIN applies a ON a.run_id = r.id
WHERE r.id = $1`, l.RunID, l.Phase).Scan(&wsID, &l.RunStatus, &l.orgID, &logID)
	if errors.Is(err, pgx.ErrNoRows) {
		notFound()
		return nil
	} else if err != nil {
		h.internalError(w, r, err)
		return nil
	}
	s := sessionFrom(r)
	err = auth.Authorize(ctx, h.db, &auth.Principal{Kind: auth.User, ID: s.userID}, auth.ReadWorkspace, wsID)
	if errors.Is(err, jsonapi.ErrNotFound) || logID == nil {
		notFound()
		return nil
	} else if err != nil {
		h.internalError(w, r, err)
		return nil
	}
	l.LogID = *logID
	return l
}

// auditLogRead records that the user started reading a log: on the run
// page, for each log it offers, and on log.txt, not on every log.json.
func (h *handler) auditLogRead(r *http.Request, l *runLog, what string) error {
	s := sessionFrom(r)
	return audit.Record(r.Context(), h.db, audit.Entry{
		OrganizationID: l.orgID, PrincipalID: s.userID, Action: "run.log_read", TargetType: "run", TargetID: l.RunID,
		Outcome: audit.Success, Details: map[string]any{"phase": l.Phase, "log_id": l.LogID, "via": "ui", "what": what},
	})
}

// logDiff serves GET /app/runs/{id}/{phase}/log.json?offset=N: a part of
// the log, and the run's status, by which the run page sees that it is out
// of date.
func (h *handler) logDiff(w http.ResponseWriter, r *http.Request) {
	jsonError := func(status int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	l := h.findRunLog(w, r, func() { jsonError(http.StatusNotFound, "not found") })
	if l == nil {
		return
	}
	offset, err := parseOffset(r.URL.Query().Get("offset"))
	if err != nil {
		jsonError(http.StatusBadRequest, "offset must be a non-negative integer")
		return
	}
	d, err := logs.ReadDiff(r.Context(), h.db, l.LogID, offset)
	if err != nil {
		slog.ErrorContext(r.Context(), "ui: reading a log", "log", l.LogID, "err", err)
		jsonError(http.StatusInternalServerError, "error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		logs.Diff
		RunStatus string `json:"run_status"`
	}{d, l.RunStatus})
}

// parseOffset accepts only decimal digits: no sign, no spaces.
func parseOffset(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, strconv.ErrSyntax
		}
	}
	return strconv.ParseInt(s, 10, 64)
}

// logText serves GET /app/runs/{id}/{phase}/log.txt: the whole log as it
// is now, as plain text that the browser runs nothing in.
func (h *handler) logText(w http.ResponseWriter, r *http.Request) {
	l := h.findRunLog(w, r, func() { h.notFound(w, r) })
	if l == nil {
		return
	}
	if err := h.auditLogRead(r, l, "text"); err != nil {
		h.internalError(w, r, err)
		return
	}
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(logTextTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		slog.WarnContext(r.Context(), "ui: extending the write deadline", "err", err)
	}
	hd := w.Header()
	hd.Set("Content-Type", "text/plain; charset=utf-8")
	hd.Set("Content-Security-Policy", "sandbox")
	w.WriteHeader(http.StatusOK)
	if err := logs.WriteText(r.Context(), h.db, l.LogID, w); err != nil {
		// The status is sent; the client sees a cut-off text.
		slog.WarnContext(r.Context(), "ui: writing a log", "log", l.LogID, "err", err)
	}
}
