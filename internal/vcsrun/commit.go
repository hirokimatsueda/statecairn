package vcsrun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/configarchive"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
)

// commit is one commit planned in its workspaces: a pull request's head
// (pr > 0, speculative) or a tracked branch's head after a push. The
// repository archive is fetched once, when a workspace first needs it.
type commit struct {
	p           *Processor
	repo        githubapp.Repo
	sha, branch string
	pr          int // 0 for a push
	senderID    int64
	senderLogin string
	senderUser  string // the statecairn user the sender maps to, or ""
	forced      bool
	// delivery is the push's delivery: a push's runs are made once per
	// delivery, so that a branch moved back to a commit applied before is
	// planned again.
	delivery string

	archive []byte
	tooBig  bool
}

func (c *commit) speculative() bool { return c.pr > 0 }

// prNumber is the pull request's number, NULL for a push.
func (c *commit) prNumber() *int {
	if c.pr > 0 {
		return &c.pr
	}
	return nil
}

func (c *commit) message() string {
	switch {
	case c.speculative():
		return fmt.Sprintf("GitHub pull request #%d (%.7s)", c.pr, c.sha)
	case c.forced:
		return fmt.Sprintf("GitHub forced push to %s (%.7s)", c.branch, c.sha)
	}
	return fmt.Sprintf("GitHub push to %s (%.7s)", c.branch, c.sha)
}

func (c *commit) details(more map[string]any) map[string]any {
	d := map[string]any{"source": "github", "repo_id": c.repo.ID, "branch": c.branch, "commit_sha": c.sha,
		"sender_id": c.senderID, "sender_login": c.senderLogin}
	if c.pr > 0 {
		d["pr_number"] = c.pr
	}
	if c.forced {
		d["forced"] = true
	}
	for k, v := range more {
		d[k] = v
	}
	return d
}

func checkName(ws string) string { return "statecairn/" + ws }

// skip reports on a check run why the workspace does not plan the commit,
// and audits it.
func (c *commit) skip(ctx context.Context, t target, reason string) error {
	if _, err := c.p.GitHub.CreateCheckRun(ctx, c.repo, githubapp.CheckRun{Name: checkName(t.wsName), HeadSHA: c.sha,
		Status: githubapp.CheckCompleted, Conclusion: githubapp.ConclusionNeutral, Title: "Not planned", Summary: reason}); err != nil {
		return err
	}
	return audit.Record(ctx, c.p.DB, audit.Entry{OrganizationID: t.orgID, PrincipalID: audit.System, Action: "run.create",
		TargetType: "workspace", TargetID: t.wsID, Outcome: audit.Denied, Details: c.details(map[string]any{"reason": reason})})
}

// skipRepository reports on one check run, for the whole repository, why
// the commit is not planned at all, and audits it.
func (c *commit) skipRepository(ctx context.Context, orgID, reason string) error {
	if _, err := c.p.GitHub.CreateCheckRun(ctx, c.repo, githubapp.CheckRun{Name: "statecairn", HeadSHA: c.sha,
		Status: githubapp.CheckCompleted, Conclusion: githubapp.ConclusionNeutral, Title: "Not planned", Summary: reason}); err != nil {
		return err
	}
	return audit.Record(ctx, c.p.DB, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "run.create",
		TargetType: "github_repository", TargetID: c.repo.FullName, Outcome: audit.Denied, Details: c.details(map[string]any{"reason": reason})})
}

// fetch returns the repository archive of the commit, nil when it is
// larger than the limit.
func (c *commit) fetch(ctx context.Context) ([]byte, error) {
	if c.archive != nil || c.tooBig {
		return c.archive, nil
	}
	data, err := c.p.GitHub.Tarball(ctx, c.repo, c.sha, c.p.Limits.MaxCompressed)
	if errors.Is(err, githubapp.ErrArchiveTooLarge) {
		c.tooBig = true
		return nil, nil
	}
	c.archive = data
	return data, err
}

// plan makes the workspace's run of the commit, once: a run already made
// for it (an event tried again, or delivered twice under two IDs) is not
// made again, only its check run if that is missing. write tells whether
// the pusher may apply in the workspace.
func (c *commit) plan(ctx context.Context, t target, write bool) error {
	p := c.p
	var cvID, cvStatus string
	var runID *string
	var checkRun *int64
	limited := false
	err := pgx.BeginFunc(ctx, p.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, hashint8($2))`, repoLockClass, c.repo.ID); err != nil {
			return err
		}
		// A pull request's commit is planned once; a push once per
		// delivery.
		// Only the event's own run: runs started in the UI may use the
		// same version.
		err := tx.QueryRow(ctx, `SELECT cv.id, cv.status, r.id, r.check_run_id FROM configuration_versions cv
LEFT JOIN runs r ON r.configuration_version_id = cv.id AND r.source = 'github'
WHERE cv.workspace_id = $1 AND cv.vcs_commit_sha = $2 AND cv.speculative = $3 AND cv.vcs_pr_number IS NOT DISTINCT FROM $4
  AND ($3 OR cv.vcs_delivery_id = $5)
ORDER BY cv.created_at DESC LIMIT 1`, t.wsID, c.sha, c.speculative(), c.prNumber(), c.delivery).Scan(&cvID, &cvStatus, &runID, &checkRun)
		if err == nil {
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if p.RunsPerMinute > 0 {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM configuration_versions WHERE vcs_repo_id = $1 AND created_at > now() - interval '1 minute'`,
				c.repo.ID).Scan(&n); err != nil {
				return err
			}
			if n >= p.RunsPerMinute {
				limited = true
				return nil
			}
		}
		cvID, cvStatus = id.New("cv"), "fetching"
		var delivery *string
		if !c.speculative() {
			delivery = &c.delivery
		}
		if _, err := tx.Exec(ctx, `INSERT INTO configuration_versions (id, workspace_id, status, source, speculative, working_directory, created_by,
  vcs_repo_id, vcs_repo_full_name, vcs_branch, vcs_commit_sha, vcs_pr_number, vcs_delivery_id)
VALUES ($1, $2, 'fetching', 'github', $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			cvID, t.wsID, c.speculative(), t.workdir, audit.System, c.repo.ID, c.repo.FullName, c.branch, c.sha, c.prNumber(), delivery); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: t.orgID, PrincipalID: audit.System, Action: "configuration_version.create",
			TargetType: "configuration_version", TargetID: cvID, Outcome: audit.Success,
			Details: c.details(map[string]any{"workspace_id": t.wsID, "speculative": c.speculative()})})
	})
	switch {
	case err != nil:
		return err
	case limited:
		return c.skip(ctx, t, reasonRateLimit)
	case runID != nil:
		if checkRun == nil {
			return c.report(ctx, t, *runID)
		}
		return nil
	case cvStatus != "fetching":
		return nil // refused before; its check run says why
	}

	data, err := c.fetch(ctx)
	if err != nil {
		return err
	}
	if data == nil {
		return c.refuse(ctx, t, cvID, fmt.Sprintf("The repository archive is larger than the limit of %d bytes.", p.Limits.MaxCompressed))
	}
	config, _, err := configarchive.FromRepository(bytes.NewReader(data), t.workdir, p.Limits)
	var re *configarchive.RejectError
	switch {
	case errors.Is(err, configarchive.ErrTooLarge):
		return c.refuse(ctx, t, cvID, "The configuration is larger than the size limit.")
	case errors.As(err, &re):
		return c.refuse(ctx, t, cvID, re.Error())
	case err != nil:
		return err
	}
	obj := statestore.Object{Org: t.orgID, Workspace: t.wsID, ID: cvID, Kind: statestore.Config}
	key, err := obj.Key()
	if err != nil {
		return err
	}
	if err := p.States.Put(ctx, obj, config); err != nil {
		return err
	}
	digest := sha256.Sum256(config)
	newRun := id.New("run")
	err = pgx.BeginFunc(ctx, p.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE configuration_versions SET status = 'uploaded', object_key = $2, size_bytes = $3, sha256 = $4, updated_at = now()
WHERE id = $1 AND status = 'fetching'`, cvID, key, len(config), digest[:])
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("vcsrun: the configuration version is no longer fetching")
		}
		return c.createRun(ctx, tx, t, cvID, newRun, write)
	})
	if err != nil {
		return err
	}
	p.Queue.Kick()
	if c.speculative() {
		if err := c.cancelOlder(ctx, t, newRun); err != nil {
			return err
		}
	}
	return c.report(ctx, t, newRun)
}

// createRun makes the run in tx, as the API makes one:
// a run that may apply takes its workspace at once when it is free and
// nobody waits before it, and copies the approval policy that applies now.
// A push applies by itself only when the workspace
// asks for it, no policy applies and the pusher may apply here
// (T2).
func (c *commit) createRun(ctx context.Context, tx pgx.Tx, t target, cvID, runID string, write bool) error {
	ws, err := queue.LockWorkspace(ctx, tx, t.wsID)
	if err != nil {
		return err
	}
	kind := runs.Kind{PlanOnly: c.speculative()}
	requested := !kind.PlanOnly && t.applyOnMerge
	var senderUser *string
	if c.senderUser != "" {
		senderUser = &c.senderUser
	}
	created, err := queue.CreateRun(ctx, tx, ws, queue.NewRun{
		ID: runID, ConfigVersionID: cvID, Source: "github", Message: c.message(), Kind: kind,
		AutoApplyRequested: requested,
		AutoApply: func(policy *approval.Policy) (bool, error) {
			return requested && write && policy == nil, nil
		},
		CreatedBy: audit.System, SenderUserID: senderUser,
		VCS: &queue.VCS{InstallationID: c.repo.Installation, RepoID: c.repo.ID, PRNumber: c.prNumber(), CommitSHA: c.sha,
			SenderID: c.senderID, SenderLogin: c.senderLogin, Forced: c.forced},
	})
	if err != nil {
		return err
	}
	var required *int
	if created.Policy != nil {
		required = &created.Policy.Required
	}
	return audit.Record(ctx, tx, audit.Entry{OrganizationID: t.orgID, PrincipalID: audit.System, Action: "run.create",
		TargetType: "run", TargetID: runID, Outcome: audit.Success,
		Details: c.details(map[string]any{"workspace_id": t.wsID, "configuration_version_id": cvID, "plan_only": kind.PlanOnly,
			"status": string(created.Status), "auto_apply_requested": requested, "auto_apply": created.Kind.AutoApply, "sender_may_apply": write,
			"approvals_required": required})})
}

// report creates the run's check run, queued, and records it; Sync moves
// it on with the run.
func (c *commit) report(ctx context.Context, t target, runID string) error {
	cr := checkFor(view{status: runs.PlanQueued})
	cr.Name, cr.HeadSHA, cr.ExternalID, cr.DetailsURL = checkName(t.wsName), c.sha, runID, c.p.runURL(runID)
	checkID, err := c.p.GitHub.CreateCheckRun(ctx, c.repo, cr)
	if err != nil {
		return err
	}
	// The run may have moved on meanwhile; recording the state queued
	// makes the syncer report where it is now.
	_, err = c.p.DB.Exec(ctx, `UPDATE runs SET check_run_id = $2, check_run_state = 'plan_queued' WHERE id = $1 AND check_run_id IS NULL`, runID, checkID)
	return err
}

// refuse marks the configuration version errored and reports why on a
// failed check run.
func (c *commit) refuse(ctx context.Context, t target, cvID, message string) error {
	if len(message) > 1024 {
		message = message[:1024]
		for !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	err := pgx.BeginFunc(ctx, c.p.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE configuration_versions SET status = 'errored', error_message = $2, updated_at = now() WHERE id = $1 AND status = 'fetching'`,
			cvID, message)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: t.orgID, PrincipalID: audit.System, Action: "configuration_version.upload",
			TargetType: "configuration_version", TargetID: cvID, Outcome: audit.Denied, Details: map[string]any{"reason": "rejected", "source": "github"}})
	})
	if err != nil {
		return err
	}
	_, err = c.p.GitHub.CreateCheckRun(ctx, c.repo, githubapp.CheckRun{Name: checkName(t.wsName), HeadSHA: c.sha,
		Status: githubapp.CheckCompleted, Conclusion: githubapp.ConclusionFailure, Title: "Configuration refused", Summary: message})
	return err
}

// cancelOlder cancels the pull request's unfinished runs in the
// workspace other than runID: only the newest commit's
// plan matters.
func (c *commit) cancelOlder(ctx context.Context, t target, runID string) error {
	rows, err := c.p.DB.Query(ctx, `SELECT id FROM runs WHERE workspace_id = $1 AND vcs_pr_number = $2 AND id <> $3
  AND status NOT IN ('planned_and_finished', 'applied', 'discarded', 'errored', 'canceled', 'force_canceled')`, t.wsID, c.pr, runID)
	if err != nil {
		return err
	}
	older, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, r := range older {
		err := c.p.Queue.Cancel(ctx, r, queue.Actor{OrganizationID: t.orgID, PrincipalID: audit.System})
		if err != nil && !errors.Is(err, queue.ErrNotAllowed) {
			return err
		}
	}
	return nil
}

func (p *Processor) runURL(runID string) string {
	if p.PublicURL == "" {
		return ""
	}
	return strings.TrimSuffix(p.PublicURL, "/") + "/app/runs/" + runID
}
