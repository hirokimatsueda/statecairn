package vcsrun

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/jackc/pgx/v5"
)

// syncLockKey makes one API process at a time report to check runs, so
// that two cannot report a run's states out of order. It was 0x5c_0004,
// toolversions' key, until 2026-12-12: each made the other wait or skip a
// pass. TestAdvisoryLockKeysUnique (internal/db) keeps the keys apart.
const syncLockKey int64 = 0x5c_0006

const (
	syncEvery = 5 * time.Second
	syncBatch = 50
)

// summary is a plan's summary as the runner sent it: counts,
// and the address and action of each changed resource, without values.
type summary struct {
	additions, changes, destructions, imports, omitted int
	resources                                          []resourceChange
}

type resourceChange struct {
	Address string `json:"address"`
	Action  string `json:"action"`
}

// textBudget leaves room under GitHub's 65,535 characters for the lines
// around the list.
const textBudget = 60000

// line is the summary's line, in the words of terraform's "Plan:" line.
func (s *summary) line() string {
	l := fmt.Sprintf("Plan: %d to add, %d to change, %d to destroy", s.additions, s.changes, s.destructions)
	if s.imports > 0 {
		l += fmt.Sprintf(", %d to import", s.imports)
	}
	return l + "."
}

// text lists the changed resources, one per line, the action first so
// that no line can close the code block. Values are not shown.
func (s *summary) text() string {
	if len(s.resources) == 0 && s.omitted == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Resources the plan changes (their values are shown only in statecairn):\n\n```text\n")
	used, shown := 0, 0
	for _, r := range s.resources {
		l := fmt.Sprintf("%-8s %s\n", r.Action, r.Address)
		if used += utf8.RuneCountInString(l); used > textBudget {
			break
		}
		b.WriteString(l)
		shown++
	}
	b.WriteString("```\n")
	if rest := len(s.resources) - shown + s.omitted; rest > 0 {
		fmt.Fprintf(&b, "\n... and %d more; open the run in statecairn to see all of them.\n", rest)
	}
	return b.String()
}

// view is what a check run is made from.
type view struct {
	status     runs.Status
	hasChanges bool
	approvals  bool // the run needs approvals
	forced     bool // the commit reached the branch by a forced push
	sum        *summary
}

// checkFor is what the check run shows for a run:
// its state, the counts and changed resources once the runner sent them
// (sum is nil otherwise), and the link; never the plan's text or values.
func checkFor(v view) githubapp.CheckRun {
	inProgress := func(title, summary string) githubapp.CheckRun {
		return githubapp.CheckRun{Status: githubapp.CheckInProgress, Title: title, Summary: summary}
	}
	completed := func(conclusion, title, summary string) githubapp.CheckRun {
		return githubapp.CheckRun{Status: githubapp.CheckCompleted, Conclusion: conclusion, Title: title, Summary: summary}
	}
	var c githubapp.CheckRun
	planned := true // whether the plan's summary belongs on it
	switch v.status {
	case runs.Pending, runs.PlanQueued:
		c, planned = githubapp.CheckRun{Status: githubapp.CheckQueued, Title: "Plan queued", Summary: "statecairn queued a plan of this commit."}, false
	case runs.Planning:
		c, planned = inProgress("Planning", "statecairn is planning this commit."), false
	case runs.Planned:
		c = inProgress("Waiting for confirmation", "The plan has changes. Someone who may apply in the workspace confirms or discards it in statecairn.")
		if v.approvals {
			c = inProgress("Waiting for approval", "The plan has changes. The workspace's approvers approve or reject it in statecairn.")
		}
	case runs.Confirmed, runs.ApplyQueued:
		c = inProgress("Apply queued", "The plan was confirmed; the apply waits for its turn.")
	case runs.Applying:
		c = inProgress("Applying", "statecairn is applying this commit.")
	case runs.Applied:
		c = completed(githubapp.ConclusionSuccess, "Applied", "statecairn applied this commit.")
	case runs.PlannedAndFinished:
		c = completed(githubapp.ConclusionSuccess, "No changes", "The plan finished: the infrastructure matches the configuration. Open the run in statecairn for details.")
		if v.hasChanges {
			c.Title, c.Summary = "Changes planned", "The plan finished with changes. Open the run in statecairn to see them."
		}
		if v.sum != nil {
			c.Title = v.sum.line()
		}
	case runs.Errored:
		c, planned = completed(githubapp.ConclusionFailure, "Run failed", "The run failed. Open it in statecairn for its log."), false
	case runs.Discarded:
		c = completed(githubapp.ConclusionCancelled, "Discarded", "The plan was discarded in statecairn; nothing was applied.")
	case runs.Canceled, runs.ForceCanceled:
		c, planned = completed(githubapp.ConclusionCancelled, "Canceled", "The run was canceled, for example because a newer commit was pushed."), false
	default:
		c, planned = inProgress("Running", "statecairn is running this commit."), false
	}
	if planned && v.sum != nil {
		c.Summary += "\n\n" + v.sum.line()
		c.Text = v.sum.text()
	}
	if v.forced {
		c.Summary += "\n\nThis commit reached the branch by a forced push."
	}
	return c
}

// Sync reports the runs whose check run is behind, once each, and returns
// how many it reported. It does nothing while another process syncs.
func (p *Processor) Sync(ctx context.Context) (int, error) {
	conn, err := p.DB.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, syncLockKey).Scan(&got); err != nil || !got {
		return 0, err
	}
	defer func() {
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, syncLockKey); err != nil {
			conn.Conn().Close(context.WithoutCancel(ctx)) // closing the session releases the lock
		}
	}()

	type behind struct {
		id, status, state, fullName string
		hasChanges                  *bool
		approvals, forced           bool
		installation, repoID, check int64
		createdAt                   time.Time
		sum                         *summary
	}
	rows, err := p.DB.Query(ctx, `SELECT r.id, r.status, coalesce(r.check_run_state, ''), r.has_changes, r.approvals_required IS NOT NULL, r.vcs_forced,
  r.vcs_installation_id, r.vcs_repo_id, cv.vcs_repo_full_name, r.check_run_id, r.created_at,
  p.resource_additions, p.resource_changes, p.resource_destructions, p.resource_imports, p.resources_omitted, p.resource_list
FROM runs r JOIN configuration_versions cv ON cv.id = r.configuration_version_id JOIN plans p ON p.run_id = r.id
WHERE r.check_run_id IS NOT NULL AND r.check_run_state IS DISTINCT FROM r.status ORDER BY r.id LIMIT $1`, syncBatch)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (behind, error) {
		var b behind
		var add, change, destroy, imports, omitted *int
		var resources []resourceChange
		err := r.Scan(&b.id, &b.status, &b.state, &b.hasChanges, &b.approvals, &b.forced, &b.installation, &b.repoID, &b.fullName, &b.check, &b.createdAt,
			&add, &change, &destroy, &imports, &omitted, &resources)
		if err == nil && add != nil && change != nil && destroy != nil && imports != nil {
			b.sum = &summary{additions: *add, changes: *change, destructions: *destroy, imports: *imports, resources: resources}
			if omitted != nil {
				b.sum.omitted = *omitted
			}
		}
		return b, err
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, b := range list {
		v := view{status: runs.Status(b.status), hasChanges: b.hasChanges != nil && *b.hasChanges, approvals: b.approvals, forced: b.forced, sum: b.sum}
		want := checkFor(v)
		old := v
		old.status = runs.Status(b.state)
		if b.state == "" || want != checkFor(old) {
			want.DetailsURL = p.runURL(b.id)
			repo := githubapp.Repo{Installation: b.installation, ID: b.repoID, FullName: b.fullName}
			if err := p.GitHub.UpdateCheckRun(ctx, repo, b.check, want); err != nil {
				if !gaveUp(err, b.createdAt) {
					p.logger().WarnContext(ctx, "vcsrun: reporting to a check run failed; trying again", "run", b.id, "err", err)
					continue
				}
				p.logger().ErrorContext(ctx, "vcsrun: reporting to a check run failed; giving up", "run", b.id, "err", err)
			} else {
				n++
			}
		}
		// Only the status reported is recorded: a run that moved on
		// meanwhile is reported again.
		if _, err := p.DB.Exec(ctx, `UPDATE runs SET check_run_state = $2 WHERE id = $1 AND status = $2`, b.id, b.status); err != nil {
			return n, err
		}
	}
	return n, nil
}

// gaveUp tells whether a failed report is not worth trying again: GitHub
// refused it (the App was uninstalled, the check run deleted), or the run
// is a day old.
func gaveUp(err error, created time.Time) bool {
	var se *githubapp.StatusError
	if errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Status != http.StatusTooManyRequests && se.Status != http.StatusForbidden {
		return true
	}
	return time.Since(created) > 24*time.Hour
}

// RunSync reports to check runs until ctx is done.
func (p *Processor) RunSync(ctx context.Context) {
	t := time.NewTicker(syncEvery)
	defer t.Stop()
	for {
		if _, err := p.Sync(ctx); err != nil && ctx.Err() == nil {
			p.logger().ErrorContext(ctx, "vcsrun: syncing check runs failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
