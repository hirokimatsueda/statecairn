package ui

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/wsvars"
)

// The variables page shows every variable's key and settings, and the
// values of the non-sensitive ones, escaped; a long value is folded. A
// sensitive value is never shown.
func TestVariablesPage(t *testing.T) {
	o := newOrgFixture(t, "read")
	secrets, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	add := func(key, category, value string, sensitive bool) {
		t.Helper()
		varID := id.New("var")
		sealed, err := wsvars.Seal(context.Background(), secrets, o.orgID, o.wsID, varID, value)
		if err != nil {
			t.Fatal(err)
		}
		o.exec(`INSERT INTO variables (id, workspace_id, key, category, sensitive, description, value_ciphertext) VALUES ($1, $2, $3, $4, $5, 'about <i>it</i>', $6)`,
			varID, o.wsID, key, category, sensitive, sealed)
	}
	add("region", "terraform", "<script>ap-northeast-1</script>", false)
	add("DB_PASSWORD", "env", "very-secret-value", true)
	long := strings.Repeat("a", valuePreview) + "TAIL"
	add("long", "terraform", long, false)

	path := "/app/orgs/example-org/workspaces/w/variables"
	// Without the secrets key no value is shown.
	code, body := o.get(path)
	if code != http.StatusOK || !strings.Contains(body, "region") || strings.Contains(body, "ap-northeast-1") || !strings.Contains(body, "the secrets key is not configured") {
		t.Errorf("without the key: %d\n%s", code, body)
	}

	o.h, err = NewHandler(o.app, Options{PublicURL: publicURL, Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	code, body = o.get(path)
	if code != http.StatusOK {
		t.Fatalf("page: %d", code)
	}
	for _, want := range []string{"&lt;script&gt;ap-northeast-1&lt;/script&gt;", "DB_PASSWORD", "Sensitive (write-only)", "Environment",
		"about &lt;i&gt;it&lt;/i&gt;", "<details>", "TAIL"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, bad := range []string{"very-secret-value", "<script>ap", "<i>it</i>"} {
		if strings.Contains(body, bad) {
			t.Errorf("page holds %q", bad)
		}
	}
	if code, body := o.get("/app/orgs/example-org/workspaces/w/runs"); code != http.StatusOK || !strings.Contains(body, `href="`+path+`"`) {
		t.Errorf("the workspace tabs do not link the variables: %d", code)
	}

	// Like the API, the page needs read on the workspace.
	o.exec(`DELETE FROM project_team_roles`)
	if code, _ := o.get(path); code != http.StatusNotFound {
		t.Errorf("without a role: %d", code)
	}
}
