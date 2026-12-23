package vcsrun

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/createrate"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/jackc/pgx/v5"
)

// ErrNotLinked is returned for a workspace that is not linked to GitHub:
// runs are started in the UI only on what was pushed to a tracked branch.
var ErrNotLinked = errors.New("vcsrun: the workspace is not linked to a GitHub repository")

// LatestPush is the configuration version of the latest push to a
// workspace's tracked branch that statecairn received,
// the only one a run started in the UI may use.
type LatestPush struct {
	Repo, Branch string // the workspace's link now
	// ConfigVersionID is "" when no push to the workspace has been
	// received.
	ConfigVersionID string
	SHA             string
	ReceivedAt      time.Time
	// Pusher is the login of who pushed the commit, PushRunID the run the
	// push made; "" when unknown. Forced tells it was a forced push.
	Pusher, PushRunID string
	Forced            bool
	// pusherUser is the statecairn user with the pusher's GitHub ID now,
	// disabled or not: one who signed in only after the push still counts
	// as the change's creator.
	pusherUser *string
	// Problem says why a run cannot be started on it; "" when one can.
	Problem string
}

// Latest reads the latest push of workspace wsID. In a transaction it
// should be read under the workspace's row lock.
func Latest(ctx context.Context, q db.Querier, wsID string) (*LatestPush, error) {
	var l LatestPush
	var linkRepo int64
	var linkWorkdir string
	var cvID, status, repo, branch, sha, workdir, errMsg, pushRun, pusher *string
	var cvRepo *int64
	var at *time.Time
	var forced, receiving *bool
	// A version still fetching is being received while its push's event
	// waits to be processed (again); once the event failed or is gone it
	// never will be.
	err := q.QueryRow(ctx, `SELECT v.repo_full_name, v.branch, v.repo_id, v.working_directory,
  cv.id, cv.status, cv.vcs_repo_id, cv.vcs_repo_full_name, cv.vcs_branch, cv.vcs_commit_sha, cv.working_directory, cv.created_at, cv.error_message,
  EXISTS (SELECT 1 FROM github_events e WHERE e.delivery_id = cv.vcs_delivery_id AND e.status = 'pending'),
  pr.id, pr.vcs_sender_login, pr.vcs_forced, (SELECT u.id FROM users u WHERE u.github_id = pr.vcs_sender_id)
FROM workspace_vcs v
LEFT JOIN LATERAL (SELECT * FROM configuration_versions c
  WHERE c.workspace_id = v.workspace_id AND c.source = 'github' AND NOT c.speculative AND c.vcs_pr_number IS NULL
  ORDER BY c.created_at DESC, c.id DESC LIMIT 1) cv ON true
LEFT JOIN LATERAL (SELECT r.id, r.vcs_sender_login, r.vcs_sender_id, r.vcs_forced FROM runs r
  WHERE r.configuration_version_id = cv.id AND r.source = 'github' ORDER BY r.created_at, r.id LIMIT 1) pr ON true
WHERE v.workspace_id = $1`, wsID).Scan(&l.Repo, &l.Branch, &linkRepo, &linkWorkdir,
		&cvID, &status, &cvRepo, &repo, &branch, &sha, &workdir, &at, &errMsg, &receiving, &pushRun, &pusher, &forced, &l.pusherUser)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotLinked
	} else if err != nil {
		return nil, err
	}
	if cvID == nil {
		l.Problem = "statecairn has not received a push to the branch " + l.Branch + " yet."
		return &l, nil
	}
	l.ConfigVersionID, l.SHA, l.ReceivedAt = *cvID, *sha, *at
	if pushRun != nil {
		l.PushRunID, l.Pusher, l.Forced = *pushRun, deref(pusher), forced != nil && *forced
	}
	// The latest push only: an older commit is never used instead, so
	// that newer changes are not skipped.
	switch {
	case *cvRepo != linkRepo || *branch != l.Branch || *workdir != linkWorkdir:
		l.Problem = "The workspace's link to GitHub changed after the latest push was received (" + *repo + ", branch " + *branch +
			"). Push to the branch to start a run."
	case *status == "fetching" && receiving != nil && *receiving:
		l.Problem = "The latest push is still being received; it can be used in a moment."
	case *status == "fetching":
		l.Problem = "The latest push could not be received from GitHub. Push to the branch again (an empty commit will do) to start a run."
	case *status == "errored":
		l.Problem = "The latest push could not be used: " + deref(errMsg) + " Push a fix to the branch."
	case *status == "archived":
		l.Problem = "The configuration of the latest push was deleted after its retention period. Push to the branch (an empty commit will do) to start a run."
	case *status != "uploaded":
		l.Problem = "The latest push cannot be used (" + *status + ")."
	}
	return &l, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Start is a run to start in the UI.
type Start struct {
	WorkspaceID string
	// ConfigVersionID is the latest push the user saw; the run is started
	// only if it is still the latest.
	ConfigVersionID string
	PlanOnly        bool
	// UserID started it; its role was checked by the caller.
	UserID string
	// RunsPerMinute limits the runs the user creates per minute, counted
	// with those created through the API (createrate; negative disables).
	RunsPerMinute int
}

// Refused is a run that cannot be started, for a reason to show the user.
// RunID names the run that is already doing the same, if that is why.
type Refused struct {
	Reason string
	RunID  string
}

func (e *Refused) Error() string { return e.Reason }

// StartFromUI creates the run in the workspace's latest push and returns
// its ID; the caller kicks the queue. It refuses with *Refused, with
// ErrNotLinked, or with *createrate.Limited. The run never applies by
// itself: it waits after its plan for a confirmation or its approvals.
func StartFromUI(ctx context.Context, q db.Querier, s Start) (string, error) {
	var runID string
	err := pgx.BeginFunc(ctx, q, func(tx pgx.Tx) error {
		// Before the workspace's row lock, so that the locks are always
		// taken in the API's order.
		if err := createrate.Check(ctx, tx, s.UserID, createrate.Runs, s.RunsPerMinute); err != nil {
			return err
		}
		var err error
		runID, err = startLatest(ctx, tx, s, "ui")
		return err
	})
	if err != nil {
		return "", err
	}
	return runID, nil
}

// startLatest creates, in tx, a run on the workspace's latest push, for
// the UI (source "ui") or a drift check (source "drift", by the system,
// on whatever push is the latest). It refuses with
// *Refused, or with ErrNotLinked.
func startLatest(ctx context.Context, tx pgx.Tx, s Start, source string) (string, error) {
	ws, err := queue.LockWorkspace(ctx, tx, s.WorkspaceID)
	if err != nil {
		return "", err
	}
	if ws.ExecutionMode != "remote" {
		return "", &Refused{Reason: "The workspace uses local execution, so runs cannot be started here."}
	}
	l, err := Latest(ctx, tx, s.WorkspaceID)
	if err != nil {
		return "", err
	}
	switch {
	case l.Problem != "":
		return "", &Refused{Reason: l.Problem}
	case source == "ui" && l.ConfigVersionID != s.ConfigVersionID:
		return "", &Refused{Reason: "A newer push was received after this page was opened. Reload the page and check the commit."}
	}
	// Read again under a share lock: the reconciler may be archiving it.
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM configuration_versions WHERE id = $1 FOR SHARE`, l.ConfigVersionID).Scan(&status); err != nil {
		return "", err
	}
	if status != "uploaded" {
		return "", &Refused{Reason: "The configuration of the latest push can no longer be used." + reload(source)}
	}
	// One unfinished run of a kind per version: a second click, or a
	// push's run that still waits for its confirmation.
	var other string
	err = tx.QueryRow(ctx, `SELECT id FROM runs WHERE configuration_version_id = $1 AND plan_only = $2 AND status NOT IN `+queue.FinalStatuses+`
ORDER BY created_at DESC LIMIT 1`, l.ConfigVersionID, s.PlanOnly).Scan(&other)
	if err == nil {
		return "", &Refused{Reason: "A run of this kind on this commit has not finished yet: " + other +
			". " + waitFor(source), RunID: other}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}

	what := "plan and apply"
	if s.PlanOnly {
		what = "plan only"
	}
	message := fmt.Sprintf("Started from the UI (%s) at %s (%.7s)", what, l.Branch, l.SHA)
	if source == "drift" {
		message = fmt.Sprintf("Drift check at %s (%.7s)", l.Branch, l.SHA)
	}
	// AutoApply is left nil: the run never applies by itself.
	created, err := queue.CreateRun(ctx, tx, ws, queue.NewRun{
		ConfigVersionID: l.ConfigVersionID, Source: source, Message: message, Kind: runs.Kind{PlanOnly: s.PlanOnly},
		CreatedBy: s.UserID, SenderUserID: l.pusherUser,
	})
	if err != nil {
		return "", err
	}
	var required *int
	if created.Policy != nil {
		required = &created.Policy.Required
	}
	return created.ID, audit.Record(ctx, tx, audit.Entry{OrganizationID: ws.OrganizationID, PrincipalID: s.UserID, Action: "run.create",
		TargetType: "run", TargetID: created.ID, Outcome: audit.Success,
		Details: map[string]any{"via": source, "workspace_id": s.WorkspaceID, "configuration_version_id": l.ConfigVersionID,
			"commit_sha": l.SHA, "plan_only": s.PlanOnly, "status": string(created.Status), "approvals_required": required}})
}

// reload and waitFor end a refusal's reason for whom reads it: the user
// who clicked, or the owners reading a skipped drift check.
func reload(source string) string {
	if source == "drift" {
		return " The next check tries again."
	}
	return " Reload the page."
}

func waitFor(source string) string {
	if source == "drift" {
		return "The next check tries again once it has finished."
	}
	return "Confirm, discard or wait for it before starting another."
}
