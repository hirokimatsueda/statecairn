package runner

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The counts follow terraform's own "Plan:" line (Terraform v1.17.1,
// internal/command/views/operation.go): replace counts as one addition
// and one destruction, forget-then-create as one addition, an import is
// counted on its own, and data sources are not counted.
func TestSummarize(t *testing.T) {
	doc := `{"format_version":"1.2","resource_changes":[
{"address":"a.create","mode":"managed","change":{"actions":["create"],"after":{"password":"hunter2"}}},
{"address":"a.update","mode":"managed","change":{"actions":["update"]}},
{"address":"a.delete","mode":"managed","change":{"actions":["delete"]}},
{"address":"a.replace1","mode":"managed","change":{"actions":["delete","create"]}},
{"address":"a.replace2","mode":"managed","change":{"actions":["create","delete"]}},
{"address":"a.forget_create","mode":"managed","change":{"actions":["create","forget"]}},
{"address":"a.forget","mode":"managed","change":{"actions":["forget"]}},
{"address":"a.same","mode":"managed","change":{"actions":["no-op"]}},
{"address":"a.imported","mode":"managed","change":{"actions":["no-op"],"importing":{"id":"i-123"}}},
{"address":"a.imported_update","mode":"managed","change":{"actions":["update"],"importing":{"id":"i-456"}}},
{"address":"a.moved","previous_address":"a.old","mode":"managed","change":{"actions":["no-op"]}},
{"address":"data.x.read","mode":"data","change":{"actions":["read"]}},
{"address":"data.x.gone","mode":"data","change":{"actions":["delete"]}},
{"address":"a.future","mode":"managed","change":{"actions":["open"]}}
]}`
	s, err := summarize([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if s.Additions != 4 || s.Changes != 2 || s.Destructions != 3 || s.Imports != 2 || s.Omitted != 0 {
		t.Errorf("counts %+v", s)
	}
	var got []string
	for _, r := range s.Resources {
		got = append(got, r.Action+" "+r.Address)
	}
	want := []string{"create a.create", "update a.update", "delete a.delete", "replace a.replace1", "replace a.replace2",
		"replace a.forget_create", "forget a.forget", "import a.imported", "update a.imported_update", "move a.moved", "other a.future"}
	if !slices.Equal(got, want) {
		t.Errorf("resources\n got %q\nwant %q", got, want)
	}
	// No value leaves the runner.
	b, _ := json.Marshal(s)
	if strings.Contains(string(b), "hunter2") || strings.Contains(string(b), "i-123") {
		t.Errorf("summary carries a value: %s", b)
	}

	empty, err := summarize([]byte(`{"format_version":"1.2"}`))
	if err != nil || empty.Resources == nil || len(empty.Resources) != 0 {
		t.Errorf("empty plan: %+v %v", empty, err)
	}
	if _, err := summarize([]byte("not json")); err == nil {
		t.Error("not JSON: no error")
	}
}

func TestSummarizeBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"resource_changes":[`)
	for i := range MaxSummaryResources + 3 {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"address":"a.r[%d]","mode":"managed","change":{"actions":["create"]}}`, i)
	}
	b.WriteString("]}")
	s, err := summarize([]byte(b.String()))
	if err != nil || len(s.Resources) != MaxSummaryResources || s.Omitted != 3 || s.Additions != MaxSummaryResources+3 {
		t.Errorf("%d resources, %d omitted, %d additions, %v", len(s.Resources), s.Omitted, s.Additions, err)
	}
}
