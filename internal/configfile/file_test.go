package configfile

import (
	"slices"
	"strings"
	"testing"
)

const example = `{
  "comment": "settings of example-org",
  "organization": "example-org",
  "projects": {
    "team-a": {
      "comment": "team-a's services; platform approves",
      "roles": { "team-a-dev": "write", "platform": "admin" },
      "approval_policy": { "approver_team": "platform" },
      "notifications": { "team-a-alerts": ["drifted", "needs_attention", "errored", "drifted"] },
      "workspaces": {
        "network": {
          "provider_lock_required": true,
          "runner_scope": "workspace",
          "drift_check_interval": "24h",
          "roles": { "contractors": "none" },
          "variables": {
            "terraform": { "region": { "value": "ap-northeast-1" }, "tags": { "value": "{ team = \"a\" }", "hcl": true } },
            "env": { "DB_PASSWORD": { "sensitive": true, "value_env": "TEAM_A_DB_PASSWORD", "version": 2 } }
          }
        }
      }
    }
  }
}`

func TestParse(t *testing.T) {
	f, err := Parse(strings.NewReader(example))
	if err != nil {
		t.Fatal(err)
	}
	p := f.Projects["team-a"]
	if f.Organization != "example-org" || p.Roles["platform"] != "admin" {
		t.Errorf("read %+v", f)
	}
	if *p.ApprovalPolicy.Required != 1 {
		t.Errorf("required %d, want the default 1", *p.ApprovalPolicy.Required)
	}
	// Events in the order of once each.
	if got := p.Notifications["team-a-alerts"]; !slices.Equal(got, []string{"needs_attention", "errored", "drifted"}) {
		t.Errorf("events %q", got)
	}
	w := p.Workspaces["network"]
	if !*w.ProviderLockRequired || *w.RunnerScope != "workspace" || *w.DriftCheckInterval != "24h" {
		t.Errorf("workspace %+v", w)
	}
	if v := w.Variables.Env["DB_PASSWORD"]; !v.Sensitive || *v.ValueEnv != "TEAM_A_DB_PASSWORD" || *v.Version != 2 || v.Value != nil {
		t.Errorf("variable %+v", v)
	}
}

func TestParseRefuses(t *testing.T) {
	ws := func(body string) string {
		return `{"organization": "o", "projects": {"prj": {"workspaces": {"w": ` + body + `}}}}`
	}
	for _, c := range []struct{ name, file, want string }{
		{"empty", ``, "EOF"},
		{"no organization", `{"projects": {}}`, "organization: required"},
		{"unknown key", `{"organization": "o", "project": {}}`, `unknown key "project"`},
		{"key in another case", `{"Organization": "o"}`, `unknown key "Organization"`},
		{"key twice", `{"organization": "o", "organization": "p"}`, `"organization" appears twice`},
		{"map key twice", `{"organization": "o", "projects": {"prj": {"roles": {"t": "read", "t": "admin"}}}}`, `"t" appears twice`},
		{"null", `{"organization": "o", "projects": {"prj": null}}`, "null is not allowed"},
		{"more after", `{"organization": "o"} {}`, "more after"},
		{"wrong type", `{"organization": 1}`, "cannot unmarshal"},
		{"list for object", `{"organization": "o", "projects": []}`, "a list is not allowed"},
		{"project name", `{"organization": "o", "projects": {"a/b": {}}}`, "not a project name"},
		{"project twice by case", `{"organization": "o", "projects": {"abc": {}, "ABC": {}}}`, "the same project"},
		{"project role", `{"organization": "o", "projects": {"prj": {"roles": {"t": "none"}}}}`, "the role must be one of read"},
		{"team name", `{"organization": "o", "projects": {"prj": {"roles": {"a b": "read"}}}}`, "not a team name"},
		{"policy team", `{"organization": "o", "projects": {"prj": {"approval_policy": {"required": 2}}}}`, "approver_team: required"},
		{"policy required", `{"organization": "o", "projects": {"prj": {"approval_policy": {"approver_team": "t", "required": 0}}}}`, "required: from 1 to 5"},
		{"no events", `{"organization": "o", "projects": {"prj": {"notifications": {"d": []}}}}`, "name the events"},
		{"event", `{"organization": "o", "projects": {"prj": {"notifications": {"d": ["sent"]}}}}`, `"sent" is not one of`},
		{"destination", `{"organization": "o", "projects": {"prj": {"notifications": {"D": ["errored"]}}}}`, "not a destination name"},
		{"workspace name", `{"organization": "o", "projects": {"prj": {"workspaces": {"a.b": {}}}}}`, "not a workspace name"},
		{"workspace role", ws(`{"roles": {"t": "owner"}}`), "the role must be one of none"},
		{"workspace_deleted on a workspace", ws(`{"notifications": {"d": ["workspace_deleted"]}}`), "only a project's"},
		{"runner scope", ws(`{"runner_scope": ""}`), "project or workspace"},
		{"drift", ws(`{"drift_check_interval": "30m"}`), "drift_check_interval"},
		{"drift seconds", ws(`{"drift_check_interval": "1h0m0.5s"}`), "drift_check_interval"},
		{"sensitive value", ws(`{"variables": {"env": {"K": {"sensitive": true, "value": "secret-value"}}}}`), "not written in the file"},
		{"value twice", ws(`{"variables": {"env": {"K": {"value": "v", "value_env": "V"}}}}`), "value and value_env"},
		{"value_env", ws(`{"variables": {"env": {"K": {"value_env": "1V"}}}}`), "value_env"},
		{"version", ws(`{"variables": {"env": {"K": {"value": "v", "version": 1}}}}`), "only for a sensitive"},
		{"version 0", ws(`{"variables": {"env": {"K": {"sensitive": true, "value_env": "V", "version": 0}}}}`), "1 to 2147483647"},
		{"version too large", ws(`{"variables": {"env": {"K": {"sensitive": true, "value_env": "V", "version": 2147483648}}}}`), "1 to 2147483647"},
		{"version without value_env", ws(`{"variables": {"env": {"K": {"sensitive": true, "version": 2}}}}`), "goes with value_env"},
		{"env key by case", ws(`{"variables": {"env": {"K": {}, "k": {}}}}`), "the same environment variable"},
		{"forbidden env", ws(`{"variables": {"env": {"AWS_SECRET_ACCESS_KEY": {"value_env": "X"}}}}`), "set by the runner"},
		{"terraform key", ws(`{"variables": {"terraform": {"1x": {"value": "v"}}}}`), "Terraform identifier"},
		{"hcl", ws(`{"variables": {"terraform": {"x": {"value": "{", "hcl": true}}}}`), "not one HCL expression"},
		{"variable key", ws(`{"variables": {"terraform": {"x": {"valu": "v"}}}}`), `unknown key "valu"`},
		{"comment", `{"organization": "o", "comment": "` + strings.Repeat("c", 1025) + `"}`, "comment: longer"},
		{"too large", `{"organization": "o", "comment": "` + strings.Repeat(" ", MaxSize) + `"}`, "larger than"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(c.file))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want %q", err, c.want)
			}
		})
	}
}

// A refused value never appears in the error.
func TestParseKeepsValuesOutOfErrors(t *testing.T) {
	_, err := Parse(strings.NewReader(`{"organization": "o", "projects": {"prj": {"workspaces": {"w": {"variables": {"env": {"K": {"sensitive": true, "value": "secret-value"}}}}}}}}`))
	if err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Errorf("error %v", err)
	}
	_, err = Parse(strings.NewReader(`{"organization": "o", "projects": {"prj": {"workspaces": {"w": {"variables": {"env": {"K": {"value": "secret-value\u0000"}}}}}}}}`))
	if err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Errorf("error %v", err)
	}
}
