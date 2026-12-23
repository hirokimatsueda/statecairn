package notify

import (
	"encoding/json"
	"fmt"
	"strings"
)

// subject is what a message is about. Every field is a name or an ID
// that statecairn checked when it was created; none is text a user wrote
// freely (run messages and commit messages are left out).
type subject struct {
	org, project, workspace string
	runID, runURL           string
	creator                 string
	event                   string
	// status tells a discard from a cancel, and an approval from a
	// confirmation is told by approvals.
	status    string
	approvals int
	drift     bool
	// plan holds the plan's counts when the plan reported them.
	plan *planCounts
}

type planCounts struct{ add, change, destroy int }

// escape writes s as Slack's text formatting requires: &, < and > become
// entities, so that no name can open a mention or a link
// (docs.slack.dev, "Formatting message text").
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// title names what happened.
func (s subject) title() string {
	switch s.event {
	case NeedsAttention:
		if s.approvals > 0 {
			return "Run waiting for approval"
		}
		return "Run waiting for confirmation"
	case Errored:
		if s.drift {
			return "Drift check failed"
		}
		return "Run failed"
	case Drifted:
		return "Drift detected"
	case Applied:
		return "Run applied"
	case Created:
		return "Run created"
	case Planning:
		return "Run planning"
	case Applying:
		return "Run applying"
	case Canceled:
		if s.status == "discarded" {
			return "Run discarded"
		}
		return "Run canceled"
	case WorkspaceDeleted:
		return "Workspace deleted"
	}
	return "Notification"
}

// payload builds the JSON body of a Slack message for s: a
// fallback text, one mrkdwn section with automatic parsing off
// (verbatim), and link unfurling off.
func (s subject) payload() ([]byte, error) {
	where := escape(s.org + " / " + s.project + " / " + s.workspace)
	var lines []string
	lines = append(lines, "*"+escape(s.title())+"*", "Workspace: "+where)
	if s.runID != "" {
		run := escape(s.runID)
		if s.runURL != "" {
			// The URL is statecairn's own (STATECAIRN_PUBLIC_URL and an
			// ID), and "|" and ">" cannot appear in it unescaped.
			run = "<" + escape(s.runURL) + "|" + run + ">"
		}
		lines = append(lines, "Run: "+run)
	}
	if s.creator != "" {
		who := "Created by: "
		if s.event == WorkspaceDeleted {
			who = "Deleted by: "
		}
		lines = append(lines, who+escape(s.creator))
	}
	if s.plan != nil && (s.event == NeedsAttention || s.event == Drifted || s.event == Applied) {
		lines = append(lines, fmt.Sprintf("Plan: %d to add, %d to change, %d to destroy", s.plan.add, s.plan.change, s.plan.destroy))
	}
	if s.event == NeedsAttention && s.approvals > 0 {
		lines = append(lines, fmt.Sprintf("Approvals required: %d", s.approvals))
	}
	if s.event == Errored {
		lines = append(lines, "Open the run in statecairn for the details.")
	}
	fallback := escape(s.title()) + ": " + where
	if s.runID != "" {
		fallback += " (" + escape(s.runID) + ")"
	}
	return encode(fallback, strings.Join(lines, "\n"))
}

// TestPayload is the message of test-notification.
func TestPayload() []byte {
	b, err := encode("Test notification from statecairn", "*Test notification from statecairn*\nThis channel receives statecairn's notifications.")
	if err != nil {
		panic(err) // constant input
	}
	return b
}

func encode(fallback, mrkdwn string) ([]byte, error) {
	type text struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Verbatim bool   `json:"verbatim"`
	}
	type block struct {
		Type string `json:"type"`
		Text text   `json:"text"`
	}
	b, err := json.Marshal(struct {
		Text        string  `json:"text"`
		Blocks      []block `json:"blocks"`
		UnfurlLinks bool    `json:"unfurl_links"`
		UnfurlMedia bool    `json:"unfurl_media"`
	}{
		Text:   fallback,
		Blocks: []block{{Type: "section", Text: text{Type: "mrkdwn", Text: mrkdwn, Verbatim: true}}},
	})
	if err == nil && len(b) > MaxPayload {
		return nil, fmt.Errorf("notify: message of %d bytes", len(b))
	}
	return b, err
}
