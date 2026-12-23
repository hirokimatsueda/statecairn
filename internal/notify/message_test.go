package notify

import (
	"encoding/json"
	"strings"
	"testing"
)

// message is the body of a Slack message, as payload builds it.
type message struct {
	Text   string `json:"text"`
	Blocks []struct {
		Type string `json:"type"`
		Text struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Verbatim bool   `json:"verbatim"`
		} `json:"text"`
	} `json:"blocks"`
	UnfurlLinks *bool `json:"unfurl_links"`
	UnfurlMedia *bool `json:"unfurl_media"`
}

func decode(t *testing.T, b []byte) message {
	t.Helper()
	var m message
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Blocks) != 1 || m.Blocks[0].Type != "section" || m.Blocks[0].Text.Type != "mrkdwn" || !m.Blocks[0].Text.Verbatim {
		t.Errorf("blocks: %+v", m.Blocks)
	}
	if m.UnfurlLinks == nil || *m.UnfurlLinks || m.UnfurlMedia == nil || *m.UnfurlMedia {
		t.Errorf("unfurling is not turned off: %s", b)
	}
	return m
}

func TestPayloadApproval(t *testing.T) {
	s := subject{org: "example-org", project: "team-a", workspace: "network-prod", runID: "run-abc", runURL: "https://statecairn.example.com/app/runs/run-abc",
		creator: "octocat", event: NeedsAttention, status: "planned", approvals: 2, plan: &planCounts{1, 2, 3}}
	b, err := s.payload()
	if err != nil {
		t.Fatal(err)
	}
	m := decode(t, b)
	want := strings.Join([]string{
		"*Run waiting for approval*",
		"Workspace: example-org / team-a / network-prod",
		"Run: <https://statecairn.example.com/app/runs/run-abc|run-abc>",
		"Created by: octocat",
		"Plan: 1 to add, 2 to change, 3 to destroy",
		"Approvals required: 2",
	}, "\n")
	if got := m.Blocks[0].Text.Text; got != want {
		t.Errorf("text:\n%s\nwant:\n%s", got, want)
	}
	if m.Text != "Run waiting for approval: example-org / team-a / network-prod (run-abc)" {
		t.Errorf("fallback: %s", m.Text)
	}
}

func TestPayloadTitles(t *testing.T) {
	cases := []struct {
		s     subject
		title string
		has   []string
		not   []string
	}{
		{subject{event: NeedsAttention, status: "planned"}, "Run waiting for confirmation", nil, []string{"Approvals required"}},
		{subject{event: Errored, status: "errored", plan: &planCounts{1, 0, 0}}, "Run failed", []string{"Open the run in statecairn"}, []string{"Plan:"}},
		{subject{event: Errored, status: "errored", drift: true}, "Drift check failed", nil, nil},
		{subject{event: Drifted, plan: &planCounts{0, 1, 0}}, "Drift detected", []string{"Plan: 0 to add, 1 to change, 0 to destroy"}, nil},
		{subject{event: Applied}, "Run applied", nil, []string{"Plan:"}},
		{subject{event: Created}, "Run created", nil, nil},
		{subject{event: Planning}, "Run planning", nil, nil},
		{subject{event: Applying}, "Run applying", nil, nil},
		{subject{event: Canceled, status: "canceled"}, "Run canceled", nil, nil},
		{subject{event: Canceled, status: "discarded"}, "Run discarded", nil, nil},
		{subject{event: WorkspaceDeleted, creator: "octocat"}, "Workspace deleted", []string{"Deleted by: octocat"}, []string{"Run:", "Created by"}},
	}
	for _, c := range cases {
		c.s.org, c.s.project, c.s.workspace = "o", "p", "w"
		b, err := c.s.payload()
		if err != nil {
			t.Fatal(err)
		}
		text := decode(t, b).Blocks[0].Text.Text
		if !strings.HasPrefix(text, "*"+c.title+"*\n") {
			t.Errorf("%s: %q", c.title, text)
		}
		for _, h := range c.has {
			if !strings.Contains(text, h) {
				t.Errorf("%s: no %q in %q", c.title, h, text)
			}
		}
		for _, n := range c.not {
			if strings.Contains(text, n) {
				t.Errorf("%s: %q in %q", c.title, n, text)
			}
		}
	}
}

// TestPayloadEscapes: no name can open a mention or a link. Names
// are checked when they are created, but the message does not rely on it.
func TestPayloadEscapes(t *testing.T) {
	s := subject{org: "<!channel>", project: "a&b", workspace: "<https://evil.example.com|x>", runID: "run-1",
		creator: "<@U123>", event: Errored}
	b, err := s.payload()
	if err != nil {
		t.Fatal(err)
	}
	m := decode(t, b)
	for _, text := range []string{m.Text, m.Blocks[0].Text.Text} {
		if strings.Contains(text, "<") || strings.Contains(text, ">") {
			t.Errorf("not escaped: %q", text)
		}
		for _, want := range []string{"&lt;!channel&gt;", "a&amp;b", "&lt;https://evil.example.com|x&gt;"} {
			if !strings.Contains(text, want) {
				t.Errorf("no %q in %q", want, text)
			}
		}
	}
}

func TestTestPayload(t *testing.T) {
	m := decode(t, TestPayload())
	if !strings.Contains(m.Text, "Test notification") {
		t.Errorf("%+v", m)
	}
}
