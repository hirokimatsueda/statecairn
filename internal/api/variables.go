package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/wsvars"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// maxVarRequest bounds a variable's request document: a value of
// wsvars.MaxValueLen escaped in JSON takes at most six bytes a byte.
const maxVarRequest = 6*wsvars.MaxValueLen + 16<<10

var errNoVarSecrets = &jsonapi.Error{Status: http.StatusServiceUnavailable, Title: "service unavailable",
	Detail: "workspace variables need the secrets key, which is not configured"}

// varAttrs are the attributes of a variable in a request.
// Absent attributes are nil.
type varAttrs struct {
	Key         *string `json:"key"`
	Value       *string `json:"value"`
	Description *string `json:"description"`
	Category    *string `json:"category"`
	HCL         *bool   `json:"hcl"`
	Sensitive   *bool   `json:"sensitive"`
	// ValueVersion is statecairn's own: the
	// version the configuration file gave the value sent with it.
	ValueVersion *int `json:"statecairn-value-version"`
}

// varAttributes are the attributes of a variable in a response. Value is
// nil, encoded as null, for a sensitive variable.
type varAttributes struct {
	Key         string  `json:"key"`
	Value       *string `json:"value"`
	Description string  `json:"description"`
	Sensitive   bool    `json:"sensitive"`
	Category    string  `json:"category"`
	HCL         bool    `json:"hcl"`
	VersionID   string  `json:"version-id"`
	// ValueVersion is left out when the value has none.
	ValueVersion *int `json:"statecairn-value-version,omitempty"`
}

// variable is a row of variables with what its response needs.
type variable struct {
	id, workspaceID, orgID, orgName, wsName string
	wsvars.Var
	sealed       []byte
	valueVersion *int
	version      int
}

const variableColumns = `v.id, v.workspace_id, w.organization_id, o.name, w.name, v.key, v.category, v.description, v.hcl, v.sensitive,
  v.value_ciphertext, v.version, v.value_version`

const variableFrom = ` FROM variables v JOIN workspaces w ON w.id = v.workspace_id JOIN organizations o ON o.id = w.organization_id`

func scanVariable(row pgx.Row) (variable, error) {
	var v variable
	err := row.Scan(&v.id, &v.workspaceID, &v.orgID, &v.orgName, &v.wsName, &v.Key, &v.Category, &v.Description, &v.HCL, &v.Sensitive,
		&v.sealed, &v.version, &v.valueVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, jsonapi.ErrNotFound
	}
	return v, err
}

// versionID changes with every version of the variable; it is opaque to
// clients.
func versionID(varID string, version int) string {
	sum := sha256.Sum256([]byte(varID + ":" + strconv.Itoa(version)))
	return hex.EncodeToString(sum[:20])
}

// resource writes v, with value as its value unless it is sensitive.
func (v variable) resource(value string) jsonapi.Resource {
	attrs := varAttributes{Key: v.Key, Description: v.Description, Sensitive: v.Sensitive, Category: v.Category, HCL: v.HCL,
		VersionID: versionID(v.id, v.version), ValueVersion: v.valueVersion}
	if !v.Sensitive {
		attrs.Value = &value
	}
	configurable := jsonapi.ToOne("workspaces", v.workspaceID)
	configurable.Links = map[string]string{"related": "/api/v2/organizations/" + url.PathEscape(v.orgName) + "/workspaces/" + url.PathEscape(v.wsName)}
	return jsonapi.Resource{Type: "vars", ID: v.id, Attributes: attrs,
		Relationships: map[string]jsonapi.Relationship{"configurable": configurable},
		Links:         map[string]string{"self": "/api/v2/workspaces/" + v.workspaceID + "/vars/" + v.id}}
}

// open returns v's value, or "" for a sensitive variable, which is never
// opened to be shown.
func (s *server) open(ctx context.Context, v variable) (string, error) {
	if v.Sensitive {
		return "", nil
	}
	if s.secrets == nil {
		return "", errNoVarSecrets
	}
	return wsvars.Open(ctx, s.secrets, v.orgID, v.workspaceID, v.id, v.sealed)
}

func invalidVar(err error) error {
	return &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid variable", Detail: err.Error()}
}

var errVarConflict = &jsonapi.Error{Status: http.StatusConflict, Title: "conflict",
	Detail: "the workspace already has a variable with this key and category"}

// isUniqueViolation reports a duplicate key and category.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// refuseForbidden audits a refused environment variable name as denied
// and returns the error to answer.
func (s *server) refuseForbidden(ctx context.Context, p *auth.Principal, action, wsID, targetID string, cause error) error {
	var orgID string
	if err := s.db.QueryRow(ctx, `SELECT organization_id FROM workspaces WHERE id = $1`, wsID).Scan(&orgID); err != nil {
		return err
	}
	targetType := "variable"
	if targetID == "" {
		targetType, targetID = "workspace", wsID
	}
	if err := audit.Record(ctx, s.db, audit.Entry{OrganizationID: orgID, PrincipalID: p.ID, Action: action, TargetType: targetType, TargetID: targetID,
		Outcome: audit.Denied, Details: map[string]any{"reason": "forbidden_key", "token_id": p.TokenID}}); err != nil {
		return err
	}
	return invalidVar(cause)
}

// createVariable serves V-1.
func (s *server) createVariable(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principal(r)
	wsID := r.PathValue("id")
	if _, err := s.authorizeWorkspace(ctx, p, auth.UpdateVariables, wsID); err != nil {
		fail(w, r, err)
		return
	}
	var in varAttrs
	rr, err := jsonapi.DecodeResource(w, r, "vars", maxVarRequest, &in)
	if err != nil {
		fail(w, r, err)
		return
	}
	// Only the workspace in the path; the deprecated filter is not read.
	if other, ok, err := rr.ToOneID("configurable", "workspaces"); err != nil || (ok && other != wsID) {
		if err == nil {
			err = invalidVar(errors.New("configurable must be the workspace in the path"))
		}
		fail(w, r, err)
		return
	}
	if in.Key == nil || in.Category == nil {
		fail(w, r, invalidVar(errors.New("key and category are required")))
		return
	}
	if err := checkValueVersion(in); err != nil {
		fail(w, r, err)
		return
	}
	v := variable{id: id.New("var"), workspaceID: wsID, Var: wsvars.Var{Key: *in.Key, Category: *in.Category,
		Description: deref(in.Description), HCL: in.HCL != nil && *in.HCL, Sensitive: in.Sensitive != nil && *in.Sensitive}}
	value := deref(in.Value)
	if err := wsvars.Check(v.Var, value); err != nil {
		if errors.Is(err, wsvars.ErrForbiddenKey) {
			err = s.refuseForbidden(ctx, p, "variable.create", wsID, "", err)
		} else {
			err = invalidVar(err)
		}
		fail(w, r, err)
		return
	}
	if s.secrets == nil {
		fail(w, r, errNoVarSecrets)
		return
	}
	if err := s.db.QueryRow(ctx, `SELECT organization_id FROM workspaces WHERE id = $1`, wsID).Scan(&v.orgID); err != nil {
		fail(w, r, err)
		return
	}
	// Sealed before the transaction, so that no row lock is held while KMS
	// answers.
	sealed, err := wsvars.Seal(ctx, s.secrets, v.orgID, wsID, v.id, value)
	if err != nil {
		fail(w, r, err)
		return
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		// The workspace's row lock orders creations, for the count.
		var n int
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM variables WHERE workspace_id = w.id) FROM workspaces w WHERE w.id = $1 FOR UPDATE`, wsID).Scan(&n); err != nil {
			return err
		}
		if n >= wsvars.MaxVars {
			return invalidVar(errors.New("the workspace has the most variables allowed (" + strconv.Itoa(wsvars.MaxVars) + ")"))
		}
		if _, err := tx.Exec(ctx, `INSERT INTO variables (id, workspace_id, key, category, hcl, sensitive, description, value_ciphertext, value_version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, v.id, wsID, v.Key, v.Category, v.HCL, v.Sensitive, v.Description, sealed, in.ValueVersion); err != nil {
			if isUniqueViolation(err) {
				return errVarConflict
			}
			return err
		}
		if err := audit.Record(ctx, tx, audit.Entry{OrganizationID: v.orgID, PrincipalID: p.ID, Action: "variable.create", TargetType: "variable", TargetID: v.id,
			Outcome: audit.Success, Details: withValueVersion(varDetails(v.Var, wsID, p, nil), in, nil)}); err != nil {
			return err
		}
		v, err = scanVariable(tx.QueryRow(ctx, `SELECT `+variableColumns+variableFrom+` WHERE v.id = $1`, v.id))
		return err
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, http.StatusCreated, v.resource(value), nil)
}

// varDetails are a variable's audit details: never its value.
func varDetails(v wsvars.Var, wsID string, p *auth.Principal, changed []string) map[string]any {
	d := map[string]any{"workspace_id": wsID, "key": v.Key, "category": v.Category, "hcl": v.HCL, "sensitive": v.Sensitive, "token_id": p.TokenID}
	if changed != nil {
		d["changed"] = changed
	}
	return d
}

// checkValueVersion checks statecairn-value-version: a version of 1 or
// more, sent with the value it describes.
func checkValueVersion(in varAttrs) error {
	if in.ValueVersion == nil {
		return nil
	}
	if in.Value == nil {
		return invalidVar(errors.New("statecairn-value-version is the version of the value sent with it; send the value too"))
	}
	if *in.ValueVersion < 1 || *in.ValueVersion > wsvars.MaxValueVersion {
		return invalidVar(fmt.Errorf("statecairn-value-version must be 1 to %d", wsvars.MaxValueVersion))
	}
	return nil
}

// withValueVersion adds to a variable's audit details the version its
// value was sent with, or "value_version": null when a value sent without
// one clears the stored version old.
func withValueVersion(d map[string]any, in varAttrs, old *int) map[string]any {
	if in.Value != nil && (in.ValueVersion != nil || old != nil) {
		d["value_version"] = in.ValueVersion
	}
	return d
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// listVariables serves V-2: every variable of the workspace (at most
// wsvars.MaxVars), without pages.
func (s *server) listVariables(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	if _, err := s.authorizeWorkspace(ctx, principal(r), auth.ReadWorkspace, wsID); err != nil {
		fail(w, r, err)
		return
	}
	rows, err := s.db.Query(ctx, `SELECT `+variableColumns+variableFrom+` WHERE v.workspace_id = $1 ORDER BY v.category, v.key`, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	vars, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (variable, error) { return scanVariable(row) })
	if err != nil {
		fail(w, r, err)
		return
	}
	items := make([]jsonapi.Resource, 0, len(vars))
	for _, v := range vars {
		value, err := s.open(ctx, v)
		if err != nil {
			fail(w, r, err)
			return
		}
		items = append(items, v.resource(value))
	}
	jsonapi.WriteList(w, http.StatusOK, items)
}

// variableInPath reads {var_id} of workspace {id}, after checking perm
// on the workspace.
func (s *server) variableInPath(ctx context.Context, r *http.Request, perm auth.Permission) (variable, error) {
	wsID := r.PathValue("id")
	if _, err := s.authorizeWorkspace(ctx, principal(r), perm, wsID); err != nil {
		return variable{}, err
	}
	return scanVariable(s.db.QueryRow(ctx, `SELECT `+variableColumns+variableFrom+` WHERE v.id = $1 AND v.workspace_id = $2`, r.PathValue("var_id"), wsID))
}

// getVariable serves V-5.
func (s *server) getVariable(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v, err := s.variableInPath(ctx, r, auth.ReadWorkspace)
	if err != nil {
		fail(w, r, err)
		return
	}
	value, err := s.open(ctx, v)
	if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, http.StatusOK, v.resource(value), nil)
}

// updateVariable serves V-3. Absent attributes stay as they are. Of a
// sensitive variable only the value may change, and it cannot be made
// non-sensitive; sending a sensitive
// variable's other attributes unchanged is allowed.
func (s *server) updateVariable(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principal(r)
	old, err := s.variableInPath(ctx, r, auth.UpdateVariables)
	if err != nil {
		fail(w, r, err)
		return
	}
	var in varAttrs
	rr, err := jsonapi.DecodeResource(w, r, "vars", maxVarRequest, &in)
	if err != nil {
		fail(w, r, err)
		return
	}
	if rr.ID != old.id {
		fail(w, r, invalidVar(errors.New("data.id must be the variable in the path")))
		return
	}
	if err := checkValueVersion(in); err != nil {
		fail(w, r, err)
		return
	}
	next := old.Var
	var changed []string
	set := func(name string, differs bool, apply func()) {
		if differs {
			apply()
			changed = append(changed, name)
		}
	}
	if in.Key != nil {
		set("key", *in.Key != next.Key, func() { next.Key = *in.Key })
	}
	if in.Category != nil {
		set("category", *in.Category != next.Category, func() { next.Category = *in.Category })
	}
	if in.Description != nil {
		set("description", *in.Description != next.Description, func() { next.Description = *in.Description })
	}
	if in.HCL != nil {
		set("hcl", *in.HCL != next.HCL, func() { next.HCL = *in.HCL })
	}
	if in.Sensitive != nil {
		set("sensitive", *in.Sensitive != next.Sensitive, func() { next.Sensitive = *in.Sensitive })
	}
	if old.Sensitive && len(changed) > 0 {
		fail(w, r, invalidVar(errors.New("only the value of a sensitive variable can change; delete it and create a new one instead")))
		return
	}
	if in.Value != nil {
		changed = append(changed, "value")
	}
	if len(changed) == 0 {
		value, err := s.open(ctx, old)
		if err != nil {
			fail(w, r, err)
			return
		}
		jsonapi.WriteResource(w, http.StatusOK, old.resource(value), nil)
		return
	}
	if s.secrets == nil {
		fail(w, r, errNoVarSecrets)
		return
	}
	// The value is checked with the new settings; a value that is not sent
	// is the stored one.
	value := deref(in.Value)
	if in.Value == nil {
		if value, err = wsvars.Open(ctx, s.secrets, old.orgID, old.workspaceID, old.id, old.sealed); err != nil {
			fail(w, r, err)
			return
		}
	}
	if err := wsvars.Check(next, value); err != nil {
		if errors.Is(err, wsvars.ErrForbiddenKey) {
			err = s.refuseForbidden(ctx, p, "variable.update", old.workspaceID, old.id, err)
		} else {
			err = invalidVar(err)
		}
		fail(w, r, err)
		return
	}
	sealed := old.sealed
	if in.Value != nil {
		if sealed, err = wsvars.Seal(ctx, s.secrets, old.orgID, old.workspaceID, old.id, value); err != nil {
			fail(w, r, err)
			return
		}
	}
	var v variable
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		// The version guards against an update made since the read above.
		// A value sent without statecairn-value-version clears the
		// stored one: the value is no longer the configuration file's.
		valueVersion := old.valueVersion
		if in.Value != nil {
			valueVersion = in.ValueVersion
		}
		tag, err := tx.Exec(ctx, `UPDATE variables SET key = $3, category = $4, description = $5, hcl = $6, sensitive = $7, value_ciphertext = $8,
  value_version = $9, version = version + 1, updated_at = now() WHERE id = $1 AND version = $2`,
			old.id, old.version, next.Key, next.Category, next.Description, next.HCL, next.Sensitive, sealed, valueVersion)
		if isUniqueViolation(err) {
			return errVarConflict
		} else if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the variable changed meanwhile; retry"}
		}
		if err := audit.Record(ctx, tx, audit.Entry{OrganizationID: old.orgID, PrincipalID: p.ID, Action: "variable.update", TargetType: "variable", TargetID: old.id,
			Outcome: audit.Success, Details: withValueVersion(varDetails(next, old.workspaceID, p, changed), in, old.valueVersion)}); err != nil {
			return err
		}
		v, err = scanVariable(tx.QueryRow(ctx, `SELECT `+variableColumns+variableFrom+` WHERE v.id = $1`, old.id))
		return err
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, http.StatusOK, v.resource(value), nil)
}

// deleteVariable serves V-4.
func (s *server) deleteVariable(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principal(r)
	v, err := s.variableInPath(ctx, r, auth.UpdateVariables)
	if err != nil {
		fail(w, r, err)
		return
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM variables WHERE id = $1`, v.id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return jsonapi.ErrNotFound
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: v.orgID, PrincipalID: p.ID, Action: "variable.delete", TargetType: "variable", TargetID: v.id,
			Outcome: audit.Success, Details: varDetails(v.Var, v.workspaceID, p, nil)})
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
