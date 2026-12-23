package vcsrun

import (
	"context"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/githubapp"
)

// The event's sender, who may have pushed to the pull request's branch,
// must be allowed to plan too, not only the author.
func TestSenderMustPlan(t *testing.T) {
	for name, c := range map[string]struct {
		sender  int64
		planned bool
	}{
		"author":           {31, true},
		"writer":           {33, true},
		"no role":          {32, false},
		"not a statecairn": {99, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.processBy(c.sender)
			if planned := len(f.runs()) == 1; planned != c.planned {
				t.Fatalf("planned %v, check runs %+v", planned, f.gh.created)
			}
			if !c.planned && (len(f.gh.created) != 1 || f.gh.created[0].Summary != reasonSender || f.gh.tarballs != 0) {
				t.Errorf("check runs %+v", f.gh.created)
			}
		})
	}
}

// A fork's pull request gets one check run for the repository, before its
// files are read.
func TestForkRefusedOnce(t *testing.T) {
	f := newFixture(t)
	f.gh.files = []string{"modules/vpc/main.tf"} // would concern both workspaces
	f.gh.pr.HeadRepoID = ptr(int64(556))
	f.process()
	if len(f.gh.created) != 1 || f.gh.created[0].Name != "statecairn" || f.gh.created[0].Conclusion != githubapp.ConclusionNeutral {
		t.Errorf("check runs %+v", f.gh.created)
	}
}

// A push is planned once per delivery: the same commit pushed again (a
// branch moved back to it) is planned again.
func TestPushOncePerDelivery(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.push(33, false)
	e := f.pushEvent()
	e.DeliveryID = "d-2"
	if err := f.p.Process(ctx, "push", e); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.admin.QueryRow(ctx, `SELECT count(*) FROM runs WHERE vcs_pr_number IS NULL AND vcs_commit_sha = $1`, sha1st).Scan(&n); err != nil || n != 4 {
		t.Errorf("%d runs, %v", n, err)
	}
	e.DeliveryID = ""
	if err := f.p.Process(ctx, "push", e); err == nil {
		t.Error("a push without its delivery was taken")
	}
}
