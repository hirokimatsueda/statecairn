// Package vcsrun turns GitHub events into runs.
//
// A pull request is read again from GitHub, and planned only when it is
// not from a fork and its author is a statecairn user with the plan role
// on the workspace. Each workspace mapped to the repository and the pull
// request's base branch whose files the pull request changes gets a
// speculative run of the head commit.
//
// A push to a tracked branch is planned, to be applied, only while it is
// the branch's head on GitHub. It applies by itself only when the
// workspace asks for it, no approval policy applies and the pusher is a
// statecairn user who may apply in the workspace; otherwise it waits for
// a confirmation or for its approvals.
//
// Runs from GitHub are made by the system for the GitHub user who caused
// them, and report to a check run (Sync).
package vcsrun

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/configarchive"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/hirokimatsueda/statecairn/internal/webhook"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// GitHub is the part of githubapp.App that runs need.
type GitHub interface {
	PullRequest(ctx context.Context, repo githubapp.Repo, number int) (githubapp.PullRequest, error)
	PullRequestFiles(ctx context.Context, repo githubapp.Repo, number int) ([]string, bool, error)
	BranchHead(ctx context.Context, repo githubapp.Repo, branch string) (string, bool, error)
	Tarball(ctx context.Context, repo githubapp.Repo, sha string, max int64) ([]byte, error)
	CreateCheckRun(ctx context.Context, repo githubapp.Repo, c githubapp.CheckRun) (int64, error)
	UpdateCheckRun(ctx context.Context, repo githubapp.Repo, id int64, c githubapp.CheckRun) error
}

// Store keeps configuration archives (statestore.Store).
type Store interface {
	Put(ctx context.Context, o statestore.Object, body []byte) error
}

// Queue is the run queue (queue.Queue).
type Queue interface {
	Kick()
	Cancel(ctx context.Context, runID string, by queue.Actor) error
}

// DefaultRunsPerMinute is the default limit of runs created per
// repository and minute.
const DefaultRunsPerMinute = 30

// repoLockClass is the first key of the per-repository advisory lock that
// orders the creation limit's count and the creation.
const repoLockClass int32 = 0x5c05

// pushLockClass is the first key of the per-repository session lock that
// serializes the processing of pushes (lockPushes). It differs from
// repoLockClass, which a push's transactions take while it is held.
const pushLockClass int32 = 0x5c06

// lockPushes waits for the repository's push lock, held on a connection of
// its own until the returned function is called. The lock is a session
// lock, since the processing spans transactions and GitHub requests.
func (p *Processor) lockPushes(ctx context.Context, repoID int64) (func(), error) {
	conn, err := p.DB.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1, hashint8($2))`, pushLockClass, repoID); err != nil {
		// The lock may have been granted as the wait was canceled;
		// closing the session releases it.
		conn.Conn().Close(context.WithoutCancel(ctx))
		conn.Release()
		return nil, err
	}
	return func() {
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1, hashint8($2))`, pushLockClass, repoID); err != nil {
			conn.Conn().Close(context.WithoutCancel(ctx)) // closing the session releases the lock
		}
		conn.Release()
	}, nil
}

// Processor processes queued webhook events (webhook.Process).
type Processor struct {
	DB     *pgxpool.Pool
	GitHub GitHub
	States Store
	Queue  Queue
	// Limits bound repository archives as they bound the CLI's uploads.
	Limits configarchive.Limits
	// RunsPerMinute limits runs created per repository and minute; 0
	// disables the limit.
	RunsPerMinute int
	// PublicURL is where users open statecairn, for the check run's link;
	// empty means no link.
	PublicURL string
	Logger    *slog.Logger
}

func (p *Processor) logger() *slog.Logger {
	if p.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return p.Logger
}

// Process handles one event. An error leaves the event to be tried again;
// what was done before it is found again and not repeated.
func (p *Processor) Process(ctx context.Context, event string, e webhook.Event) error {
	switch event {
	case "pull_request":
		return p.pullRequest(ctx, e)
	case "push":
		return p.push(ctx, e)
	}
	return nil
}

// target is a workspace an event may plan.
type target struct {
	wsID, wsName, orgID, workdir string
	prefixes                     []string
	applyOnMerge                 bool
}

// matches tells whether a changed path concerns the target: it lies in
// the working directory or under a trigger prefix.
func (t target) matches(paths []string) bool {
	for _, f := range paths {
		if t.workdir == "" || within(f, t.workdir) {
			return true
		}
		for _, pre := range t.prefixes {
			if within(f, pre) {
				return true
			}
		}
	}
	return false
}

func within(file, dir string) bool {
	return file == dir || strings.HasPrefix(file, dir+"/")
}

// Reasons shown on a check run when a commit is not planned.
const (
	reasonFork      = "statecairn does not plan pull requests from forks."
	reasonNotUser   = "The pull request's author is not a statecairn user."
	reasonNoRole    = "The pull request's author does not have the plan role on this workspace in statecairn."
	reasonSender    = "The GitHub user who caused this event (for example by pushing to the pull request's branch) is not a statecairn user with the plan role on this workspace."
	reasonRateLimit = "This repository reached the limit of runs created per minute; push again later to plan."
)

// repoFor returns the repository of the event as statecairn linked it:
// the name comes from the mapping (link-github-repo read it from GitHub),
// not from the webhook's body. ok is false when no
// workspace maps it through the installation.
func (p *Processor) repoFor(ctx context.Context, e webhook.Event) (repo githubapp.Repo, ok bool, err error) {
	repo = githubapp.Repo{Installation: e.InstallationID, ID: e.RepoID}
	err = p.DB.QueryRow(ctx, `SELECT repo_full_name FROM workspace_vcs WHERE repo_id = $1 AND installation_id = $2 ORDER BY updated_at DESC LIMIT 1`,
		e.RepoID, e.InstallationID).Scan(&repo.FullName)
	if errors.Is(err, pgx.ErrNoRows) {
		return repo, false, nil
	}
	if err == nil && repo.FullName != e.RepoFullName {
		p.logger().WarnContext(ctx, "vcsrun: the repository's name differs from the one linked; run link-github-repo again after a rename",
			"repo_id", e.RepoID)
	}
	return repo, err == nil, err
}

// userFor returns the enabled statecairn user with the GitHub ID, or "".
func (p *Processor) userFor(ctx context.Context, githubID int64) (string, error) {
	var userID string
	var disabled bool
	err := p.DB.QueryRow(ctx, `SELECT id, is_disabled FROM users WHERE github_id = $1`, githubID).Scan(&userID, &disabled)
	if errors.Is(err, pgx.ErrNoRows) || disabled {
		return "", nil
	}
	return userID, err
}

// allows tells whether the user holds perm on the workspace.
func (p *Processor) allows(ctx context.Context, userID, wsID string, perm auth.Permission) (bool, error) {
	if userID == "" {
		return false, nil
	}
	role, _, err := auth.WorkspaceRole(ctx, p.DB, &auth.Principal{Kind: auth.User, ID: userID}, wsID)
	return err == nil && auth.Allows(role, perm), err
}

func (p *Processor) pullRequest(ctx context.Context, e webhook.Event) error {
	repo, ok, err := p.repoFor(ctx, e)
	if err != nil || !ok {
		return err
	}
	// The fork check and the commit planned rest on GitHub's answer, not on
	// the webhook's body.
	pr, err := p.GitHub.PullRequest(ctx, repo, e.PRNumber)
	if err != nil {
		return err
	}
	if pr.State != "open" {
		return nil
	}
	targets, err := p.targets(ctx, repo, pr.BaseRef, true)
	if err != nil || len(targets) == 0 {
		return err
	}
	c := &commit{p: p, repo: repo, sha: pr.HeadSHA, branch: pr.BaseRef, pr: pr.Number,
		senderID: pr.AuthorID, senderLogin: pr.AuthorLogin}
	// A fork's pull request is refused before its files are read: anyone
	// can open one, and it should not cost more than one answer.
	if pr.FromFork() {
		return c.skipRepository(ctx, targets[0].orgID, reasonFork)
	}
	paths, complete, err := p.GitHub.PullRequestFiles(ctx, repo, pr.Number)
	if err != nil {
		return err
	}
	if complete {
		// A list that may lack files plans every workspace.
		kept := targets[:0]
		for _, t := range targets {
			if t.matches(paths) {
				kept = append(kept, t)
			}
		}
		targets = kept
	}
	if len(targets) == 0 {
		return nil
	}
	userID, err := p.userFor(ctx, pr.AuthorID)
	if err != nil {
		return err
	}
	c.senderUser = userID
	// The event's sender caused it: for synchronize, whoever pushed to the
	// pull request's branch, who may not be its author. Both must be
	// allowed to plan, so that a push to a user's pull request by someone
	// without a role in statecairn does not run their code.
	// The sender comes from the signed body; it can only make
	// the check stricter.
	senderUser := userID
	if e.SenderID != pr.AuthorID {
		if senderUser, err = p.userFor(ctx, e.SenderID); err != nil {
			return err
		}
	}
	for _, t := range targets {
		reason := ""
		switch {
		case userID == "":
			reason = reasonNotUser
		default:
			ok, err := p.allows(ctx, userID, t.wsID, auth.QueuePlan)
			if err != nil {
				return err
			}
			if !ok {
				reason = reasonNoRole
				break
			}
			if ok, err = p.allows(ctx, senderUser, t.wsID, auth.QueuePlan); err != nil {
				return err
			} else if !ok {
				reason = reasonSender
			}
		}
		if reason != "" {
			if err := c.skip(ctx, t, reason); err != nil {
				return err
			}
			continue
		}
		if err := c.plan(ctx, t, false); err != nil {
			return err
		}
	}
	return nil
}

// push plans a push to a tracked branch, to be applied.
// Every workspace that tracks the branch is planned: a push's changed
// files are not read, so that nothing merged is left unapplied.
func (p *Processor) push(ctx context.Context, e webhook.Event) error {
	branch, ok := strings.CutPrefix(e.Ref, "refs/heads/")
	if !ok || e.Deleted {
		return nil
	}
	if e.DeliveryID == "" {
		return errors.New("vcsrun: a push without its delivery ID")
	}
	repo, ok, err := p.repoFor(ctx, e)
	if err != nil || !ok {
		return err
	}
	targets, err := p.targets(ctx, repo, branch, false)
	if err != nil || len(targets) == 0 {
		return err
	}
	if err := githubapp.CheckBranch(branch); err != nil {
		// link-github-repo refuses such names; one linked before cannot be
		// read again safely, so nothing is applied.
		p.logger().WarnContext(ctx, "vcsrun: the tracked branch's name is not supported; the push is not applied", "repo_id", repo.ID, "err", err)
		return nil
	}
	// The pushes of a repository are processed one at a time, from the
	// head's check to the last workspace's configuration version: each API
	// process takes events, and a push checked before another but done
	// after it would make an older commit the latest push, which a run then
	// applies over the newer one.
	unlock, err := p.lockPushes(ctx, repo.ID)
	if err != nil {
		return err
	}
	defer unlock()
	// Only the branch's head is applied, as GitHub says it is now, so that
	// a forged body cannot apply a commit that was never merged (T7). An
	// older push finds a newer head and does nothing: the newer push's
	// event applies it.
	head, found, err := p.GitHub.BranchHead(ctx, repo, branch)
	if err != nil {
		return err
	}
	if !found || head != e.After {
		p.logger().InfoContext(ctx, "vcsrun: the push is no longer the branch's head; not applied", "repo_id", repo.ID, "after", e.After)
		return audit.Record(ctx, p.DB, audit.Entry{OrganizationID: targets[0].orgID, PrincipalID: audit.System, Action: "run.create",
			TargetType: "github_repository", TargetID: repo.FullName, Outcome: audit.Denied,
			Details: map[string]any{"source": "github", "reason": "not_branch_head", "repo_id": repo.ID, "branch": branch,
				"commit_sha": e.After, "sender_login": e.SenderLogin}})
	}
	userID, err := p.userFor(ctx, e.SenderID)
	if err != nil {
		return err
	}
	c := &commit{p: p, repo: repo, sha: head, branch: branch, senderID: e.SenderID, senderLogin: e.SenderLogin,
		senderUser: userID, forced: e.Forced, delivery: e.DeliveryID}
	for _, t := range targets {
		// Only a pusher who may apply here applies by itself (T2).
		write, err := p.allows(ctx, userID, t.wsID, auth.QueueApply)
		if err != nil {
			return err
		}
		if err := c.plan(ctx, t, write); err != nil {
			return err
		}
	}
	return nil
}

// targets returns the workspaces mapped to the repository, through the
// same installation, that track branch; for a pull request, those that
// plan pull requests.
func (p *Processor) targets(ctx context.Context, repo githubapp.Repo, branch string, pullRequest bool) ([]target, error) {
	rows, err := p.DB.Query(ctx, `SELECT w.id, w.name, w.organization_id, v.working_directory, v.trigger_prefixes, v.apply_on_merge
FROM workspace_vcs v JOIN workspaces w ON w.id = v.workspace_id
WHERE v.repo_id = $1 AND v.installation_id = $2 AND v.branch = $3 AND (v.pr_plans_enabled OR NOT $4) ORDER BY w.id`,
		repo.ID, repo.Installation, branch, pullRequest)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (target, error) {
		var t target
		err := r.Scan(&t.wsID, &t.wsName, &t.orgID, &t.workdir, &t.prefixes, &t.applyOnMerge)
		return t, err
	})
}
