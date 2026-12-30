package ui

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/id"
)

// runIDPattern is the form of a run ID (id.New("run")).
var runIDPattern = regexp.MustCompile(`^run-[0-9A-Za-z]{` + strconv.Itoa(id.Length) + `}$`)

// cliRunPage maps the run URL the Terraform CLI prints,
// /app/{organization}/{workspace}/runs/{run-id}, to the UI's run page
// /app/runs/{run-id}. The CLI builds that URL itself in the shape of HCP
// Terraform's UI (terraform v1.17.1, internal/cloud backend_plan.go and
// backend_apply.go; observed in the kind verification environment on
// 2026-11-27). It cannot be a pattern of the mux: it
// would conflict with GET /app/runs/{id}/{phase}/log.json.
//
// Only the run ID is used. The organization and workspace in the URL are
// not checked: the run page authorizes the viewer by the run itself, and a
// run that does not exist or is not readable is a 404 there. The ID must
// be a run ID, so that the target is always a path of this UI.
func cliRunPage(r *http.Request) (string, bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/app/"), "/")
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] != "runs" || !runIDPattern.MatchString(parts[3]) {
		return "", false
	}
	return "/app/runs/" + parts[3], true
}
