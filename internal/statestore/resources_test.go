package statestore

import (
	"strings"
	"testing"
)

func TestCountManagedResources(t *testing.T) {
	nested := func(depth int) string {
		s := `{"resources":[{"mode":"managed"}]}`
		for i := 1; i < depth; i++ {
			s = `{"child_modules":[` + s + `]}`
		}
		return `{"format_version":"1.0","values":{"root_module":` + s + `}}`
	}
	cases := []struct {
		name string
		doc  string
		n    int
		ok   bool
	}{
		{"no values", `{"format_version":"1.0","terraform_version":"1.17.1"}`, 0, true},
		{"empty root", `{"format_version":"1.0","values":{"root_module":{}}}`, 0, true},
		{"managed and data", `{"format_version":"1.0","values":{"root_module":{"resources":[{"mode":"managed"},{"mode":"data"},{"mode":"managed"}]}}}`, 2, true},
		{"child modules", `{"format_version":"1.1","values":{"root_module":{"resources":[{"mode":"data"}],"child_modules":[
			{"address":"module.a","resources":[{"mode":"managed"}],"child_modules":[{"address":"module.a.module.b","resources":[{"mode":"managed"}]}]},
			{"address":"module.c","resources":[{"mode":"data"}]}]}}}`, 2, true},
		{"deep but allowed", nested(maxModuleDepth), 1, true},
		{"too deep", nested(maxModuleDepth + 1), 0, false},
		{"major version 2", `{"format_version":"2.0","values":{"root_module":{}}}`, 0, false},
		{"no format_version", `{"values":{"root_module":{}}}`, 0, false},
		{"resource without mode", `{"format_version":"1.0","values":{"root_module":{"resources":[{"type":"x"}]}}}`, 0, false},
		{"not JSON", `not json`, 0, false},
		{"two documents", `{"format_version":"1.0"} {}`, 0, false},
		{"wrong shape", `{"format_version":"1.0","values":{"root_module":{"resources":{}}}}`, 0, false},
	}
	for _, c := range cases {
		n, ok := CountManagedResources([]byte(strings.TrimSpace(c.doc)))
		if n != c.n || ok != c.ok {
			t.Errorf("%s: (%d, %v), want (%d, %v)", c.name, n, ok, c.n, c.ok)
		}
	}
}
