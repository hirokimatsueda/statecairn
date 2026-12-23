package jsonapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPaginationMeta(t *testing.T) {
	type want struct {
		current, totalPages, totalCount int
		prev, next                      any // nil or float64 after JSON decoding
	}
	cases := []struct {
		name  string
		page  Page
		total int
		want  want
	}{
		{"empty", Page{1, 20}, 0, want{1, 1, 0, nil, nil}},
		{"one partial page", Page{1, 20}, 5, want{1, 1, 5, nil, nil}},
		{"exact page", Page{1, 20}, 20, want{1, 1, 20, nil, nil}},
		{"first of three", Page{1, 20}, 41, want{1, 3, 41, nil, 2.0}},
		{"middle", Page{2, 20}, 41, want{2, 3, 41, 1.0, 3.0}},
		{"last", Page{3, 20}, 41, want{3, 3, 41, 2.0, nil}},
		{"beyond the end", Page{5, 20}, 41, want{5, 3, 41, 3.0, nil}},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		WriteCollection(rec, http.StatusOK, nil, c.page, c.total, nil)

		var doc struct {
			Data []any `json:"data"`
			Meta struct {
				Pagination map[string]any `json:"pagination"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if doc.Data == nil {
			t.Errorf("%s: data must be [] rather than null", c.name)
		}
		p := doc.Meta.Pagination
		got := want{int(p["current-page"].(float64)), int(p["total-pages"].(float64)), int(p["total-count"].(float64)), p["prev-page"], p["next-page"]}
		if got != c.want {
			t.Errorf("%s: pagination = %+v, want %+v", c.name, got, c.want)
		}
		for _, k := range []string{"prev-page", "next-page"} {
			if _, ok := p[k]; !ok {
				t.Errorf("%s: %s missing (must be present, possibly null)", c.name, k)
			}
		}
		// The CLI stops when current-page >= total-pages; walking from
		// page 1 must therefore end.
		if c.page.Number >= got.totalPages && got.next != nil {
			t.Errorf("%s: next-page set on the last page", c.name)
		}
	}
}

func TestParsePage(t *testing.T) {
	ok := []struct {
		query string
		want  Page
	}{
		{"", Page{1, DefaultPageSize}},
		{"page%5Bnumber%5D=3&page%5Bsize%5D=50", Page{3, 50}},
		{"page[number]=2", Page{2, DefaultPageSize}},
		{"page[size]=1000", Page{1, MaxPageSize}},
		{"page[number]=1000000", Page{MaxPageNumber, DefaultPageSize}},
	}
	for _, c := range ok {
		got, err := ParsePage(httptest.NewRequest(http.MethodGet, "/x?"+c.query, nil))
		if err != nil || got != c.want {
			t.Errorf("%q: got %+v, %v; want %+v", c.query, got, err, c.want)
		}
	}
	for _, q := range []string{"page[number]=0", "page[number]=-1", "page[size]=0", "page[size]=abc", "page[number]=1.5", "page[number]=1000001", "page[number]=9223372036854775807"} {
		_, err := ParsePage(httptest.NewRequest(http.MethodGet, "/x?"+q, nil))
		if statusOf(err) != http.StatusBadRequest {
			t.Errorf("%q: err = %v, want 400", q, err)
		}
	}
	if off := (Page{Number: 3, Size: 20}).Offset(); off != 40 {
		t.Errorf("Offset = %d, want 40", off)
	}
}

func TestParseInclude(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/x?include=plan,workspace", nil)
	got, err := ParseInclude(r, "workspace", "plan")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v", got, err)
	}
	if got, err := ParseInclude(httptest.NewRequest(http.MethodGet, "/x", nil), "plan"); err != nil || got != nil {
		t.Errorf("no include: got %v, %v", got, err)
	}

	_, err = ParseInclude(httptest.NewRequest(http.MethodGet, "/x?include=plan,secrets", nil), "plan")
	if statusOf(err) != http.StatusBadRequest {
		t.Fatalf("err = %v, want 400", err)
	}
	// go-tfe maps a 400 whose message contains "include parameter" to
	// ErrInvalidIncludeValue.
	rec := httptest.NewRecorder()
	WriteError(rec, err)
	if !strings.Contains(rec.Body.String(), "include parameter") {
		t.Errorf("error body %s does not mention the include parameter", rec.Body)
	}
}

type testAttrs struct {
	Name        string `json:"name"`
	AutoApply   *bool  `json:"auto-apply"`
	Description string `json:"description"`
}

func newRequest(body, contentType string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	return r
}

func TestDecodeResource(t *testing.T) {
	body := `{"data":{"type":"workspaces","attributes":{"name":"ws","auto-apply":true,"unknown-attr":1},` +
		`"relationships":{"project":{"data":{"type":"projects","id":"prj-1"}},"empty":{"data":null}}}}`
	var attrs testAttrs
	rr, err := DecodeResource(httptest.NewRecorder(), newRequest(body, MediaType), "workspaces", 1<<10, &attrs)
	if err != nil {
		t.Fatal(err)
	}
	if attrs.Name != "ws" || attrs.AutoApply == nil || !*attrs.AutoApply {
		t.Errorf("attributes = %+v", attrs)
	}

	id, ok, err := rr.ToOneID("project", "projects")
	if err != nil || !ok || id != "prj-1" {
		t.Errorf("project = %q, %v, %v", id, ok, err)
	}
	if _, ok, err := rr.ToOneID("empty", "projects"); ok || err != nil {
		t.Errorf("null relationship: ok=%v err=%v", ok, err)
	}
	if _, ok, err := rr.ToOneID("absent", "projects"); ok || err != nil {
		t.Errorf("absent relationship: ok=%v err=%v", ok, err)
	}
	if _, _, err := rr.ToOneID("project", "organizations"); statusOf(err) != http.StatusConflict {
		t.Errorf("relationship type mismatch: err = %v, want 409", err)
	}
}

func TestDecodeResourceRejects(t *testing.T) {
	valid := `{"data":{"type":"workspaces","attributes":{"name":"ws"}}}`
	cases := []struct {
		name, body, contentType string
		want                    int
	}{
		{"no content type", valid, "", http.StatusUnsupportedMediaType},
		{"plain JSON", valid, "application/json", http.StatusUnsupportedMediaType},
		{"media type parameter", valid, MediaType + "; ext=x", http.StatusUnsupportedMediaType},
		{"too large", `{"data":{"type":"workspaces","attributes":{"name":"` + strings.Repeat("a", 2048) + `"}}}`, MediaType, http.StatusRequestEntityTooLarge},
		{"not JSON", `{"data":`, MediaType, http.StatusBadRequest},
		{"trailing data", valid + `{}`, MediaType, http.StatusBadRequest},
		{"no data", `{}`, MediaType, http.StatusBadRequest},
		{"data is a list", `{"data":[]}`, MediaType, http.StatusBadRequest},
		{"wrong type", `{"data":{"type":"projects","attributes":{"name":"ws"}}}`, MediaType, http.StatusConflict},
		{"attribute of wrong JSON type", `{"data":{"type":"workspaces","attributes":{"name":1}}}`, MediaType, http.StatusBadRequest},
		{"relationship not an object", `{"data":{"type":"workspaces","relationships":{"project":1}}}`, MediaType, http.StatusBadRequest},
	}
	for _, c := range cases {
		var attrs testAttrs
		_, err := DecodeResource(httptest.NewRecorder(), newRequest(c.body, c.contentType), "workspaces", 1<<10, &attrs)
		if statusOf(err) != c.want {
			t.Errorf("%s: err = %v, want status %d", c.name, err, c.want)
		}
	}
}

func TestWriteResource(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteResource(rec, http.StatusCreated, Resource{
		Type:       "workspaces",
		ID:         "ws-1",
		Attributes: testAttrs{Name: "ws"},
		Relationships: map[string]Relationship{
			"project":     ToOne("projects", "prj-1"),
			"current-run": ToOne("runs", ""),
			"tags":        ToMany(nil),
		},
	}, nil)

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != MediaType {
		t.Errorf("Content-Type = %q", ct)
	}
	want := `{"data":{"type":"workspaces","id":"ws-1","attributes":{"name":"ws","auto-apply":null,"description":""},` +
		`"relationships":{"current-run":{"data":null},"project":{"data":{"type":"projects","id":"prj-1"}},"tags":{"data":[]}}}}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body\n got %s\nwant %s", got, want)
	}
}

func TestWriteError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, ErrNotFound)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d", rec.Code)
	}
	want := `{"errors":[{"status":"404","title":"not found"}]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}

	// Errors that are not *Error must not leak their text.
	rec = httptest.NewRecorder()
	WriteError(rec, errors.New(`pq: relation "secret_table" does not exist`))
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "secret_table") {
		t.Errorf("internal error leaked: %d %s", rec.Code, rec.Body)
	}
}

func statusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func TestDecodeResourceList(t *testing.T) {
	body := `{"data":[{"type":"tag-bindings","attributes":{"key":"a"}},{"type":"tag-bindings","attributes":{"key":"b","value":"x"}}]}`
	got, err := DecodeResourceList(httptest.NewRecorder(), newRequest(body, MediaType), "tag-bindings", 1<<10)
	if err != nil || len(got) != 2 || string(got[1]) != `{"key":"b","value":"x"}` {
		t.Fatalf("got %q, %v", got, err)
	}
	if got, err := DecodeResourceList(httptest.NewRecorder(), newRequest(`{"data":[]}`, MediaType), "tag-bindings", 1<<10); err != nil || len(got) != 0 {
		t.Errorf("empty list: %q, %v", got, err)
	}
	for _, c := range []struct {
		name, body, contentType string
		want                    int
	}{
		{"plain JSON", body, "application/json", http.StatusUnsupportedMediaType},
		{"too large", `{"data":[` + strings.Repeat(`{"type":"tag-bindings"},`, 100) + `{}]}`, MediaType, http.StatusRequestEntityTooLarge},
		{"single resource", `{"data":{"type":"tag-bindings"}}`, MediaType, http.StatusBadRequest},
		{"no data", `{}`, MediaType, http.StatusBadRequest},
		{"trailing data", body + `x`, MediaType, http.StatusBadRequest},
		{"wrong type", `{"data":[{"type":"tag-bindings"},{"type":"workspaces"}]}`, MediaType, http.StatusConflict},
	} {
		if _, err := DecodeResourceList(httptest.NewRecorder(), newRequest(c.body, c.contentType), "tag-bindings", 1<<10); statusOf(err) != c.want {
			t.Errorf("%s: err = %v, want %d", c.name, err, c.want)
		}
	}
}
