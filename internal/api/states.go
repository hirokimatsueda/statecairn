package api

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/capability"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/maintenance"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// State versions: compat S-4 to S-8

const (
	// maxStateVersionRequest bounds the creation request, which carries the
	// outputs (json-state-outputs) but not the State itself.
	maxStateVersionRequest = 4 << 20
	// urlLifetime is the lifetime of upload and download URLs.
	urlLifetime = 15 * time.Minute
	maxLineage  = 128
	// maxSerial bounds the declared serial, so that nobody can declare the
	// largest one and leave no greater serial for anyone else.
	// Terraform starts at 1 and adds one per write.
	maxSerial = int64(1) << 53
)

var md5Pattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

var errNoStorage = &jsonapi.Error{Status: http.StatusServiceUnavailable, Title: "service unavailable", Detail: "state storage is not configured"}

type stateVersionAttrs struct {
	CreatedAt          string  `json:"created-at"`
	Status             string  `json:"status"`
	Serial             int64   `json:"serial"`
	Size               int64   `json:"size"`
	ResourcesProcessed bool    `json:"resources-processed"`
	DownloadURL        *string `json:"hosted-state-download-url"`
	JSONDownloadURL    *string `json:"hosted-json-state-download-url"`
	UploadURL          *string `json:"hosted-state-upload-url"`
	JSONUploadURL      *string `json:"hosted-json-state-upload-url"`
}

type stateVersionRow struct {
	id, workspaceID, orgID string
	serial                 int64
	status                 string
	size                   *int64
	createdAt              time.Time
}

const stateVersionColumns = `sv.id, sv.workspace_id, w.organization_id, sv.serial, sv.status, sv.state_size, sv.created_at`

func scanStateVersion(row pgx.Row) (stateVersionRow, error) {
	var v stateVersionRow
	err := row.Scan(&v.id, &v.workspaceID, &v.orgID, &v.serial, &v.status, &v.size, &v.createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, jsonapi.ErrNotFound
	}
	return v, err
}

func (s *server) capabilityURL(token string) *string {
	u := s.publicURL + capability.Path(token)
	return &u
}

// stateVersionResource renders v. A finalized version gets a download URL
// when the caller may read State bodies (write, A5); upload URLs are only
// given on creation (docs/reference/compat-matrix.md §3, S-6 to S-8).
func (s *server) stateVersionResource(r *http.Request, v stateVersionRow, role auth.Role, uploads [2]string) (jsonapi.Resource, error) {
	a := stateVersionAttrs{
		CreatedAt:          v.createdAt.UTC().Format(time.RFC3339),
		Status:             v.status,
		Serial:             v.serial,
		ResourcesProcessed: v.status == "finalized",
	}
	if v.size != nil {
		a.Size = *v.size
	}
	if uploads[0] != "" {
		a.UploadURL, a.JSONUploadURL = s.capabilityURL(uploads[0]), s.capabilityURL(uploads[1])
	}
	if v.status == "finalized" && auth.Allows(role, auth.ReadSensitive) {
		token, err := capability.Issue(r.Context(), s.db, capability.StateDownload, v.id, urlLifetime, principal(r).ID)
		if err != nil {
			return jsonapi.Resource{}, err
		}
		a.DownloadURL = s.capabilityURL(token)
	}
	ids, _, err := s.outputRows(r, v.id)
	if err != nil {
		return jsonapi.Resource{}, err
	}
	outputs := make([]jsonapi.ResourceID, len(ids))
	for i, id := range ids {
		outputs[i] = jsonapi.ResourceID{Type: "state-version-outputs", ID: id}
	}
	return jsonapi.Resource{
		Type:       "state-versions",
		ID:         v.id,
		Attributes: a,
		Relationships: map[string]jsonapi.Relationship{
			"run":     jsonapi.ToOne("runs", ""),
			"outputs": jsonapi.ToMany(outputs),
		},
	}, nil
}

func (s *server) writeStateVersion(w http.ResponseWriter, r *http.Request, status int, v stateVersionRow, role auth.Role, uploads [2]string) {
	res, err := s.stateVersionResource(r, v, role, uploads)
	if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, status, res, nil)
}

// createStateVersion serves S-6. The caller must hold the workspace's lock
// (State Versions API), the serial must be greater than any kept version's
// (also with force), and only the upload path is supported: the
// State itself comes by S-7.
func (s *server) createStateVersion(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	p := principal(r)
	role, err := s.authorizeWorkspace(ctx, p, auth.LockWorkspace, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	if s.states == nil {
		fail(w, r, errNoStorage)
		return
	}
	var attrs map[string]json.RawMessage
	rr, err := jsonapi.DecodeResource(w, r, "state-versions", maxStateVersionRequest, &attrs)
	if err != nil {
		fail(w, r, err)
		return
	}
	var in struct {
		Serial  *int64  `json:"serial"`
		MD5     *string `json:"md5"`
		Lineage *string `json:"lineage"`
		Force   *bool   `json:"force"`
		Outputs *string `json:"json-state-outputs"`
	}
	for k, v := range attrs {
		var dst any
		switch k {
		case "serial":
			dst = &in.Serial
		case "md5":
			dst = &in.MD5
		case "lineage":
			dst = &in.Lineage
		case "force":
			dst = &in.Force
		case "json-state-outputs":
			dst = &in.Outputs
		case "state", "json-state":
			fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "unsupported attribute", Detail: k + " must be uploaded to the upload URL"})
			return
		default:
			fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "unsupported attribute", Detail: k})
			return
		}
		if err := json.Unmarshal(v, dst); err != nil {
			fail(w, r, &jsonapi.Error{Status: http.StatusBadRequest, Title: "invalid attributes"})
			return
		}
	}
	if len(rr.Relationships) > 0 {
		// The run relationship comes with remote execution.
		fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "unsupported relationship"})
		return
	}
	lineage := ""
	if in.Lineage != nil {
		lineage = *in.Lineage
	}
	switch {
	case in.Serial == nil || *in.Serial < 0 || *in.Serial >= maxSerial:
		err = &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: "serial must be a non-negative integer below 2^53"}
	case in.MD5 == nil || !md5Pattern.MatchString(*in.MD5):
		err = &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: "md5 must be 32 lowercase hexadecimal digits"}
	case len(lineage) > maxLineage:
		err = &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: "lineage is too long"}
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	sum, _ := hex.DecodeString(*in.MD5)
	force := in.Force != nil && *in.Force
	// The outputs are sealed together, even when there are none, so that
	// every version costs the same KMS calls.
	outputs, values := []outputMeta(nil), []byte("{}")
	if in.Outputs != nil {
		if outputs, values, err = parseStateOutputs(*in.Outputs); err != nil {
			fail(w, r, err)
			return
		}
	}

	svID := id.New("sv")
	// The outputs are sealed before the transaction, so that no row lock or
	// database connection is held while KMS answers.
	var orgID string
	if err := s.db.QueryRow(ctx, `SELECT organization_id FROM workspaces WHERE id = $1`, wsID).Scan(&orgID); err != nil {
		fail(w, r, err)
		return
	}
	sealed, err := s.states.SealOutputs(ctx, orgID, wsID, svID, values)
	if err != nil {
		fail(w, r, err)
		return
	}
	var v stateVersionRow
	var uploads [2]string
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var kind, holder *string
		if err := tx.QueryRow(ctx, `SELECT locked_by_kind, locked_by_id FROM workspaces WHERE id = $1 AND organization_id = $2 FOR UPDATE`, wsID, orgID).
			Scan(&kind, &holder); err != nil {
			return err
		}
		if kind == nil || *kind != "principal" || *holder != p.ID {
			return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the workspace must be locked by you to create a state version"}
		}
		// A pending version left by an interrupted upload is the caller's
		// own: it was created under a lock the caller now holds, and a
		// force unlock discards pending versions. Creating a new version
		// replaces it, so the caller can retry without an admin.
		tag, err := tx.Exec(ctx, `UPDATE state_versions SET status = 'discarded' WHERE workspace_id = $1 AND status = 'pending'`, wsID)
		if err != nil {
			return err
		}
		discarded := tag.RowsAffected()
		var current int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(serial), -1) FROM state_versions WHERE workspace_id = $1 AND status <> 'discarded'`, wsID).Scan(&current); err != nil {
			return err
		}
		if *in.Serial <= current {
			return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the serial must be greater than the serial of the current state"}
		}
		err = tx.QueryRow(ctx, `INSERT INTO state_versions (id, workspace_id, serial, lineage, md5, created_by, outputs_ciphertext)
VALUES ($1, $2, $3, $4, $5, $6, $8) RETURNING id, workspace_id, $7::text, serial, status, state_size, created_at`,
			svID, wsID, *in.Serial, lineage, sum, p.ID, orgID, sealed).
			Scan(&v.id, &v.workspaceID, &v.orgID, &v.serial, &v.status, &v.size, &v.createdAt)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the serial must be greater than the serial of the current state"}
		} else if err != nil {
			return err
		}
		for _, o := range outputs {
			if _, err := tx.Exec(ctx, `INSERT INTO state_version_outputs (id, state_version_id, name, sensitive, detailed_type) VALUES ($1, $2, $3, $4, $5)`,
				id.New("wsout"), svID, o.name, o.sensitive, o.typ); err != nil {
				return err
			}
		}
		for i, k := range []capability.Kind{capability.StateUpload, capability.JSONStateUpload} {
			if uploads[i], err = capability.Issue(ctx, tx, k, svID, urlLifetime, p.ID); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: p.ID, Action: "state_version.create", TargetType: "state_version", TargetID: svID,
			Outcome: audit.Success, Details: map[string]any{"workspace_id": wsID, "serial": *in.Serial, "force": force, "token_id": p.TokenID, "discarded_pending": discarded},
		})
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	s.writeStateVersion(w, r, http.StatusCreated, v, role, uploads)
}

// getStateVersion serves S-8.
func (s *server) getStateVersion(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v, err := scanStateVersion(s.db.QueryRow(ctx, `SELECT `+stateVersionColumns+`
FROM state_versions sv JOIN workspaces w ON w.id = sv.workspace_id WHERE sv.id = $1`, r.PathValue("id")))
	if err != nil {
		fail(w, r, err)
		return
	}
	role, err := auth.AuthorizeRole(ctx, s.db, principal(r), auth.ReadWorkspace, v.workspaceID)
	if err != nil {
		fail(w, r, err)
		return
	}
	s.writeStateVersion(w, r, http.StatusOK, v, role, [2]string{})
}

// currentStateVersion serves S-4: the workspace's newest finalized
// version, or 404, which the CLI takes as an empty State.
func (s *server) currentStateVersion(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	role, err := auth.AuthorizeRole(ctx, s.db, principal(r), auth.ReadWorkspace, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	v, err := scanStateVersion(s.db.QueryRow(ctx, `SELECT `+stateVersionColumns+`
FROM workspaces w JOIN state_versions sv ON sv.id = w.current_state_version_id WHERE w.id = $1`, wsID))
	if err != nil {
		fail(w, r, err)
		return
	}
	s.writeStateVersion(w, r, http.StatusOK, v, role, [2]string{})
}

// uploadObject serves S-7 and R-2: the CLI PUTs the State or the JSON
// State to the URL from S-6, or a configuration archive to the URL from
// R-1, without a Bearer token. The URL's token decides what the body is
// and where it goes; it works once.
func (s *server) uploadObject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.states == nil {
		fail(w, r, errNoStorage)
		return
	}
	// Reserve memory before the URL is used up, so that a refusal for
	// lack of room leaves the URL usable for a retry. The CLI sends
	// Content-Length; without it, the most a body may be is reserved.
	limit := int64(statestore.MaxObject)
	if r.ContentLength >= 0 && r.ContentLength < limit {
		limit = r.ContentLength
	}
	if !s.bodies.tryAcquire(2 * limit) {
		fail(w, r, errBusy)
		return
	}
	defer s.bodies.release(2 * limit)
	g, err := capability.Redeem(ctx, s.db, r.PathValue("token"), capability.StateUpload, capability.JSONStateUpload, capability.ConfigUpload)
	if errors.Is(err, capability.ErrInvalid) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	if g.Kind == capability.ConfigUpload {
		s.uploadConfig(w, r, g, limit)
		return
	}
	// A State upload URL is made before maintenance mode may be turned on
	// and lives for urlLifetime, so the State is refused here too, not
	// only when the version is created. The URL
	// is used up; the pending version stays until the lock is released.
	// The transaction below checks again, under the shared lock.
	if on, err := maintenance.Enabled(ctx, s.db); err != nil {
		fail(w, r, err)
		return
	} else if on {
		s.refuseInMaintenance(w, r, g.CreatedFor, map[string]any{"route": r.Pattern, "id": g.Target})
		return
	}
	var orgID, wsID, status string
	var want []byte
	var justFinalized bool
	err = s.db.QueryRow(ctx, `SELECT w.organization_id, sv.workspace_id, sv.status, sv.md5,
  coalesce(sv.finalized_at > now() - interval '1 minute', false)
FROM state_versions sv JOIN workspaces w ON w.id = sv.workspace_id WHERE sv.id = $1`, g.Target).Scan(&orgID, &wsID, &status, &want, &justFinalized)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(w, r, &jsonapi.Error{Status: http.StatusRequestEntityTooLarge, Title: "request body too large"})
			return
		}
		fail(w, r, &jsonapi.Error{Status: http.StatusBadRequest, Title: "could not read request body"})
		return
	}
	kind := statestore.State
	if g.Kind == capability.JSONStateUpload {
		kind = statestore.JSONState
	}
	// The State only while pending. The JSON State while pending or just
	// after: the CLI sends both at once, so the State may finalize the
	// version first.
	accept := status == "pending" || (kind == statestore.JSONState && status == "finalized" && justFinalized)
	if !accept {
		fail(w, r, &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the state version does not accept this upload"})
		return
	}
	if kind == statestore.State {
		// The body is not parsed; matching the MD5 the CLI declared stands
		// in for checking the serial inside it.
		if got := md5.Sum(body); !bytes.Equal(got[:], want) {
			fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid state", Detail: "the body does not match the declared md5"})
			return
		}
	}
	// With the body in hand and the URL used up, finish even if the client
	// goes away, so that the version is not left pending for nothing.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := s.states.Put(ctx, statestore.Object{Org: orgID, Workspace: wsID, ID: g.Target, Kind: kind}, body); err != nil {
		fail(w, r, err)
		return
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		// Turned on since the check above: refused, not audited (the
		// entry would be rolled back with the rest).
		if on, err := maintenance.EnabledShared(ctx, tx); err != nil {
			return err
		} else if on {
			return errMaintenance
		}
		if kind == statestore.JSONState {
			// Counted for safe delete; NULL when the
			// document cannot be counted.
			var managed *int
			if n, ok := statestore.CountManagedResources(body); ok {
				managed = &n
			}
			if _, err := tx.Exec(ctx, `UPDATE state_versions SET has_json_state = true, managed_resources = $2 WHERE id = $1`, g.Target, managed); err != nil {
				return err
			}
		} else {
			tag, err := tx.Exec(ctx, `UPDATE state_versions SET status = 'finalized', finalized_at = now(), state_size = $2
WHERE id = $1 AND status = 'pending'`, g.Target, len(body))
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the state version does not accept this upload"}
			}
			if _, err := tx.Exec(ctx, `UPDATE workspaces SET current_state_version_id = $2, updated_at = now() WHERE id = $1`, wsID, g.Target); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: g.CreatedFor, Action: "state_version.upload", TargetType: "state_version", TargetID: g.Target,
			Outcome: audit.Success, Details: map[string]any{"kind": string(kind), "bytes": len(body)},
		})
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// downloadState serves S-5. The CLI sends its Bearer token to this URL
// too, and both are required: the URL's token names the version, and the
// caller must be allowed to read State bodies of its workspace (write, A5).
// Every download is audited.
func (s *server) downloadState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.states == nil {
		fail(w, r, errNoStorage)
		return
	}
	g, err := capability.Redeem(ctx, s.db, r.PathValue("token"), capability.StateDownload)
	if errors.Is(err, capability.ErrInvalid) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	var orgID, wsID string
	var size int64
	err = s.db.QueryRow(ctx, `SELECT w.organization_id, sv.workspace_id, coalesce(sv.state_size, $2) FROM state_versions sv JOIN workspaces w ON w.id = sv.workspace_id
WHERE sv.id = $1 AND sv.status = 'finalized'`, g.Target, int64(statestore.MaxObject)).Scan(&orgID, &wsID, &size)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	p := principal(r)
	if _, err := s.authorizeWorkspace(ctx, p, auth.ReadSensitive, wsID); err != nil {
		fail(w, r, err)
		return
	}
	// The sealed and the opened copy are held at once.
	if !s.bodies.tryAcquire(2 * size) {
		fail(w, r, errBusy)
		return
	}
	defer s.bodies.release(2 * size)
	body, err := s.states.Get(ctx, statestore.Object{Org: orgID, Workspace: wsID, ID: g.Target, Kind: statestore.State})
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := audit.Record(ctx, s.db, audit.Entry{
		OrganizationID: orgID, PrincipalID: p.ID, Action: "state_version.download", TargetType: "state_version", TargetID: g.Target,
		Outcome: audit.Success, Details: map[string]any{"workspace_id": wsID, "token_id": p.TokenID},
	}); err != nil {
		fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
