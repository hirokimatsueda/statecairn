package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/jackc/pgx/v5"
)

// maxLockReason bounds the stored reason. The CLI sends "Locked by
// Terraform" (compat S-1).
const maxLockReason = 256

// Lock errors. go-tfe tells the 409 answers to unlock apart by these
// phrases in the error detail (tfe:tfe.go:1063-1080): "is locked by User",
// "is locked by Team" and "is locked by Run" name who holds the lock; any
// other 409 means the workspace was not locked.
var (
	errAlreadyLocked   = &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the workspace is already locked"}
	errAlreadyUnlocked = &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the workspace is already unlocked"}
	// errUploadPending is not a 409: go-tfe recognizes this phrase only in
	// other failures (tfe:workspace.go:1240-1245), and Terraform retries
	// the unlock only on that error.
	errUploadPending = &jsonapi.Error{Status: http.StatusServiceUnavailable, Title: "service unavailable",
		Detail: "unable to unlock: the latest state version is still pending"}
)

func errLockedBy(kind, holder string) error {
	who := "User"
	switch {
	case kind == "run":
		who = "Run"
	case strings.HasPrefix(holder, "team-"):
		who = "Team"
	}
	return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the workspace is locked by " + who}
}

// lockWorkspace serves S-1. The lock belongs to the calling principal (the
// user or team that owns the token), who alone may unlock it normally and
// create state versions while it is held.
func (s *server) lockWorkspace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	p := principal(r)
	role, err := s.authorizeWorkspace(ctx, p, auth.LockWorkspace, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	reason, err := readLockReason(w, r)
	if err != nil {
		fail(w, r, err)
		return
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var orgID string
		err := tx.QueryRow(ctx, `UPDATE workspaces
SET locked_by_kind = 'principal', locked_by_id = $2, locked_reason = $3, locked_at = now(), updated_at = now()
WHERE id = $1 AND locked_by_kind IS NULL RETURNING organization_id`, wsID, p.ID, reason).Scan(&orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errAlreadyLocked
		} else if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: p.ID, Action: "workspace.lock", TargetType: "workspace", TargetID: wsID,
			Outcome: audit.Success, Details: map[string]any{"token_id": p.TokenID},
		})
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	s.writeWorkspace(w, r, http.StatusOK, wsID, role)
}

// unlockWorkspace serves S-2: only the principal holding the lock may
// release it this way.
func (s *server) unlockWorkspace(w http.ResponseWriter, r *http.Request) {
	s.unlock(w, r, false)
}

// forceUnlockWorkspace serves S-3, for admins, whoever holds the lock.
func (s *server) forceUnlockWorkspace(w http.ResponseWriter, r *http.Request) {
	s.unlock(w, r, true)
}

func (s *server) unlock(w http.ResponseWriter, r *http.Request, force bool) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	p := principal(r)
	perm, action := auth.LockWorkspace, "workspace.unlock"
	if force {
		perm, action = auth.AdminWorkspace, "workspace.force_unlock"
	}
	role, err := s.authorizeWorkspace(ctx, p, perm, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var orgID string
		var kind, holder *string
		err := tx.QueryRow(ctx, `SELECT organization_id, locked_by_kind, locked_by_id FROM workspaces WHERE id = $1 FOR UPDATE`, wsID).
			Scan(&orgID, &kind, &holder)
		if err != nil {
			return err
		}
		if kind == nil {
			return errAlreadyUnlocked
		}
		if !force && (*kind != "principal" || *holder != p.ID) {
			return errLockedBy(*kind, *holder)
		}
		// A run's lock is not force-unlocked: the run would go on writing
		// State next to whoever unlocked it. Canceling the run
		// releases it.
		if force && *kind == "run" {
			return errLockedBy(*kind, *holder)
		}
		// A pending state version (created, State not yet uploaded) blocks
		// a normal unlock; a force unlock discards it, so that an admin can
		// recover from an interrupted upload.
		discarded := int64(0)
		if force {
			tag, err := tx.Exec(ctx, `UPDATE state_versions SET status = 'discarded' WHERE workspace_id = $1 AND status = 'pending'`, wsID)
			if err != nil {
				return err
			}
			discarded = tag.RowsAffected()
		} else {
			var pending bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM state_versions WHERE workspace_id = $1 AND status = 'pending')`, wsID).Scan(&pending); err != nil {
				return err
			}
			if pending {
				return errUploadPending
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces
SET locked_by_kind = NULL, locked_by_id = NULL, locked_reason = '', locked_at = NULL, updated_at = now()
WHERE id = $1`, wsID); err != nil {
			return err
		}
		details := map[string]any{"token_id": p.TokenID}
		if force {
			details["previous_holder_kind"] = *kind
			details["previous_holder_id"] = *holder
			details["discarded_state_versions"] = discarded
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: p.ID, Action: action, TargetType: "workspace", TargetID: wsID,
			Outcome: audit.Success, Details: details,
		})
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	s.writeWorkspace(w, r, http.StatusOK, wsID, role)
}

// readLockReason reads the optional reason of S-1. go-tfe sends it as a
// JSON:API document without a resource type (WorkspaceLockOptions has no
// primary tag), so only data.attributes.reason is read and the type is not
// checked. An empty body means no reason.
func readLockReason(w http.ResponseWriter, r *http.Request) (string, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return "", &jsonapi.Error{Status: http.StatusRequestEntityTooLarge, Title: "request body too large"}
		}
		return "", &jsonapi.Error{Status: http.StatusBadRequest, Title: "could not read request body"}
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return "", nil
	}
	var doc struct {
		Data *struct {
			Attributes struct {
				Reason *string `json:"reason"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Data == nil {
		return "", &jsonapi.Error{Status: http.StatusBadRequest, Title: "malformed JSON:API document"}
	}
	reason := doc.Data.Attributes.Reason
	if reason == nil {
		return "", nil
	}
	if !utf8.ValidString(*reason) || utf8.RuneCountInString(*reason) > maxLockReason {
		return "", &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: "reason must be valid UTF-8 of at most 256 characters"}
	}
	return *reason, nil
}
