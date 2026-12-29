package runs

import (
	"errors"
	"fmt"
	"testing"
)

var (
	normal      = Kind{}
	autoApply   = Kind{AutoApply: true}
	planOnly    = Kind{PlanOnly: true}
	savePlan    = Kind{SavePlan: true}
	allKinds    = []Kind{normal, autoApply, planOnly, savePlan}
	allEvents   = []Event{Acquire, StartPlan, PlanSucceeded, StartApply, ApplySucceeded, Failed, Confirm, Discard, Cancel, CanceledInPhase, ForceCancel}
	changes     = Outcome{HasChanges: true}
	allOutcomes = []Outcome{{}, changes}
)

// allowed is the whole transition table: every
// (status, event, kind, outcome) not listed here must be refused.
func allowed(s Status, e Event, k Kind, o Outcome) (Status, bool) {
	holds := !k.PlanOnly && !k.SavePlan
	switch {
	case s == Pending && e == Acquire && holds:
		return PlanQueued, true
	case s == Confirmed && e == Acquire:
		return ApplyQueued, true
	case s == PlanQueued && e == StartPlan:
		return Planning, true
	case s == Planning && e == PlanSucceeded:
		switch {
		case k.PlanOnly, !o.HasChanges:
			return PlannedAndFinished, true
		case k.SavePlan:
			return PlannedAndSaved, true
		case k.AutoApply:
			return ApplyQueued, true
		}
		return Planned, true
	case s == ApplyQueued && e == StartApply:
		return Applying, true
	case s == Applying && e == ApplySucceeded:
		return Applied, true
	case (s == Planning || s == Applying) && e == Failed:
		return Errored, true
	case (s == Planned || s == PlannedAndSaved) && e == Confirm:
		return Confirmed, true
	case (s == Planned || s == PlannedAndSaved) && e == Discard:
		return Discarded, true
	case (s == Pending || s == PlanQueued || s == Confirmed || s == ApplyQueued) && e == Cancel:
		return Canceled, true
	case (s == Planning || s == Applying) && e == CanceledInPhase:
		return Canceled, true
	case (s == Planning || s == Applying) && e == ForceCancel:
		return ForceCanceled, true
	}
	return "", false
}

func TestNextWholeTable(t *testing.T) {
	n := 0
	for _, s := range All {
		for _, e := range allEvents {
			for _, k := range allKinds {
				for _, o := range allOutcomes {
					got, err := Next(s, e, k, o)
					want, ok := allowed(s, e, k, o)
					name := fmt.Sprintf("%s --%s--> (kind %+v, %+v)", s, e, k, o)
					switch {
					case ok && (err != nil || got != want):
						t.Errorf("%s = %s, %v; want %s", name, got, err, want)
					case !ok && (!errors.Is(err, ErrNotAllowed) || got != s):
						t.Errorf("%s = %s, %v; want refused", name, got, err)
					}
					n++
				}
			}
		}
	}
	if n != len(All)*len(allEvents)*len(allKinds)*len(allOutcomes) {
		t.Fatalf("checked %d combinations", n)
	}
}

func TestFinalStatesDoNotMove(t *testing.T) {
	for _, s := range All {
		if !s.Final() {
			continue
		}
		for _, e := range allEvents {
			if _, err := Next(s, e, normal, changes); err == nil {
				t.Errorf("%s moved on %s", s, e)
			}
		}
		if !s.Releases() {
			t.Errorf("%s does not release the workspace", s)
		}
	}
	if !PlannedAndSaved.Releases() || PlannedAndSaved.Final() {
		t.Error("planned_and_saved releases the workspace but is not final")
	}
	for _, s := range []Status{Pending, PlanQueued, Planning, Planned, Confirmed, ApplyQueued, Applying} {
		if s.Releases() {
			t.Errorf("%s releases the workspace", s)
		}
	}
}

func TestInitial(t *testing.T) {
	for _, c := range []struct {
		k        Kind
		acquired bool
		want     Status
	}{
		{normal, true, PlanQueued},
		{normal, false, Pending},
		{autoApply, false, Pending},
		{planOnly, false, PlanQueued},
		{savePlan, false, PlanQueued},
	} {
		if got := Initial(c.k, c.acquired); got != c.want {
			t.Errorf("Initial(%+v, %v) = %s, want %s", c.k, c.acquired, got, c.want)
		}
	}
}

// A saved plan waits in confirmed until it gets the workspace, and
// the CLI keeps polling while a run is confirmed (docs/reference/compat-matrix.md §4).
func TestSavedPlanPath(t *testing.T) {
	s := PlanQueued
	for _, step := range []struct {
		e    Event
		o    Outcome
		want Status
	}{
		{StartPlan, Outcome{}, Planning},
		{PlanSucceeded, changes, PlannedAndSaved},
		{Confirm, Outcome{}, Confirmed},
		{Acquire, Outcome{}, ApplyQueued},
		{StartApply, Outcome{}, Applying},
		{ApplySucceeded, Outcome{}, Applied},
	} {
		next, err := Next(s, step.e, savePlan, step.o)
		if err != nil || next != step.want {
			t.Fatalf("%s --%s--> %s, %v; want %s", s, step.e, next, err, step.want)
		}
		s = next
	}
}
