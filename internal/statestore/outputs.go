package statestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
)

// MaxOutputs bounds the outputs of one state version.
const MaxOutputs = 1000

// outputNamePattern is Terraform's rule for names, as in the table
// state_version_outputs.
var outputNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,255}$`)

// ErrBadOutputs is returned for outputs that cannot be stored.
var ErrBadOutputs = errors.New("statestore: outputs are not valid")

// Output is what is kept in the clear about one output: its name, whether
// it is sensitive, and its type (a cty type in JSON).
type Output struct {
	Name      string
	Sensitive bool
	Type      json.RawMessage
}

// ParseOutputs reads a JSON object that maps each output name to its
// sensitive flag, type and value (Terraform "JSON Output Format", values
// representation): the CLI's json-state-outputs, and values.outputs of a
// JSON State. It returns the outputs in name order and the values as one
// JSON object, to be sealed together.
func ParseOutputs(raw []byte) ([]Output, []byte, error) {
	var in map[string]struct {
		Sensitive *bool           `json:"sensitive"`
		Type      json.RawMessage `json:"type"`
		Value     json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(raw, &in); err != nil || len(in) > MaxOutputs {
		return nil, nil, ErrBadOutputs
	}
	values := make(map[string]json.RawMessage, len(in))
	out := make([]Output, 0, len(in))
	for name, o := range in {
		t := bytes.TrimSpace(o.Type)
		if !outputNamePattern.MatchString(name) || o.Sensitive == nil || len(t) == 0 || (t[0] != '"' && t[0] != '[') {
			return nil, nil, ErrBadOutputs
		}
		value := o.Value
		if len(value) == 0 {
			value = json.RawMessage("null")
		}
		values[name] = value
		out = append(out, Output{Name: name, Sensitive: *o.Sensitive, Type: t})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	sealed, err := json.Marshal(values)
	if err != nil {
		return nil, nil, err
	}
	return out, sealed, nil
}

// JSONStateOutputs returns values.outputs of a JSON State, or an empty
// object when it has none (a State without values).
func JSONStateOutputs(doc []byte) ([]byte, error) {
	var st struct {
		Values *struct {
			Outputs json.RawMessage `json:"outputs"`
		} `json:"values"`
	}
	if err := json.Unmarshal(doc, &st); err != nil {
		return nil, ErrBadOutputs
	}
	if st.Values == nil || len(st.Values.Outputs) == 0 || string(st.Values.Outputs) == "null" {
		return []byte("{}"), nil
	}
	return st.Values.Outputs, nil
}
