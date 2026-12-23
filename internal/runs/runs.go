// Package runs holds the run state machine
// and the interface of the executors that run the phases.
//
// Next is a pure function: it says where a run goes from a status on an
// event, or that the event is not allowed there. Callers update the
// database with the current status as a condition (UPDATE … WHERE status
// = current), so two concurrent updates cannot both move a run.
package runs

import (
	"context"
	"errors"
	"fmt"
)

// Status is a run status. Only the values statecairn uses.
type Status string

// The run statuses.
const (
	Pending            Status = "pending"
	PlanQueued         Status = "plan_queued"
	Planning           Status = "planning"
	Planned            Status = "planned"
	Confirmed          Status = "confirmed"
	ApplyQueued        Status = "apply_queued"
	Applying           Status = "applying"
	PlannedAndFinished Status = "planned_and_finished"
	PlannedAndSaved    Status = "planned_and_saved"
	Applied            Status = "applied"
	Discarded          Status = "discarded"
	Errored            Status = "errored"
	Canceled           Status = "canceled"
	ForceCanceled      Status = "force_canceled"
)

// All lists every status, for tests that walk the whole table.
var All = []Status{Pending, PlanQueued, Planning, Planned, Confirmed, ApplyQueued, Applying,
	PlannedAndFinished, PlannedAndSaved, Applied, Discarded, Errored, Canceled, ForceCanceled}

// Final reports whether a run in s will not move again.
func (s Status) Final() bool {
	switch s {
	case PlannedAndFinished, Applied, Discarded, Errored, Canceled, ForceCanceled:
		return true
	}
	return false
}

// Releases reports whether a run that reaches s gives its workspace back:
// at the end, and when a saved plan is ready, since a save-plan run holds
// the workspace only once it is confirmed.
func (s Status) Releases() bool { return s.Final() || s == PlannedAndSaved }

// Kind is what a run does, fixed when it is created.
type Kind struct {
	PlanOnly  bool // speculative plan
	SavePlan  bool // plan -out
	AutoApply bool // -auto-approve, as allowed
}

// HoldsWhilePlanning reports whether the run takes its workspace before
// planning. Plan-only and save-plan runs do not.
func (k Kind) HoldsWhilePlanning() bool { return !k.PlanOnly && !k.SavePlan }

// Event is something that happens to a run.
type Event int

// The events.
const (
	// Acquire: the run got its workspace (pending → plan_queued), or a
	// confirmed run got it for the apply (confirmed → apply_queued).
	Acquire Event = iota + 1
	StartPlan
	PlanSucceeded // with Outcome.HasChanges
	StartApply
	ApplySucceeded
	// Failed: the phase failed, the executor lost it, it ran out of time
	// or stopped reporting.
	Failed
	Confirm
	Discard
	// Cancel stops a run that has not started a phase. A run in a phase is
	// asked to stop and reports CanceledInPhase when it has.
	Cancel
	CanceledInPhase
	ForceCancel
)

func (e Event) String() string {
	names := [...]string{"", "acquire", "start-plan", "plan-succeeded", "start-apply", "apply-succeeded", "failed",
		"confirm", "discard", "cancel", "canceled-in-phase", "force-cancel"}
	if int(e) < len(names) && e > 0 {
		return names[e]
	}
	return fmt.Sprintf("event(%d)", int(e))
}

// Outcome is what a successful plan found.
type Outcome struct {
	HasChanges bool
}

// ErrNotAllowed is returned for an event a run cannot take in its status.
var ErrNotAllowed = errors.New("runs: event not allowed in this status")

// Initial is the status of a new run: plan_queued when it does not need
// the workspace or got it at creation, else pending.
func Initial(k Kind, acquired bool) Status {
	if !k.HoldsWhilePlanning() || acquired {
		return PlanQueued
	}
	return Pending
}

// Next is the status after event e in status s for a run of kind k.
func Next(s Status, e Event, k Kind, o Outcome) (Status, error) {
	switch e {
	case Acquire:
		switch {
		case s == Pending && k.HoldsWhilePlanning():
			return PlanQueued, nil
		case s == Confirmed:
			return ApplyQueued, nil
		}
	case StartPlan:
		if s == PlanQueued {
			return Planning, nil
		}
	case PlanSucceeded:
		if s == Planning {
			switch {
			case k.PlanOnly || !o.HasChanges:
				return PlannedAndFinished, nil
			case k.SavePlan:
				return PlannedAndSaved, nil
			case k.AutoApply:
				return ApplyQueued, nil
			}
			return Planned, nil
		}
	case StartApply:
		if s == ApplyQueued {
			return Applying, nil
		}
	case ApplySucceeded:
		if s == Applying {
			return Applied, nil
		}
	case Failed:
		if s == Planning || s == Applying {
			return Errored, nil
		}
	case Confirm:
		if s == Planned || s == PlannedAndSaved {
			return Confirmed, nil
		}
	case Discard:
		if s == Planned || s == PlannedAndSaved {
			return Discarded, nil
		}
	case Cancel:
		switch s {
		case Pending, PlanQueued, Confirmed, ApplyQueued:
			return Canceled, nil
		}
	case CanceledInPhase:
		if s == Planning || s == Applying {
			return Canceled, nil
		}
	case ForceCancel:
		if s == Planning || s == Applying {
			return ForceCanceled, nil
		}
	}
	return s, fmt.Errorf("%w: %s on %s", ErrNotAllowed, e, s)
}

// Phase is the part of a run an executor job does.
type Phase string

// The phases.
const (
	PlanPhase  Phase = "plan"
	ApplyPhase Phase = "apply"
)

// DeadlineSeconds is how long a phase's job may run (its
// activeDeadlineSeconds).
func (p Phase) DeadlineSeconds() int64 {
	if p == ApplyPhase {
		return 7200
	}
	return 3600
}

// GraceSeconds is how long a phase's job may take to stop after it is
// told to (its terminationGracePeriodSeconds).
func (p Phase) GraceSeconds() int64 {
	if p == ApplyPhase {
		return 600
	}
	return 60
}

// Job is one phase of one run handed to an executor. Its Name is derived
// from the run and the phase, so handing the same job twice creates it
// once.
type Job struct {
	Name  string
	RunID string
	Phase Phase
}

// JobState is what an executor knows about a job.
type JobState int

// The job states.
const (
	JobRunning JobState = iota + 1
	JobSucceeded
	JobFailed
)

// JobStatus is one job an executor reports.
type JobStatus struct {
	Name  string
	State JobState
}

// Executor runs the phases of runs: the Kubernetes Jobs in production.
// Results move a run through Finish, not through the executor;
// the dispatcher and the reconciler use
// these methods.
type Executor interface {
	// Start creates the job; a job of the same name is created once.
	Start(ctx context.Context, job Job) error
	// List reports the jobs the executor knows.
	List(ctx context.Context) ([]JobStatus, error)
	// Cancel asks the job to stop gracefully: terraform gets SIGINT and the
	// job reports how the phase ended.
	Cancel(ctx context.Context, name string) error
	// Delete removes the job and what it runs.
	Delete(ctx context.Context, name string) error
}
