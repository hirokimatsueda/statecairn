package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
)

// State version outputs: compat X-1, X-2

type outputMeta struct {
	name      string
	sensitive bool
	typ       json.RawMessage // a cty type in JSON
}

var errBadOutputs = &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: "json-state-outputs is not valid"}

// parseStateOutputs reads json-state-outputs: base64 of the outputs as
// statestore.ParseOutputs reads them.
func parseStateOutputs(b64 string) ([]outputMeta, []byte, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, nil, errBadOutputs
	}
	parsed, values, err := statestore.ParseOutputs(raw)
	if errors.Is(err, statestore.ErrBadOutputs) {
		return nil, nil, errBadOutputs
	} else if err != nil {
		return nil, nil, err
	}
	out := make([]outputMeta, len(parsed))
	for i, o := range parsed {
		out[i] = outputMeta{name: o.Name, sensitive: o.Sensitive, typ: o.Type}
	}
	return out, values, nil
}

type outputAttrs struct {
	Name         string          `json:"name"`
	Sensitive    bool            `json:"sensitive"`
	Type         string          `json:"type"`
	Value        json.RawMessage `json:"value"`
	DetailedType json.RawMessage `json:"detailed-type"`
}

// simpleType is the type attribute: the type's name for a primitive, or
// the kind of collection or structure ("list", "map", "object", ...). The
// CLI does not read it; it builds values from detailed-type
// (tf:internal/cloud/state.go tfeOutputToCtyValue).
func simpleType(t json.RawMessage) string {
	var s string
	if json.Unmarshal(t, &s) == nil {
		return s
	}
	var a []json.RawMessage
	if json.Unmarshal(t, &a) == nil && len(a) > 0 && json.Unmarshal(a[0], &s) == nil {
		return s
	}
	return ""
}

func outputResource(id string, m outputMeta, value json.RawMessage) jsonapi.Resource {
	if m.sensitive && value == nil {
		value = json.RawMessage("null")
	}
	return jsonapi.Resource{
		Type: "state-version-outputs",
		ID:   id,
		Attributes: outputAttrs{
			Name: m.name, Sensitive: m.sensitive, Type: simpleType(m.typ), Value: value, DetailedType: m.typ,
		},
	}
}

// openOutputs decrypts the values of a state version's outputs.
func (s *server) openOutputs(r *http.Request, orgID, wsID, svID string, sealed []byte) (map[string]json.RawMessage, error) {
	if s.states == nil {
		return nil, errNoStorage
	}
	plain, err := s.states.OpenOutputs(r.Context(), orgID, wsID, svID, sealed)
	if err != nil {
		return nil, err
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(plain, &values); err != nil {
		return nil, err
	}
	return values, nil
}

// currentOutputs serves X-1: the outputs of the workspace's current state
// version, with sensitive values as null (the CLI reads those with X-2).
// The values are decrypted only when a non-sensitive output needs one.
func (s *server) currentOutputs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	if _, err := auth.AuthorizeRole(ctx, s.db, principal(r), auth.ReadWorkspace, wsID); err != nil {
		fail(w, r, err)
		return
	}
	var orgID, svID string
	var sealed []byte
	err := s.db.QueryRow(ctx, `SELECT w.organization_id, sv.id, sv.outputs_ciphertext
FROM workspaces w JOIN state_versions sv ON sv.id = w.current_state_version_id WHERE w.id = $1`, wsID).Scan(&orgID, &svID, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	ids, metas, err := s.outputRows(r, svID)
	if err != nil {
		fail(w, r, err)
		return
	}
	var values map[string]json.RawMessage
	for _, m := range metas {
		if !m.sensitive {
			if values, err = s.openOutputs(r, orgID, wsID, svID, sealed); err != nil {
				fail(w, r, err)
				return
			}
			break
		}
	}
	items := make([]jsonapi.Resource, len(metas))
	for i, m := range metas {
		var v json.RawMessage
		if !m.sensitive {
			v = values[m.name]
		}
		items[i] = outputResource(ids[i], m, v)
	}
	jsonapi.WriteCollection(w, http.StatusOK, items, jsonapi.Page{Number: 1, Size: max(len(items), 1)}, len(items), nil)
}

func (s *server) outputRows(r *http.Request, svID string) (ids []string, metas []outputMeta, err error) {
	rows, err := s.db.Query(r.Context(), `SELECT id, name, sensitive, detailed_type FROM state_version_outputs
WHERE state_version_id = $1 ORDER BY name`, svID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var m outputMeta
		if err := rows.Scan(&id, &m.name, &m.sensitive, &m.typ); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		metas = append(metas, m)
	}
	return ids, metas, rows.Err()
}

// getOutput serves X-2. A sensitive value needs write on the workspace and
// is audited (A5); others need read.
func (s *server) getOutput(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	outID := r.PathValue("id")
	var orgID, wsID, svID string
	var m outputMeta
	var sealed []byte
	err := s.db.QueryRow(ctx, `SELECT w.organization_id, w.id, sv.id, o.name, o.sensitive, o.detailed_type, sv.outputs_ciphertext
FROM state_version_outputs o JOIN state_versions sv ON sv.id = o.state_version_id JOIN workspaces w ON w.id = sv.workspace_id
WHERE o.id = $1`, outID).Scan(&orgID, &wsID, &svID, &m.name, &m.sensitive, &m.typ, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	p := principal(r)
	perm := auth.ReadWorkspace
	if m.sensitive {
		perm = auth.ReadSensitive
	}
	if _, err := s.authorizeWorkspace(ctx, p, perm, wsID); err != nil {
		fail(w, r, err)
		return
	}
	values, err := s.openOutputs(r, orgID, wsID, svID, sealed)
	if err != nil {
		fail(w, r, err)
		return
	}
	if m.sensitive {
		if err := audit.Record(ctx, s.db, audit.Entry{
			OrganizationID: orgID, PrincipalID: p.ID, Action: "state_version_output.read", TargetType: "state_version_output", TargetID: outID,
			Outcome: audit.Success, Details: map[string]any{"workspace_id": wsID, "state_version_id": svID, "token_id": p.TokenID},
		}); err != nil {
			fail(w, r, err)
			return
		}
	}
	v, ok := values[m.name]
	if !ok {
		v = json.RawMessage("null")
	}
	jsonapi.WriteResource(w, http.StatusOK, outputResource(outID, m, v), nil)
}
