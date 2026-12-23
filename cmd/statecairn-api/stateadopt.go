package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/stateadopt"
)

// Bounds of how long adopt-state-versions waits for the API.
const (
	defaultAdoptWait = 5 * time.Minute
	adoptPoll        = time.Second
)

// adoptMessages explain the codes of a failed adoption
// (internal/stateadopt).
var adoptMessages = map[string]string{
	stateadopt.CodeWorkspaceLocked: "the workspace is locked; unlock it and run the command again",
	stateadopt.CodeUploadPending:   "a State upload is pending in the workspace",
	stateadopt.CodeStateChanged:    "the workspace's State changed meanwhile; run the command again",
	stateadopt.CodeBodyMissing:     "the State of a version is not in the bucket",
	stateadopt.CodeBodyMismatch:    "the State of a version does not carry the serial the audit log gives",
	stateadopt.CodeInterrupted:     "the adoption was interrupted",
	stateadopt.CodeInternal:        "the API failed; see its logs",
}

// filesFlag collects a flag given more than once.
type filesFlag []string

func (f *filesFlag) String() string     { return strings.Join(*f, ",") }
func (f *filesFlag) Set(s string) error { *f = append(*f, s); return nil }

// runAdoptStateVersions registers again the state versions written after
// a restored backup. It reads the
// exported audit log, lists what it finds workspace by workspace, and
// unless -dry-run asks the API, which alone may open the State, to
// register them: one request per workspace.
func runAdoptStateVersions(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("adopt-state-versions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var files filesFlag
	fs.Var(&files, "audit", "a file of the exported audit log (JSON Lines); repeat for each file")
	since := fs.String("since", "", "time of the restored backup (RFC 3339); versions written after it are adopted")
	dryRun := fs.Bool("dry-run", false, "only list what would be adopted")
	reason := fs.String("reason", "", fmt.Sprintf("why, for the audit log (1 to %d characters; not with -dry-run)", stateadopt.MaxReason))
	wait := fs.Duration("wait", defaultAdoptWait, fmt.Sprintf("how long to wait for the results (at most %s)", stateadopt.RequestTTL))
	if err := fs.Parse(args); err != nil {
		return err
	}
	t, err := time.Parse(time.RFC3339, *since)
	if len(files) == 0 || err != nil || (*reason == "") != *dryRun || *wait <= 0 || *wait > stateadopt.RequestTTL || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	found := stateadopt.NewFound(t)
	for _, name := range files {
		if err := readAuditFile(found, name); err != nil {
			return err
		}
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	plans, err := found.Plan(ctx, conn)
	if err != nil {
		return err
	}
	if len(plans) == 0 {
		_, err := fmt.Fprintf(stdout, "no state version written after %s in the audit log\n", t.UTC().Format(time.RFC3339))
		return err
	}
	for _, p := range plans {
		if err := printAdoptPlan(stdout, p); err != nil {
			return err
		}
	}
	if *dryRun {
		return nil
	}

	type asked struct {
		reqID string
		plan  stateadopt.WorkspacePlan
	}
	var requests []asked
	var failed bool
	for _, p := range plans {
		vs := p.Adopt()
		if len(vs) == 0 || p.Locked {
			continue
		}
		reqID, err := stateadopt.Request(ctx, conn, p.Workspace, vs, *reason)
		if err != nil {
			fmt.Fprintf(stderr, "%s: not asked: %v\n", p.Workspace, err)
			failed = true
			continue
		}
		requests = append(requests, asked{reqID, p})
	}
	if len(requests) > 0 {
		fmt.Fprintf(stderr, "asked the API for %d workspace(s); waiting\n", len(requests))
	}
	deadline := time.Now().Add(*wait)
	for len(requests) > 0 {
		var open []asked
		for _, a := range requests {
			res, err := stateadopt.Lookup(ctx, conn, a.reqID)
			if err != nil {
				return err
			}
			if !res.Status.Done() {
				open = append(open, a)
				continue
			}
			if err := printAdoptResult(stdout, a.reqID, a.plan, res); err != nil {
				return err
			}
			failed = failed || res.Status != stateadopt.Succeeded
		}
		if requests = open; len(requests) == 0 {
			break
		}
		if !time.Now().Before(deadline) {
			for _, a := range requests {
				fmt.Fprintf(stderr, "%s: request %s is not done yet; see list-state-versions later (a request not taken within %s expires)\n",
					a.plan.Workspace, a.reqID, stateadopt.RequestTTL)
			}
			return errors.New("some requests are not done")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(adoptPoll):
		}
	}
	if failed {
		return errors.New("some workspaces were not adopted")
	}
	return nil
}

func readAuditFile(found *stateadopt.Found, name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := found.Read(f); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// printAdoptPlan prints one line per version found: adopt, or skip with why.
func printAdoptPlan(w io.Writer, p stateadopt.WorkspacePlan) error {
	for _, v := range p.Versions {
		var err error
		switch {
		case v.Skip != "":
			_, err = fmt.Fprintf(w, "skip  %s %s serial=%d %s\n", p.Workspace, v.ID, v.Serial, v.Skip)
		case p.Locked:
			_, err = fmt.Fprintf(w, "skip  %s %s serial=%d workspace_locked\n", p.Workspace, v.ID, v.Serial)
		default:
			_, err = fmt.Fprintf(w, "adopt %s %s serial=%d\n", p.Workspace, v.ID, v.Serial)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func printAdoptResult(w io.Writer, reqID string, p stateadopt.WorkspacePlan, res stateadopt.Result) error {
	switch res.Status {
	case stateadopt.Succeeded:
		none := map[string]bool{}
		for _, id := range res.WithoutOutputs {
			none[id] = true
		}
		for _, v := range p.Adopt() {
			line := fmt.Sprintf("adopted %s %s serial=%d", p.Workspace, v.ID, v.Serial)
			if none[v.ID] {
				line += " without-outputs"
			}
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
		return nil
	case stateadopt.Expired:
		_, err := fmt.Fprintf(w, "failed  %s request %s expired: no API process took it\n", p.Workspace, reqID)
		return err
	}
	msg := adoptMessages[res.Error]
	if msg == "" {
		msg = res.Error
	}
	if res.ErrorVersion != "" {
		msg += " (" + res.ErrorVersion + ")"
	}
	_, err := fmt.Fprintf(w, "failed  %s request %s: %s; nothing was adopted in the workspace\n", p.Workspace, reqID, msg)
	return err
}
