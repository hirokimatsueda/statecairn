package ui

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func (o *orgFixture) tagMap() map[string]string {
	o.t.Helper()
	rows, err := o.admin.Query(context.Background(), `SELECT key, value FROM workspace_tags WHERE workspace_id = $1`, o.wsID)
	if err != nil {
		o.t.Fatal(err)
	}
	defer rows.Close()
	tags := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			o.t.Fatal(err)
		}
		tags[k] = v
	}
	return tags
}

func (o *orgFixture) audits(outcome string) []string {
	o.t.Helper()
	rows, err := o.admin.Query(context.Background(), `SELECT action || ' ' || COALESCE(details->>'op', '') || ' ' || COALESCE(details->>'via', '') || ' ' || COALESCE(details->>'tag_keys', '')
FROM audit_log WHERE target_id = $1 AND outcome = $2 ORDER BY id`, o.wsID, outcome)
	if err != nil {
		o.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			o.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

const (
	overviewPage = "/app/orgs/example-org/workspaces/w"
	addTagPath   = overviewPage + "/tags"
	rmTagPath    = overviewPage + "/tags/remove"
)

// maintain adds, changes and removes tags one at a time; each change is
// audited with its key, not its value.
func TestEditTags(t *testing.T) {
	o := newOrgFixture(t, "maintain")
	_, body := o.get(overviewPage)
	if !strings.Contains(body, `action="`+addTagPath+`"`) {
		t.Fatalf("a maintainer is not offered the tag form:\n%s", body)
	}

	for _, f := range []url.Values{{"key": {"env"}, "value": {"devvalue7"}}, {"key": {"team"}}, {"key": {"env"}, "value": {"prodvalue7"}}} {
		rec := o.postForm(addTagPath, f)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != overviewPage+"#tags" {
			t.Fatalf("add %v: %d %s", f, rec.Code, rec.Body)
		}
	}
	if got := o.tagMap(); len(got) != 2 || got["env"] != "prodvalue7" || got["team"] != "" {
		t.Errorf("tags = %v", got)
	}
	_, body = o.get(overviewPage)
	if !strings.Contains(body, `<input type="hidden" name="key" value="team">`) {
		t.Errorf("no remove button for team:\n%s", body)
	}

	if rec := o.postForm(rmTagPath, url.Values{"key": {"env"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body)
	}
	// Removing a key the workspace does not have succeeds and changes nothing.
	if rec := o.postForm(rmTagPath, url.Values{"key": {"missing"}}); rec.Code != http.StatusSeeOther {
		t.Errorf("remove a missing key: %d", rec.Code)
	}
	if got := o.tagMap(); len(got) != 1 || got["team"] != "" {
		t.Errorf("tags after remove = %v", got)
	}
	want := []string{
		`workspace.update_tags add ui ["env"]`, `workspace.update_tags add ui ["team"]`,
		`workspace.update_tags add ui ["env"]`, `workspace.update_tags remove ui ["env"]`,
	}
	if got := o.audits("success"); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("audit:\n%v\nwant\n%v", got, want)
	}
	var values int
	if err := o.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE details::text LIKE '%value7%'`).Scan(&values); err != nil || values != 0 {
		t.Errorf("tag values in the audit log: %d, %v", values, err)
	}
}

// Roles below maintain see no form and are refused, and the refusal is
// audited; a workspace the user cannot read is not found.
func TestEditTagsRefused(t *testing.T) {
	for _, role := range []string{"read", "plan", "write"} {
		t.Run(role, func(t *testing.T) {
			o := newOrgFixture(t, role)
			if _, body := o.get(overviewPage); strings.Contains(body, "/tags") {
				t.Errorf("%s is offered the tag form", role)
			}
			if rec := o.postForm(addTagPath, url.Values{"key": {"env"}}); rec.Code != http.StatusForbidden {
				t.Errorf("add: %d", rec.Code)
			}
			if rec := o.postForm(rmTagPath, url.Values{"key": {"env"}}); rec.Code != http.StatusForbidden {
				t.Errorf("remove: %d", rec.Code)
			}
			if got := o.audits("denied"); len(got) != 2 || !strings.HasPrefix(got[0], "workspace.update ") {
				t.Errorf("denied audit: %v", got)
			}
			if len(o.tagMap()) != 0 {
				t.Error("a tag was added")
			}
		})
	}
	o := newOrgFixture(t, "")
	if rec := o.postForm(addTagPath, url.Values{"key": {"env"}}); rec.Code != http.StatusNotFound {
		t.Errorf("no role: %d", rec.Code)
	}
	if rec := o.postForm("/app/orgs/example-org/workspaces/missing/tags", url.Values{"key": {"env"}}); rec.Code != http.StatusNotFound {
		t.Errorf("missing workspace: %d", rec.Code)
	}
}

// Without the CSRF token or from another origin, nothing changes.
func TestEditTagsCSRF(t *testing.T) {
	o := newOrgFixture(t, "maintain")
	if rec := o.request(http.MethodPost, addTagPath, o.cookie, url.Values{"key": {"env"}}, map[string]string{"Origin": publicURL}); rec.Code != http.StatusForbidden {
		t.Errorf("without the CSRF token: %d", rec.Code)
	}
	form := url.Values{"key": {"env"}, "csrf_token": {o.csrfToken()}}
	if rec := o.request(http.MethodPost, addTagPath, o.cookie, form, map[string]string{"Origin": "https://evil.example.com"}); rec.Code != http.StatusForbidden {
		t.Errorf("from another origin: %d", rec.Code)
	}
	if len(o.tagMap()) != 0 {
		t.Error("a tag was added")
	}
}

// Keys and values of the wrong form, and a 65th tag, are refused without
// changing anything.
func TestEditTagsInvalid(t *testing.T) {
	o := newOrgFixture(t, "maintain")
	for _, f := range []url.Values{
		{"key": {""}}, {"key": {"a b"}}, {"key": {strings.Repeat("k", 129)}}, {"key": {"<b>"}},
		{"key": {"k"}, "value": {strings.Repeat("v", 257)}}, {"key": {"k"}, "value": {"\xff"}},
	} {
		if rec := o.postForm(addTagPath, f); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("add %q: %d", f.Encode(), rec.Code)
		}
	}
	if rec := o.postForm(rmTagPath, url.Values{"key": {"a b"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("remove an invalid key: %d", rec.Code)
	}
	if len(o.tagMap()) != 0 {
		t.Fatal("a tag was added")
	}

	o.exec(`INSERT INTO workspace_tags (workspace_id, key, value) SELECT $1, 'k' || i, '' FROM generate_series(1, 64) i`, o.wsID)
	if rec := o.postForm(addTagPath, url.Values{"key": {"one-more"}}); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "at most 64 tags") {
		t.Errorf("65th tag: %d %s", rec.Code, rec.Body)
	}
	// Changing the value of an existing key is not a new tag.
	if rec := o.postForm(addTagPath, url.Values{"key": {"k1"}, "value": {"x"}}); rec.Code != http.StatusSeeOther {
		t.Errorf("change at 64 tags: %d", rec.Code)
	}
	if got := o.tagMap(); len(got) != 64 || got["k1"] != "x" {
		t.Errorf("%d tags, k1=%q", len(got), got["k1"])
	}
	if got := o.audits("success"); len(got) != 1 {
		t.Errorf("audit after refusals: %v", got)
	}
}
