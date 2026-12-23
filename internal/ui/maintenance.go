package ui

import (
	"log/slog"
	"net/http"
	"regexp"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/maintenance"
)

// auditablePathValue matches the path values written to the audit entry
// of a refused change: IDs and names, not arbitrary text.
var auditablePathValue = regexp.MustCompile(`^[A-Za-z0-9._-]{1,90}$`)

// inMaintenance tells whether maintenance mode is on, for showing the
// banner and hiding the buttons of changes. An
// error is logged and taken as off: the server refuses the changes anyway
// (refusedInMaintenance).
func (h *handler) inMaintenance(r *http.Request) bool {
	on, err := maintenance.Enabled(r.Context(), h.db)
	if err != nil {
		slog.ErrorContext(r.Context(), "ui: reading maintenance mode", "err", err)
		return false
	}
	return on
}

// refusedInMaintenance answers a change with an error page and reports
// true when maintenance mode is on; the refusal is audited, without the
// operator's reason. Handlers of
// changes call it before anything else; discard is not refused, since it
// stops a run.
func (h *handler) refusedInMaintenance(w http.ResponseWriter, r *http.Request) bool {
	ctx := r.Context()
	on, err := maintenance.Enabled(ctx, h.db)
	if err != nil {
		h.internalError(w, r, err)
		return true
	}
	if !on {
		return false
	}
	details := map[string]any{"route": r.Pattern, "via": "ui"}
	for _, name := range []string{"org", "ws", "id", "action"} {
		if v := r.PathValue(name); auditablePathValue.MatchString(v) {
			details[name] = v
		}
	}
	if err := audit.Record(ctx, h.db, audit.Entry{PrincipalID: sessionFrom(r).userID, Action: "maintenance.denied",
		TargetType: "instance", TargetID: "maintenance", Outcome: audit.Denied, Details: details}); err != nil {
		h.internalError(w, r, err)
		return true
	}
	h.render(w, r, http.StatusServiceUnavailable, "error", pageData{Message: "statecairn is in maintenance mode: changes are not accepted for now."})
	return true
}
