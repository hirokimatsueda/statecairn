package runvars

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
)

func TestParse(t *testing.T) {
	got, err := Parse(json.RawMessage(`[{"key":"b","value":"\"x\""},{"key":"a","value":"{\n  k = 1\n}"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Key != "a" || got[1].Key != "b" || got[1].Value != `"x"` {
		t.Errorf("Parse = %+v", got)
	}
	for _, none := range []string{``, `null`, `[]`, ` [ ] `} {
		if got, err := Parse(json.RawMessage(none)); err != nil || got != nil {
			t.Errorf("Parse(%q) = %v, %v", none, got, err)
		}
	}
}

func TestParseRefuses(t *testing.T) {
	many := make([]string, MaxVars+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"key":"v%d","value":"1"}`, i)
	}
	cases := map[string]string{
		"not a list":     `{"key":"a","value":"1"}`,
		"no value":       `[{"key":"a"}]`,
		"no key":         `[{"value":"1"}]`,
		"bad key":        `[{"key":"1a","value":"1"}]`,
		"key with dot":   `[{"key":"a.b","value":"1"}]`,
		"long key":       `[{"key":"` + strings.Repeat("a", MaxKeyLen+1) + `","value":"1"}]`,
		"duplicate":      `[{"key":"a","value":"1"},{"key":"a","value":"2"}]`,
		"too many":       `[` + strings.Join(many, ",") + `]`,
		"large value":    `[{"key":"a","value":"\"` + strings.Repeat("x", MaxValueLen) + `\""}]`,
		"second line":    `[{"key":"a","value":"1\nb = 2"}]`,
		"injected after": `[{"key":"a","value":"{}\nb = 2"}]`,
	}
	for name, raw := range cases {
		if _, err := Parse(json.RawMessage(raw)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The message names the variable but not its value.
	_, err := Parse(json.RawMessage(`[{"key":"pw","value":"\"secret\nb = 1\""}]`))
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "pw") {
		t.Errorf("err = %v", err)
	}
}

func TestCheckExpression(t *testing.T) {
	ok := []string{
		`"x"`, `1`, `true`, `null`, `-1.5`,
		`"a\"b"`, `"a\\"`, `"line\nbreak"`, `"$${x} %%{y}"`, `"a # b // c /* d"`,
		`["a", "b"]`, "{\n  a = 1\n  b = \"}\"\n}", "{\n  \"k\" = [\n    1,\n  ]\n}", `tolist([])`,
	}
	for _, v := range ok {
		if err := checkExpression(v); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	bad := []string{
		``, "1\nb = 2", "1\rb = 2", `"x"` + "\n", `{`, `}`, `[}`, `"open`, "\"a\nb\"",
		`"${var.x}"`, `"%{if true}x%{endif}"`, `1 # c`, `1 // c`, `{ /* } */ }`, "<<EOT\nx\nEOT",
		"{\n}\nb = 2",
		// A backslash before a line break.
		"\"a\\\nb\"", "\"a\\\rb\"",
	}
	for _, v := range bad {
		if err := checkExpression(v); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
}

func TestTFVars(t *testing.T) {
	got := string(TFVars([]Var{{"a", `"x"`}, {"b", "{\n  k = 1\n}"}}))
	if got != "a = \"x\"\nb = {\n  k = 1\n}\n" {
		t.Errorf("TFVars = %q", got)
	}
}

func TestSealOpen(t *testing.T) {
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	vars := []Var{{"a", `"secret"`}}
	sealed, err := Seal(ctx, env, "org-a", "ws-b", "run-c", vars)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sealed), "secret") {
		t.Error("sealed holds the value")
	}
	got, err := Open(ctx, env, "org-a", "ws-b", "run-c", sealed)
	if err != nil || len(got) != 1 || got[0] != vars[0] {
		t.Errorf("Open = %+v, %v", got, err)
	}
	// Bound to the run.
	if _, err := Open(ctx, env, "org-a", "ws-b", "run-d", sealed); err == nil {
		t.Error("opened as another run's")
	}
}
