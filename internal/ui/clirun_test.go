package ui

import (
	"net/http"
	"testing"
)

// The run URL the Terraform CLI prints leads to the run page; anything
// else under that shape stays a 404, and the target is always this UI's
// run page.
func TestCLIRunURLRedirects(t *testing.T) {
	f := newFixture(t)
	const runID = "run-sWoHbauG3UsjzRQ6"
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := f.request(method, "/app/demo/kind-verify/runs/"+runID, nil, nil, nil)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/app/runs/"+runID {
			t.Errorf("%s: %d %q", method, rec.Code, rec.Header().Get("Location"))
		}
	}
	// Organization and workspace names that are also words of the UI's own
	// paths do not reach another page: no route has the CLI's shape.
	for _, path := range []string{
		"/app/runs/w/runs/" + runID,
		"/app/orgs/workspaces/runs/" + runID,
		"/app/settings/tokens/runs/" + runID,
		"/app/static/x/runs/" + runID,
		"/app/login/github/runs/" + runID,
	} {
		if rec := f.request(http.MethodGet, path, f.cookie, nil, nil); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/app/runs/"+runID {
			t.Errorf("%s: %d %q", path, rec.Code, rec.Header().Get("Location"))
		}
	}
	// The run page itself still asks for a session.
	if rec := f.request(http.MethodGet, "/app/runs/"+runID, nil, nil, nil); rec.Code != http.StatusSeeOther {
		t.Errorf("run page without a session: %d", rec.Code)
	}

	for _, path := range []string{
		"/app/demo/kind-verify/runs/",                          // no ID
		"/app/demo/kind-verify/runs/ws-sWoHbauG3UsjzRQ6",       // not a run ID
		"/app/demo/kind-verify/runs/run-short",                 // wrong length
		"/app/demo/kind-verify/runs/run-sWoHbauG3UsjzRQ6/plan", // deeper
		"/app/demo/runs/" + runID,                              // no workspace
		"/app/demo/kind-verify/search/" + runID,                // another CLI page
		"/app/demo/kind-verify/runs/run-sWoHbauG3UsjzRQ6%2F..%2F..%2Fx",
	} {
		if rec := f.request(http.MethodGet, path, f.cookie, nil, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d %q", path, rec.Code, rec.Header().Get("Location"))
		}
	}
	// Only reads are redirected.
	if rec := f.request(http.MethodPost, "/app/demo/kind-verify/runs/"+runID, f.cookie, nil, map[string]string{"Origin": publicURL}); rec.Code == http.StatusFound {
		t.Errorf("POST redirected: %q", rec.Header().Get("Location"))
	}
}
