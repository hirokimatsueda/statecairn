package vcsrun

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/githubapp"
)

// racingGitHub moves the branch's head, and calls during, while the first
// push's head is being checked; it serves any commit's archive.
type racingGitHub struct {
	*fakeGitHub
	mu     sync.Mutex
	head   string
	during func()
}

func (g *racingGitHub) BranchHead(context.Context, githubapp.Repo, string) (string, bool, error) {
	g.mu.Lock()
	head, during := g.head, g.during
	g.during = nil
	g.mu.Unlock()
	if during != nil {
		during()
	}
	return head, true, nil
}

func (g *racingGitHub) Tarball(context.Context, githubapp.Repo, string, int64) ([]byte, error) {
	return g.archive, nil
}

// A push checked before another but processed after it must not make its
// older commit the latest push: the pushes of a repository are processed
// one at a time.
func TestPushesOfARepositoryInOrder(t *testing.T) {
	f := newFixture(t)
	g := &racingGitHub{fakeGitHub: f.gh, head: sha1st}
	f.p.GitHub = g
	second := make(chan error, 1)
	g.during = func() {
		// B is pushed on top of A while A's head is checked, and its event
		// is taken by another process.
		g.mu.Lock()
		g.head = sha2nd
		g.mu.Unlock()
		go func() {
			e := f.pushEvent()
			e.After, e.DeliveryID = sha2nd, "d-2"
			second <- f.p.Process(context.Background(), "push", e)
		}()
		// Without the lock, B would be done before A goes on.
		select {
		case err := <-second:
			second <- err
		case <-time.After(time.Second):
		}
	}
	if err := f.p.Process(context.Background(), "push", f.pushEvent()); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if l := f.latest(); l.SHA != sha2nd || l.Problem != "" {
		t.Errorf("the latest push is %s (%s), want %s", l.SHA, l.Problem, sha2nd)
	}
}
