package notify

import (
	"slices"
	"testing"
)

// TestEventsFor checks the events of each kind of subscription.
func TestEventsFor(t *testing.T) {
	cases := []struct {
		name string
		v    runView
		want []string
	}{
		{"new CLI run", runView{status: "pending", source: "cli"}, []string{Created}},
		{"new run seen when planning", runView{status: "planning", source: "cli"}, []string{Created, Planning}},
		{"planning", runView{previous: "plan_queued", status: "planning", source: "cli"}, []string{Planning}},
		{"queued", runView{previous: "pending", status: "plan_queued", source: "cli"}, nil},
		{"CLI run waits for its own confirmation", runView{previous: "planning", status: "planned", source: "cli"}, nil},
		{"CLI run waits for approval", runView{previous: "planning", status: "planned", source: "cli", approvals: 1}, []string{NeedsAttention}},
		{"saved plan waits for approval", runView{previous: "planning", status: "planned_and_saved", source: "cli", approvals: 2}, []string{NeedsAttention}},
		{"saved CLI plan without approvals", runView{previous: "planning", status: "planned_and_saved", source: "cli"}, nil},
		{"GitHub run waits for confirmation", runView{previous: "planning", status: "planned", source: "github"}, []string{NeedsAttention}},
		{"UI run waits for confirmation", runView{previous: "planning", status: "planned", source: "ui"}, []string{NeedsAttention}},
		{"confirmed", runView{previous: "planned", status: "confirmed", source: "cli"}, nil},
		{"applying", runView{previous: "apply_queued", status: "applying", source: "github"}, []string{Applying}},
		{"applied", runView{previous: "applying", status: "applied", source: "cli"}, []string{Applied}},
		{"errored", runView{previous: "planning", status: "errored", source: "cli"}, []string{Errored}},
		{"canceled", runView{previous: "planning", status: "canceled", source: "cli"}, []string{Canceled}},
		{"force canceled", runView{previous: "applying", status: "force_canceled", source: "cli"}, []string{Canceled}},
		{"discarded", runView{previous: "planned", status: "discarded", source: "ui"}, []string{Canceled}},
		{"plan only, nothing", runView{status: "pending", source: "cli", planOnly: true}, nil},
		{"plan only errored", runView{previous: "planning", status: "errored", source: "cli", planOnly: true}, nil},
		{"PR plan errored", runView{previous: "planning", status: "errored", source: "github", planOnly: true}, nil},
		{"UI plan only finished", runView{previous: "planning", status: "planned_and_finished", source: "ui", planOnly: true, hasChanges: true}, nil},
		{"drift check created", runView{status: "pending", source: "drift", planOnly: true}, nil},
		{"drift found", runView{previous: "planning", status: "planned_and_finished", source: "drift", planOnly: true, hasChanges: true}, []string{Drifted}},
		{"no drift", runView{previous: "planning", status: "planned_and_finished", source: "drift", planOnly: true}, nil},
		{"drift check errored", runView{previous: "planning", status: "errored", source: "drift", planOnly: true}, []string{Errored}},
		{"drift check canceled", runView{previous: "planning", status: "canceled", source: "drift", planOnly: true}, nil},
	}
	for _, c := range cases {
		if got := eventsFor(c.v); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestValidEvent(t *testing.T) {
	for _, e := range Events {
		if !ValidEvent(e) {
			t.Errorf("%s", e)
		}
	}
	for _, e := range []string{Test, "", "run:errored", "Errored"} {
		if ValidEvent(e) {
			t.Errorf("%q accepted", e)
		}
	}
	for _, e := range DefaultEvents {
		if !ValidEvent(e) {
			t.Errorf("default %s", e)
		}
	}
}
