// Package runvars handles run variables, the -var values the CLI sends
// with a run: it checks them, seals them
// under the secrets key, and writes them as a tfvars file for terraform.
//
// The CLI sends each value as an HCL expression, made by hclwrite's
// TokensForValue from the parsed value (tf:internal/cloud/cloud_variables.go
// ParseCloudRunVariables). A string comes quoted ("\"x\""); an object or
// map spans lines.
package runvars

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
)

// Limits.
const (
	MaxVars     = 100
	MaxKeyLen   = 128
	MaxValueLen = 64 << 10
)

// Kind is the encryption context's sc-kind of a run's variables.
const Kind = "run-variables"

// keyPattern is a Terraform identifier.
var keyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// ErrInvalid is returned for variables that are refused; its message says
// why without quoting any value.
var ErrInvalid = errors.New("invalid run variables")

// Var is one run variable: a name and an HCL expression.
type Var struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Parse reads R-4's variables attribute: a list of key/value pairs. It
// returns them sorted by key, or nil for none (absent, null or empty).
func Parse(raw json.RawMessage) ([]Var, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var in []struct {
		Key   *string `json:"key"`
		Value *string `json:"value"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("%w: not a list of key and value pairs", ErrInvalid)
	}
	if len(in) > MaxVars {
		return nil, fmt.Errorf("%w: more than %d variables", ErrInvalid, MaxVars)
	}
	out := make([]Var, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, v := range in {
		switch {
		case v.Key == nil || v.Value == nil:
			return nil, fmt.Errorf("%w: a variable needs a key and a value", ErrInvalid)
		case len(*v.Key) > MaxKeyLen || !keyPattern.MatchString(*v.Key):
			return nil, fmt.Errorf("%w: a key is not a Terraform identifier of at most %d characters", ErrInvalid, MaxKeyLen)
		case seen[*v.Key]:
			return nil, fmt.Errorf("%w: variable %s is given twice", ErrInvalid, *v.Key)
		case len(*v.Value) > MaxValueLen:
			return nil, fmt.Errorf("%w: the value of %s is larger than %d bytes", ErrInvalid, *v.Key, MaxValueLen)
		}
		if err := checkExpression(*v.Value); err != nil {
			return nil, fmt.Errorf("%w: the value of %s: %v", ErrInvalid, *v.Key, err)
		}
		seen[*v.Key] = true
		out = append(out, Var{Key: *v.Key, Value: *v.Value})
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// checkExpression makes sure a value stays one expression in the tfvars
// file, so that it cannot add an assignment of its own. It does not
// parse HCL; terraform does that and rejects what is not a literal value.
// It scans quoted strings and brackets, and refuses:
//   - a line break outside brackets, or inside a quoted string;
//   - brackets that do not match, or are left open;
//   - comments, heredocs and template sequences (${, %{), which would
//     make the scan unreliable. TokensForValue escapes the template
//     sequences of a string as $${ and %%{.
func checkExpression(v string) error {
	if v == "" {
		return errors.New("empty")
	}
	var stack []byte
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch c {
		case '"':
			end, err := skipString(v, i+1)
			if err != nil {
				return err
			}
			i = end
		case '{', '[', '(':
			stack = append(stack, c)
		case '}', ']', ')':
			open := map[byte]byte{'}': '{', ']': '[', ')': '('}[c]
			if len(stack) == 0 || stack[len(stack)-1] != open {
				return errors.New("unbalanced brackets")
			}
			stack = stack[:len(stack)-1]
		case '\n', '\r':
			if len(stack) == 0 {
				return errors.New("a line break outside brackets")
			}
		case '#':
			return errors.New("a comment")
		case '/':
			if i+1 < len(v) && (v[i+1] == '/' || v[i+1] == '*') {
				return errors.New("a comment")
			}
		case '<':
			if i+1 < len(v) && v[i+1] == '<' {
				return errors.New("a heredoc")
			}
		}
	}
	if len(stack) != 0 {
		return errors.New("unbalanced brackets")
	}
	return nil
}

// skipString scans a quoted string from just after its opening quote and
// returns the index of its closing quote.
func skipString(v string, i int) (int, error) {
	for ; i < len(v); i++ {
		switch c := v[i]; c {
		case '"':
			return i, nil
		case '\\':
			// The escaped character; a line break is refused here too, not
			// left to terraform.
			if i+1 < len(v) && (v[i+1] == '\n' || v[i+1] == '\r') {
				return 0, errors.New("a line break in a string")
			}
			i++
		case '\n', '\r':
			return 0, errors.New("a line break in a string")
		case '$', '%':
			if i+1 < len(v) && v[i+1] == '{' {
				return 0, errors.New("a template sequence")
			}
			if i+2 < len(v) && v[i+1] == c && v[i+2] == '{' {
				i += 2 // $${ or %%{: a literal ${ or %{
			}
		}
	}
	return 0, errors.New("an unterminated string")
}

// TFVars is the tfvars file of vars: one assignment per variable.
func TFVars(vars []Var) []byte {
	var b bytes.Buffer
	for _, v := range vars {
		fmt.Fprintf(&b, "%s = %s\n", v.Key, v.Value)
	}
	return b.Bytes()
}

// Seal seals vars as one envelope bound to the run.
func Seal(ctx context.Context, env *envelope.Envelope, org, workspace, runID string, vars []Var) ([]byte, error) {
	plain, err := json.Marshal(vars)
	if err != nil {
		return nil, err
	}
	return env.Seal(ctx, envelope.Context{Org: org, Workspace: workspace, Object: runID, Kind: Kind}, plain)
}

// Open opens what Seal sealed for the same run.
func Open(ctx context.Context, env *envelope.Envelope, org, workspace, runID string, sealed []byte) ([]Var, error) {
	plain, err := env.Open(ctx, envelope.Context{Org: org, Workspace: workspace, Object: runID, Kind: Kind}, sealed)
	if err != nil {
		return nil, err
	}
	var vars []Var
	if err := json.Unmarshal(plain, &vars); err != nil {
		return nil, err
	}
	return vars, nil
}

// EnvKind is the sc-kind of the environment variables a run planned with,
// kept for its apply. It differs from Kind, so that
// one cannot be passed off as the other.
const EnvKind = "run-env"

// SealEnv seals the environment variables a run planned with.
func SealEnv(ctx context.Context, env *envelope.Envelope, org, workspace, runID string, vars []Var) ([]byte, error) {
	plain, err := json.Marshal(vars)
	if err != nil {
		return nil, err
	}
	return env.Seal(ctx, envelope.Context{Org: org, Workspace: workspace, Object: runID, Kind: EnvKind}, plain)
}

// OpenEnv opens what SealEnv sealed for the same run.
func OpenEnv(ctx context.Context, env *envelope.Envelope, org, workspace, runID string, sealed []byte) ([]Var, error) {
	plain, err := env.Open(ctx, envelope.Context{Org: org, Workspace: workspace, Object: runID, Kind: EnvKind}, sealed)
	if err != nil {
		return nil, err
	}
	var vars []Var
	if err := json.Unmarshal(plain, &vars); err != nil {
		return nil, err
	}
	return vars, nil
}

// CheckExpression reports whether v stays one expression in a tfvars file.
// Workspace variables with hcl set are checked with it too.
func CheckExpression(v string) error { return checkExpression(v) }
