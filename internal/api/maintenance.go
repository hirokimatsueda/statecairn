package api

import (
	"net/http"
	"regexp"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/maintenance"
)

// errMaintenance answers a change refused in maintenance mode. The
// operator's reason is not sent, so that nothing about an incident
// reaches users.
//
// The status is 423 (observed with terraform 1.17.1 in
// internal/compattest/maintenance_test.go): the CLI shows the title and
// detail and stops at once, for the lock as for every other change. With
// 503 it tried the same request again for over two minutes; with 409 it
// took a refused lock for another user's lock and showed made-up lock
// details.
var errMaintenance = &jsonapi.Error{Status: http.StatusLocked, Title: "maintenance",
	Detail: "statecairn is in maintenance mode: changes are not accepted for now. Reading workspaces, State and runs still works."}

// auditablePathValue matches the path values written to the audit entry
// of a refused change: IDs and names, not arbitrary text.
var auditablePathValue = regexp.MustCompile(`^[A-Za-z0-9._-]{1,90}$`)

// changes wraps a handler that changes infrastructure, State or settings:
// in maintenance mode the request is refused before h runs, and the
// refusal is audited. The flag is read for
// every request, so a change of mode applies to every replica at once; a
// request that passed the check just before the mode was turned on still
// completes.
func (s *server) changes(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		on, err := maintenance.Enabled(ctx, s.db)
		if err != nil {
			fail(w, r, err)
			return
		}
		if !on {
			h(w, r)
			return
		}
		details := map[string]any{"route": r.Pattern}
		for _, name := range []string{"org", "name", "id", "var_id"} {
			if v := r.PathValue(name); auditablePathValue.MatchString(v) {
				details[name] = v
			}
		}
		s.refuseInMaintenance(w, r, principal(r).ID, details)
	}
}

// refuseInMaintenance audits a change refused in maintenance mode and
// answers 423. details hold IDs and the route only.
func (s *server) refuseInMaintenance(w http.ResponseWriter, r *http.Request, principalID string, details map[string]any) {
	if err := audit.Record(r.Context(), s.db, audit.Entry{PrincipalID: principalID, Action: "maintenance.denied",
		TargetType: "instance", TargetID: "maintenance", Outcome: audit.Denied, Details: details}); err != nil {
		fail(w, r, err)
		return
	}
	fail(w, r, errMaintenance)
}
