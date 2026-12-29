package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/jackc/pgx/v5"
)

// organization is the organization named in the path, which the caller
// may read.
type organization struct {
	id   string
	name string
}

// readableOrganization looks up {org} in the path and checks that the
// caller may read it. A missing organization and one the caller cannot
// see both give jsonapi.ErrNotFound.
func (s *server) readableOrganization(ctx context.Context, r *http.Request) (organization, error) {
	o := organization{name: r.PathValue("org")}
	err := s.db.QueryRow(ctx, `SELECT id FROM organizations WHERE name = $1`, o.name).Scan(&o.id)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, jsonapi.ErrNotFound
	} else if err != nil {
		return o, err
	}
	return o, auth.Authorize(ctx, s.db, principal(r), auth.ReadOrganization, o.id)
}

// entitlementAttrs are the entitlements of every organization. The CLI
// uses this endpoint to check that the organization exists, and reads
// only operations (docs/reference/compat-matrix.md O-1): when it is false, the CLI
// runs every operation locally. The other entitlements are not sent; the
// client decodes a missing attribute as false.
type entitlementAttrs struct {
	Operations   bool `json:"operations"`
	StateStorage bool `json:"state-storage"`
	Teams        bool `json:"teams"`
}

// entitlementSet serves O-1.
func (s *server) entitlementSet(w http.ResponseWriter, r *http.Request) {
	o, err := s.readableOrganization(r.Context(), r)
	if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, http.StatusOK, jsonapi.Resource{
		Type:       "entitlement-sets",
		ID:         o.id,
		Attributes: entitlementAttrs{Operations: true, StateStorage: true, Teams: true},
	}, nil)
}
