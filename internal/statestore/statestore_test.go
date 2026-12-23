package statestore

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/awsapi"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
)

func newStore(t *testing.T) (*Store, *fakeaws.S3) {
	t.Helper()
	s3 := fakeaws.NewS3()
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(s3, env)
	if err != nil {
		t.Fatal(err)
	}
	return s, s3
}

func TestPutGet(t *testing.T) {
	s, s3 := newStore(t)
	ctx := context.Background()
	o := Object{Org: "org-a", Workspace: "ws-b", ID: "sv-c", Kind: State}
	if err := s.Put(ctx, o, []byte("state body")); err != nil {
		t.Fatal(err)
	}
	stored := s3.Objects()
	body, ok := stored["state/org-a/ws-b/sv-c.tfstate"]
	if len(stored) != 1 || !ok || bytes.Contains(body, []byte("state body")) {
		t.Fatalf("stored = %v", stored)
	}
	got, err := s.Get(ctx, o)
	if err != nil || string(got) != "state body" {
		t.Fatalf("Get = %q, %v", got, err)
	}

	// An object copied to another version's key does not open there.
	other := o
	other.ID = "sv-d"
	if err := s3.Put(ctx, "state/org-a/ws-b/sv-d.tfstate", body); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, other); err == nil {
		t.Error("moved object opened")
	}
	// Nor does the State as the JSON State of the same version.
	if err := s3.Put(ctx, "state/org-a/ws-b/sv-c.json", body); err != nil {
		t.Fatal(err)
	}
	asJSON := o
	asJSON.Kind = JSONState
	if _, err := s.Get(ctx, asJSON); err == nil {
		t.Error("State opened as JSON State")
	}
}

func TestLimits(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	if err := s.Put(ctx, Object{Org: "org-a", Workspace: "ws-b", ID: "sv-c", Kind: State}, make([]byte, MaxObject+1)); err == nil {
		t.Error("oversized object stored")
	}
	if err := s.Put(ctx, Object{Org: "org-a", Workspace: "ws-b", ID: "sv-c", Kind: "other"}, nil); err == nil || !strings.Contains(err.Error(), "unknown kind") {
		t.Errorf("unknown kind: %v", err)
	}
	if _, err := New(nil, nil); err == nil {
		t.Error("New without parts accepted")
	}
}

type deleteResult struct{ err error }

func (d deleteResult) Put(context.Context, string, []byte) error          { return nil }
func (d deleteResult) Get(context.Context, string, int64) ([]byte, error) { return nil, nil }
func (d deleteResult) Delete(context.Context, string) error               { return d.err }

// Deleting a key that holds nothing succeeds, whether S3 answers 204 or
// 404; other failures are reported.
func TestDeleteMissing(t *testing.T) {
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	o := Object{Org: "org-a", Workspace: "ws-b", ID: "sv-c", Kind: State}
	for _, c := range []struct {
		err  error
		fail bool
	}{
		{nil, false},
		{awsapi.ErrNotFound, false},
		{&awsapi.Error{Service: "s3", Op: "DeleteObject", Status: 404}, false},
		{&awsapi.Error{Service: "s3", Op: "DeleteObject", Status: 403, Code: "AccessDenied"}, true},
	} {
		s, err := New(deleteResult{c.err}, env)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(context.Background(), o); (err != nil) != c.fail {
			t.Errorf("blob error %v: Delete = %v", c.err, err)
		}
	}
}

func TestConfigObject(t *testing.T) {
	s, s3 := newStore(t)
	ctx := context.Background()
	o := Object{Org: "org-a", Workspace: "ws-b", ID: "cv-c", Kind: Config}
	if err := s.Put(ctx, o, []byte("archive")); err != nil {
		t.Fatal(err)
	}
	if _, ok := s3.Objects()["config/org-a/ws-b/cv-c.tar.gz"]; !ok {
		t.Fatalf("stored = %v", s3.Objects())
	}
	if got, err := s.Get(ctx, o); err != nil || string(got) != "archive" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	// A configuration does not open as a State of the same ID.
	if err := s3.Put(ctx, "state/org-a/ws-b/cv-c.tfstate", s3.Objects()["config/org-a/ws-b/cv-c.tar.gz"]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, Object{Org: "org-a", Workspace: "ws-b", ID: "cv-c", Kind: State}); err == nil {
		t.Error("configuration opened as a State")
	}
}

// ParseKey reads back every key Put makes and nothing else.
func TestParseKey(t *testing.T) {
	for _, o := range []Object{
		{"org-a", "ws-b", "sv-c", State}, {"org-a", "ws-b", "sv-c", JSONState}, {"org-a", "ws-b", "cv-c", Config},
		{"org-a", "ws-b", "plan-c", PlanFile}, {"org-a", "ws-b", "plan-c", PlanJSON},
	} {
		key, err := o.Key()
		if err != nil {
			t.Fatal(err)
		}
		if got, err := ParseKey(key); err != nil || got != o {
			t.Errorf("ParseKey(%q) = %+v, %v", key, got, err)
		}
	}
	for _, key := range []string{
		"", "state/", "state/org-a/ws-b/sv-c", "state/org-a/ws-b/sv-c.bin", "state/org-a/sv-c.tfstate",
		"state/org-a/ws-b/x/sv-c.tfstate", "config/org-a/ws-b/cv-c.json", "plan/org-a/ws-b/p.c.json",
		"other/org-a/ws-b/sv-c.tfstate", "state/org a/ws-b/sv-c.tfstate", "state//ws-b/sv-c.tfstate",
	} {
		if o, err := ParseKey(key); err == nil {
			t.Errorf("ParseKey(%q) = %+v", key, o)
		}
	}
}
