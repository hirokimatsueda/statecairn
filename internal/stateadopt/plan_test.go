package stateadopt

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/id"
)

var since = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

// row is one exported audit row, as internal/auditexport writes it.
func row(n int, at time.Time, org, action, target, outcome string, details map[string]any) string {
	b, err := json.Marshal(map[string]any{"id": n, "occurred_at": at, "organization_id": org, "principal_id": "system",
		"action": action, "target_type": "state_version", "target_id": target, "outcome": outcome, "request_id": nil,
		"source_ip": nil, "details": details, "xact_id": "1"})
	if err != nil {
		panic(err)
	}
	return string(b) + "\n"
}

func TestPlan(t *testing.T) {
	f := newFixture(t)
	after := since.Add(time.Minute)
	sv := func() string { return id.New("sv") }
	run, cli, noUpload, rolled, early, orgless, other, twinA, twinB, old := sv(), sv(), sv(), sv(), sv(), sv(), sv(), sv(), sv(), sv()
	otherWS := id.New("ws")
	created := func(n int, target string, serial int, viaRun bool) string {
		d := map[string]any{"workspace_id": f.ws, "serial": serial}
		if viaRun {
			d["run_id"] = f.run
		}
		return row(n, after, f.org, "state_version.create", target, "success", d)
	}
	var b strings.Builder
	for _, l := range []string{
		created(1, run, 2, true),
		created(2, cli, 3, false),
		row(3, after, f.org, "state_version.upload", cli, "success", map[string]any{"kind": "state-json"}),
		row(4, after, f.org, "state_version.upload", cli, "success", map[string]any{"kind": "state"}),
		created(5, noUpload, 4, false),
		row(6, after, f.org, "state_version.upload", noUpload, "success", map[string]any{"kind": "state-json"}),
		row(7, after, f.org, "state_version.rollback", rolled, "success", map[string]any{"workspace_id": f.ws, "serial": 5}),
		row(8, since, f.org, "state_version.create", early, "success", map[string]any{"workspace_id": f.ws, "serial": 6, "run_id": f.run}),
		row(9, after, "org-0123456789abcdef", "state_version.create", orgless, "success", map[string]any{"workspace_id": f.ws, "serial": 7, "run_id": f.run}),
		row(10, after, f.org, "state_version.create", other, "success", map[string]any{"workspace_id": otherWS, "serial": 1, "run_id": f.run}),
		created(11, f.v1, 1, true),
		created(12, twinA, 8, true),
		created(13, twinB, 8, true),
		created(14, old, 0, true),
		row(15, after, f.org, "state_version.rollback", sv(), "error", map[string]any{"workspace_id": f.ws, "serial": 9}),
		"\n",
		created(1, run, 2, true), // written twice by the export
	} {
		b.WriteString(l)
	}
	found := NewFound(since)
	if err := found.Read(strings.NewReader(b.String())); err != nil {
		t.Fatal(err)
	}
	plans, err := found.Plan(context.Background(), f.app)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range plans {
		for _, v := range p.Versions {
			got = append(got, fmt.Sprintf("%s %s %d %s", p.Workspace, v.ID, v.Serial, v.Skip))
		}
	}
	want := []string{
		fmt.Sprintf("%s %s 0 %s", f.ws, old, SkipNotNewer),
		fmt.Sprintf("%s %s 1 %s", f.ws, f.v1, SkipKnown),
		fmt.Sprintf("%s %s 2 ", f.ws, run),
		fmt.Sprintf("%s %s 3 ", f.ws, cli),
		fmt.Sprintf("%s %s 4 %s", f.ws, noUpload, SkipNoUpload),
		fmt.Sprintf("%s %s 5 ", f.ws, rolled),
		fmt.Sprintf("%s %s 7 %s", f.ws, orgless, SkipNoWorkspace),
		fmt.Sprintf("%s %s 8 %s", f.ws, min(twinA, twinB), SkipSameSerial),
		fmt.Sprintf("%s %s 8 %s", f.ws, max(twinA, twinB), SkipSameSerial),
		fmt.Sprintf("%s %s 1 %s", otherWS, other, SkipNoWorkspace),
	}
	if f.ws > otherWS {
		want = append(want[len(want)-1:], want[:len(want)-1]...)
	}
	if !slices.Equal(got, want) {
		t.Errorf("plan\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, p := range plans {
		if p.Workspace != f.ws {
			continue
		}
		if p.Locked || !slices.Equal(p.Adopt(), []Version{{run, 2}, {cli, 3}, {rolled, 5}}) {
			t.Errorf("adopt %+v", p)
		}
	}

	// A locked workspace is marked.
	f.lock()
	if plans, err = found.Plan(context.Background(), f.app); err != nil {
		t.Fatal(err)
	}
	for _, p := range plans {
		if p.Workspace == f.ws && !p.Locked {
			t.Error("locked workspace not marked")
		}
	}
}

func TestPlanTooMany(t *testing.T) {
	f := newFixture(t)
	found := NewFound(since)
	var b strings.Builder
	for i := range MaxVersions + 1 {
		b.WriteString(row(i, since.Add(time.Second), f.org, "state_version.create", id.New("sv"), "success",
			map[string]any{"workspace_id": f.ws, "serial": 2 + i, "run_id": f.run}))
	}
	if err := found.Read(strings.NewReader(b.String())); err != nil {
		t.Fatal(err)
	}
	plans, err := found.Plan(context.Background(), f.app)
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || len(plans[0].Adopt()) != MaxVersions || plans[0].Versions[MaxVersions].Skip != SkipTooMany {
		t.Errorf("plans %+v", plans)
	}
}

func TestReadRefuses(t *testing.T) {
	after := since.Add(time.Minute)
	for name, in := range map[string]string{
		"not JSON":        "{\n",
		"no workspace":    row(1, after, "org-0123456789abcdef", "state_version.create", id.New("sv"), "success", map[string]any{"serial": 1}),
		"no serial":       row(1, after, "org-0123456789abcdef", "state_version.create", id.New("sv"), "success", map[string]any{"workspace_id": id.New("ws")}),
		"bad version ID":  row(1, after, "org-0123456789abcdef", "state_version.create", "sv-../x", "success", map[string]any{"workspace_id": id.New("ws"), "serial": 1}),
		"line too long":   strings.Repeat("x", maxAuditLine+1),
		"bad workspaceID": row(1, after, "org-0123456789abcdef", "state_version.rollback", id.New("sv"), "success", map[string]any{"workspace_id": "../ws", "serial": 1}),
	} {
		if err := NewFound(since).Read(strings.NewReader(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Rows of other actions, or before the time, are not checked.
	ok := row(1, since, "org-0123456789abcdef", "state_version.create", "sv-../x", "success", nil) +
		row(2, since.Add(time.Minute), "org-0123456789abcdef", "workspace.create", "ws-x", "success", nil)
	if err := NewFound(since).Read(strings.NewReader(ok)); err != nil {
		t.Errorf("other rows: %v", err)
	}
}
