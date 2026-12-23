package vcslink

import (
	"context"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/jackc/pgx/v5"
)

func TestCheck(t *testing.T) {
	ok := Settings{Branch: "main", WorkingDirectory: "envs/prod", TriggerPrefixes: []string{"modules"}}
	if err := ok.Check(); err != nil {
		t.Errorf("%+v: %v", ok, err)
	}
	many := make([]string, MaxTriggerPrefixes+1)
	for i := range many {
		many[i] = "m"
	}
	for _, s := range []Settings{
		{Branch: ""},
		{Branch: strings.Repeat("b", 256)},
		{Branch: "main", WorkingDirectory: "/abs"},
		{Branch: "main", WorkingDirectory: "a/../b"},
		{Branch: "main", WorkingDirectory: "a/"},
		{Branch: "main", WorkingDirectory: "."},
		{Branch: "main", TriggerPrefixes: []string{`a\b`}},
		{Branch: "main", TriggerPrefixes: []string{strings.Repeat("p", MaxPathBytes+1)}},
		{Branch: "main", TriggerPrefixes: many},
	} {
		if err := s.Check(); err == nil {
			t.Errorf("%.80v was accepted", s)
		}
	}
}

func TestParseRepo(t *testing.T) {
	if o, n, err := ParseRepo("example-org/infra"); err != nil || o != "example-org" || n != "infra" {
		t.Errorf("ParseRepo = %q %q %v", o, n, err)
	}
	for _, s := range []string{"", "infra", "/infra", "example-org/", "a/b/c"} {
		if _, _, err := ParseRepo(s); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
}

// An installation stays the App's it was first recorded for.
func TestRecordInstallation(t *testing.T) {
	_, pool := dbtest.Migrated(t)
	ctx := context.Background()
	record := func(id int64, app *string) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return RecordInstallation(ctx, tx, githubapp.Installation{ID: id, AccountLogin: "example-org", AccountID: 2002}, app)
		})
	}
	teamA, teamB := "team-a", "team-b"
	if err := record(1, nil); err != nil {
		t.Fatal(err)
	}
	if err := record(2, &teamA); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id  int64
		app *string
		ok  bool
	}{{1, nil, true}, {1, &teamA, false}, {2, &teamA, true}, {2, &teamB, false}, {2, nil, false}} {
		if err := record(c.id, c.app); (err == nil) != c.ok {
			t.Errorf("installation %d as %v: %v", c.id, c.app, err)
		}
	}
}
