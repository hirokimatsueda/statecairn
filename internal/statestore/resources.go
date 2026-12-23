package statestore

import (
	"bytes"
	"encoding/json"
	"strings"
)

// maxModuleDepth bounds how deep CountManagedResources follows nested
// modules.
const maxModuleDepth = 64

// jsonModule is the part of a module in Terraform's JSON State that is
// read: its resources' modes and its child modules (Terraform "JSON Output
// Format", values representation).
type jsonModule struct {
	Resources []struct {
		Mode *string `json:"mode"`
	} `json:"resources"`
	ChildModules []jsonModule `json:"child_modules"`
}

// CountManagedResources counts the resources with mode "managed" in a JSON
// State, through every nested module. ok
// is false when the document cannot be counted: not JSON, a format_version
// whose major version is not 1 (the format says to reject unsupported
// major versions), a resource without a mode, or modules nested deeper
// than maxModuleDepth. A State without values manages nothing.
func CountManagedResources(doc []byte) (count int, ok bool) {
	var st struct {
		FormatVersion *string `json:"format_version"`
		Values        *struct {
			RootModule *jsonModule `json:"root_module"`
		} `json:"values"`
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	if err := dec.Decode(&st); err != nil || dec.More() {
		return 0, false
	}
	if st.FormatVersion == nil {
		return 0, false
	}
	if major, _, _ := strings.Cut(*st.FormatVersion, "."); major != "1" {
		return 0, false
	}
	if st.Values == nil || st.Values.RootModule == nil {
		return 0, true
	}
	return countModule(st.Values.RootModule, 1)
}

func countModule(m *jsonModule, depth int) (int, bool) {
	if depth > maxModuleDepth {
		return 0, false
	}
	n := 0
	for _, r := range m.Resources {
		if r.Mode == nil {
			return 0, false
		}
		if *r.Mode == "managed" {
			n++
		}
	}
	for i := range m.ChildModules {
		c, ok := countModule(&m.ChildModules[i], depth+1)
		if !ok {
			return 0, false
		}
		n += c
	}
	return n, true
}
