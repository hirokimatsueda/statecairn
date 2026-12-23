package vcsrun

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/runs"
)

func TestSummaryText(t *testing.T) {
	s := &summary{additions: 1, imports: 2}
	if s.line() != "Plan: 1 to add, 0 to change, 0 to destroy, 2 to import." {
		t.Errorf("line %q", s.line())
	}
	if s.text() != "" {
		t.Errorf("text without resources %q", s.text())
	}

	// A long list stays under GitHub's limit, inside one closed code block,
	// and says how many it left out (with those the runner left out).
	s = &summary{additions: 5000, omitted: 7}
	for i := range 5000 {
		s.resources = append(s.resources, resourceChange{Address: fmt.Sprintf("module.m.aws_instance.web[\"%s-%d\"]", strings.Repeat("x", 20), i), Action: "create"})
	}
	text := s.text()
	if n := utf8.RuneCountInString(text); n > githubapp.MaxCheckRunText {
		t.Errorf("text has %d characters", n)
	}
	if strings.Count(text, "```") != 2 || !strings.Contains(text, "more; open the run in statecairn") {
		t.Errorf("text ends %q", text[len(text)-200:])
	}

	// The check run keeps the old wording without a summary.
	c := checkFor(view{status: runs.PlannedAndFinished, hasChanges: true})
	if c.Title != "Changes planned" || c.Text != "" {
		t.Errorf("without summary %+v", c)
	}
}

// A run that may apply shows where it waits, and its plan's changes once
// planned.
func TestCheckForApplies(t *testing.T) {
	sum := &summary{additions: 1, resources: []resourceChange{{"aws_s3_bucket.logs", "create"}}}
	cases := []struct {
		v                          view
		status, conclusion, title  string
		withChanges, mentionsForce bool
	}{
		{view{status: runs.Pending}, githubapp.CheckQueued, "", "Plan queued", false, false},
		{view{status: runs.Planning, sum: sum}, githubapp.CheckInProgress, "", "Planning", false, false},
		{view{status: runs.Planned, sum: sum}, githubapp.CheckInProgress, "", "Waiting for confirmation", true, false},
		{view{status: runs.Planned, approvals: true, sum: sum}, githubapp.CheckInProgress, "", "Waiting for approval", true, false},
		{view{status: runs.ApplyQueued, sum: sum}, githubapp.CheckInProgress, "", "Apply queued", true, false},
		{view{status: runs.Applying, sum: sum}, githubapp.CheckInProgress, "", "Applying", true, false},
		{view{status: runs.Applied, sum: sum, forced: true}, githubapp.CheckCompleted, githubapp.ConclusionSuccess, "Applied", true, true},
		{view{status: runs.Discarded, sum: sum}, githubapp.CheckCompleted, githubapp.ConclusionCancelled, "Discarded", true, false},
		{view{status: runs.Errored, sum: sum}, githubapp.CheckCompleted, githubapp.ConclusionFailure, "Run failed", false, false},
		{view{status: runs.ForceCanceled}, githubapp.CheckCompleted, githubapp.ConclusionCancelled, "Canceled", false, false},
	}
	for _, c := range cases {
		got := checkFor(c.v)
		if got.Status != c.status || got.Conclusion != c.conclusion || got.Title != c.title {
			t.Errorf("%s: %+v", c.v.status, got)
		}
		if has := strings.Contains(got.Text, "aws_s3_bucket.logs"); has != c.withChanges {
			t.Errorf("%s: text %q", c.v.status, got.Text)
		}
		if has := strings.Contains(got.Summary, "forced push"); has != c.mentionsForce {
			t.Errorf("%s: summary %q", c.v.status, got.Summary)
		}
	}
}
