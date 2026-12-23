package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/capability"
	"github.com/hirokimatsueda/statecairn/internal/configarchive"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
)

// Configuration versions: compat R-1 to R-3.

type configVersionAttrs struct {
	AutoQueueRuns    bool            `json:"auto-queue-runs"`
	Error            *string         `json:"error"`
	ErrorMessage     *string         `json:"error-message"`
	Source           string          `json:"source"`
	Speculative      bool            `json:"speculative"`
	Provisional      bool            `json:"provisional"`
	Status           string          `json:"status"`
	StatusTimestamps json.RawMessage `json:"status-timestamps"`
	UploadURL        *string         `json:"upload-url"`
}

type configVersionRow struct {
	id, workspaceID, orgID, status string
	speculative, provisional       bool
	errorMessage                   *string
}

const configVersionColumns = `cv.id, cv.workspace_id, w.organization_id, cv.status, cv.speculative, cv.provisional, cv.error_message`

func scanConfigVersion(row pgx.Row) (configVersionRow, error) {
	var v configVersionRow
	err := row.Scan(&v.id, &v.workspaceID, &v.orgID, &v.status, &v.speculative, &v.provisional, &v.errorMessage)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, jsonapi.ErrNotFound
	}
	return v, err
}

// configVersionResource renders v. The upload URL is only given on
// creation; afterwards it is hidden (Configuration Versions API). The
// status timestamps stay empty, as in the documentation's example: their
// keys are not documented, and the CLI does not read them. error
// stays null: its values are not documented either; error-message says
// why an upload was refused.
func (s *server) configVersionResource(v configVersionRow, uploadToken string) jsonapi.Resource {
	a := configVersionAttrs{
		Source:           "tfe-api",
		Speculative:      v.speculative,
		Provisional:      v.provisional,
		Status:           v.status,
		StatusTimestamps: json.RawMessage(`{}`),
		ErrorMessage:     v.errorMessage,
	}
	if uploadToken != "" {
		a.UploadURL = s.capabilityURL(uploadToken)
	}
	return jsonapi.Resource{
		Type:       "configuration-versions",
		ID:         v.id,
		Attributes: a,
		Relationships: map[string]jsonapi.Relationship{
			"ingress-attributes": jsonapi.ToOne("ingress-attributes", ""),
		},
	}
}

// createConfigurationVersion serves R-1. Speculative versions (plan
// without -out) need the plan role; the others can lead to an apply and
// need write. auto-queue-runs must be false, as the
// CLI always sends: runs are not queued on upload.
func (s *server) createConfigurationVersion(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	p := principal(r)
	var in struct {
		AutoQueueRuns *bool `json:"auto-queue-runs"`
		Speculative   *bool `json:"speculative"`
		Provisional   *bool `json:"provisional"`
	}
	// Check that the workspace is visible before reading the body, so that
	// an unknown workspace is 404 whatever the body.
	if _, err := auth.AuthorizeRole(ctx, s.db, p, auth.ReadWorkspace, wsID); err != nil {
		fail(w, r, err)
		return
	}
	if _, err := jsonapi.DecodeResource(w, r, "configuration-versions", maxRequestBody, &in); err != nil {
		fail(w, r, err)
		return
	}
	speculative := in.Speculative != nil && *in.Speculative
	provisional := in.Provisional != nil && *in.Provisional
	perm := auth.QueueApply
	if speculative {
		perm = auth.QueuePlan
	}
	if _, err := s.authorizeWorkspace(ctx, p, perm, wsID); err != nil {
		fail(w, r, err)
		return
	}
	switch {
	case in.AutoQueueRuns == nil || *in.AutoQueueRuns:
		// The documented default is true.
		fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: "auto-queue-runs is not supported; set it to false and create the run"})
		return
	case speculative && provisional:
		fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: "a configuration version cannot be both speculative and provisional"})
		return
	}
	if s.states == nil {
		fail(w, r, errNoStorage)
		return
	}
	cvID := id.New("cv")
	var v configVersionRow
	var token string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if err := checkRate(ctx, tx, p, rateConfigVersions, s.createLimits.ConfigVersions); err != nil {
			return err
		}
		var mode string
		var linked bool
		if err := tx.QueryRow(ctx, `SELECT organization_id, execution_mode, EXISTS (SELECT 1 FROM workspace_vcs WHERE workspace_id = w.id)
FROM workspaces w WHERE id = $1`, wsID).Scan(&v.orgID, &mode, &linked); err != nil {
			return err
		}
		if mode != "remote" {
			return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the workspace uses local execution"}
		}
		// Only merged code is applied in a workspace linked to GitHub;
		// the CLI refuses on its own, the server too.
		if linked && !speculative {
			return errLinked
		}
		if _, err := tx.Exec(ctx, `INSERT INTO configuration_versions (id, workspace_id, speculative, provisional, created_by) VALUES ($1, $2, $3, $4, $5)`,
			cvID, wsID, speculative, provisional, p.ID); err != nil {
			return err
		}
		var err error
		if token, err = capability.Issue(ctx, tx, capability.ConfigUpload, cvID, urlLifetime, p.ID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: v.orgID, PrincipalID: p.ID, Action: "configuration_version.create", TargetType: "configuration_version", TargetID: cvID,
			Outcome: audit.Success, Details: map[string]any{"workspace_id": wsID, "speculative": speculative, "provisional": provisional, "token_id": p.TokenID},
		})
	})
	if s.refuseRate(w, r, err, "configuration_version.create", wsID) {
		return
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	v.id, v.workspaceID, v.status, v.speculative, v.provisional = cvID, wsID, "pending", speculative, provisional
	jsonapi.WriteResource(w, http.StatusCreated, s.configVersionResource(v, token), nil)
}

// getConfigurationVersion serves R-3, which the CLI polls until the status
// is uploaded.
func (s *server) getConfigurationVersion(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v, err := scanConfigVersion(s.db.QueryRow(ctx, `SELECT `+configVersionColumns+`
FROM configuration_versions cv JOIN workspaces w ON w.id = cv.workspace_id WHERE cv.id = $1`, r.PathValue("id")))
	if err != nil {
		fail(w, r, err)
		return
	}
	if _, err := auth.AuthorizeRole(ctx, s.db, principal(r), auth.ReadWorkspace, v.workspaceID); err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, http.StatusOK, s.configVersionResource(v, ""), nil)
}

// uploadConfig serves R-2 for a redeemed cv_upload token. The archive is
// checked, sealed and stored before answering, so a refusal reaches
// the CLI as a 4xx with its reason: the CLI does not stop on errored and
// would only time out. Refusals are never 5xx, which the CLI retries
// against the used-up URL. limit is the body size reserved by the caller.
func (s *server) uploadConfig(w http.ResponseWriter, r *http.Request, g capability.Grant, limit int64) {
	ctx := r.Context()
	var orgID, wsID, status string
	err := s.db.QueryRow(ctx, `SELECT w.organization_id, cv.workspace_id, cv.status
FROM configuration_versions cv JOIN workspaces w ON w.id = cv.workspace_id WHERE cv.id = $1`, g.Target).Scan(&orgID, &wsID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	if status != "pending" {
		fail(w, r, &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the configuration version does not accept an upload"})
		return
	}
	// From here on the URL is used up: every outcome is recorded on the
	// version, also when the client goes away.
	done := context.WithoutCancel(ctx)
	refuse := func(apiErr *jsonapi.Error, reason string) {
		s.configErrored(done, orgID, g, reason, apiErr.Detail)
		fail(w, r, apiErr)
	}
	readLimit := min(limit, s.archiveLimits.MaxCompressed)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, readLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			refuse(&jsonapi.Error{Status: http.StatusRequestEntityTooLarge, Title: "request body too large",
				Detail: "the configuration archive is larger than the limit"}, "too_large")
			return
		}
		refuse(&jsonapi.Error{Status: http.StatusBadRequest, Title: "could not read request body",
			Detail: "the upload was interrupted"}, "interrupted")
		return
	}
	sum, err := configarchive.Inspect(bytes.NewReader(body), s.archiveLimits)
	if err != nil {
		var re *configarchive.RejectError
		switch {
		case errors.Is(err, configarchive.ErrTooLarge):
			refuse(&jsonapi.Error{Status: http.StatusRequestEntityTooLarge, Title: "request body too large",
				Detail: "the configuration archive is larger than the limit"}, "too_large")
		case errors.As(err, &re):
			refuse(&jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid configuration archive", Detail: re.Error()}, "rejected")
		default:
			refuse(&jsonapi.Error{Status: http.StatusBadRequest, Title: "could not read request body",
				Detail: "the upload was interrupted"}, "interrupted")
		}
		return
	}
	digest := sha256.Sum256(body)
	ctx, cancel := context.WithTimeout(done, time.Minute)
	defer cancel()
	obj := statestore.Object{Org: orgID, Workspace: wsID, ID: g.Target, Kind: statestore.Config}
	key, _ := obj.Key()
	if err := s.states.Put(ctx, obj, body); err != nil {
		s.configErrored(ctx, orgID, g, "storage", "the configuration could not be stored")
		fail(w, r, err)
		return
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE configuration_versions SET status = 'uploaded', object_key = $2, size_bytes = $3, sha256 = $4, updated_at = now()
WHERE id = $1 AND status = 'pending'`, g.Target, key, len(body), digest[:])
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the configuration version does not accept an upload"}
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: g.CreatedFor, Action: "configuration_version.upload", TargetType: "configuration_version", TargetID: g.Target,
			Outcome: audit.Success, Details: map[string]any{"bytes": len(body), "entries": sum.Entries},
		})
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// configErrored marks a pending version errored with message, which is
// shown to the uploader (entry names in it are sanitized by
// configarchive), and audits the outcome with only its reason code: a
// refused archive is denied, a storage failure an error.
func (s *server) configErrored(ctx context.Context, orgID string, g capability.Grant, reason, message string) {
	outcome := audit.Denied
	if reason == "storage" {
		outcome = audit.Error
	}
	if len(message) > 1024 {
		message = message[:1024]
		for !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE configuration_versions SET status = 'errored', error_message = $2, updated_at = now()
WHERE id = $1 AND status = 'pending'`, g.Target, message); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: g.CreatedFor, Action: "configuration_version.upload", TargetType: "configuration_version", TargetID: g.Target,
			Outcome: outcome, Details: map[string]any{"reason": reason},
		})
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "configuration version could not be marked errored", "configuration_version", g.Target, "err", err)
	}
}
