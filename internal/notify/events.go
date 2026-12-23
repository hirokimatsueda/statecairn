package notify

import "slices"

// Events a subscription may name. The
// migration's CHECK lists the same names.
const (
	NeedsAttention   = "needs_attention"
	Errored          = "errored"
	Drifted          = "drifted"
	Applied          = "applied"
	Created          = "created"
	Planning         = "planning"
	Applying         = "applying"
	Canceled         = "canceled"
	WorkspaceDeleted = "workspace_deleted"
	// Test is the event of a message sent with test-notification; no
	// subscription names it.
	Test = "test"
)

// Events lists the events a subscription may name, in a fixed order.
var Events = []string{NeedsAttention, Errored, Drifted, Applied, Created, Planning, Applying, Canceled, WorkspaceDeleted}

// DefaultEvents are the events of a subscription that names none: the
// ones that need someone, or that someone should know of.
var DefaultEvents = []string{NeedsAttention, Errored, Drifted}

// ValidEvent reports whether a subscription may name e.
func ValidEvent(e string) bool { return slices.Contains(Events, e) }

// runView is what deciding a run's events needs.
type runView struct {
	// previous is the status the events were last decided for; empty for
	// a run not seen before.
	previous string
	status   string
	source   string // cli, github, ui or drift
	planOnly bool
	// approvals is the number of approvals the run waits for; zero when
	// no approval policy applies.
	approvals  int
	hasChanges bool
}

// eventsFor returns the events of a run that moved from v.previous to
// v.status.
func eventsFor(v runView) []string {
	if v.planOnly {
		// Speculative plans send nothing, as in HCP Terraform; a PR's
		// plan is reported by its check run. Drift checks are the
		// exception, for what they find and for their failures.
		if v.source != "drift" {
			return nil
		}
		switch {
		case v.status == "planned_and_finished" && v.hasChanges:
			return []string{Drifted}
		case v.status == "errored":
			return []string{Errored}
		}
		return nil
	}
	var out []string
	if v.previous == "" {
		out = append(out, Created)
	}
	switch v.status {
	case "planning":
		out = append(out, Planning)
	case "applying":
		out = append(out, Applying)
	case "planned", "planned_and_saved":
		// Someone else must approve, or the run waits for a confirmation
		// that nobody at a terminal will give. A CLI run without approvals
		// waits for the person who started it.
		if v.approvals > 0 || v.source == "github" || v.source == "ui" {
			out = append(out, NeedsAttention)
		}
	case "errored":
		out = append(out, Errored)
	case "applied":
		out = append(out, Applied)
	case "canceled", "force_canceled", "discarded":
		out = append(out, Canceled)
	}
	return out
}
