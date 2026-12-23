package configfile

import (
	"context"
	"fmt"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/wsvars"
)

// VarChange is one change config-vars makes to a workspace's variables.
// It never holds a value in a form that is printed: Summary names the
// attributes that change.
type VarChange struct {
	WorkspaceID string
	// Workspace is project/workspace.
	Workspace string
	Category  string
	Key       string
	// Op is "+" (create), "~" (update), "-/+" (delete and create again)
	// or "-" (delete).
	Op string
	// Summary says what changes, without values.
	Summary string

	varID string
	attrs varAttrs
}

// VarPlan is what config-vars would change.
type VarPlan struct {
	Changes []VarChange
}

// Getenv is how config-vars reads value_env; os.LookupEnv in the command.
type Getenv func(name string) (string, bool)

// PlanVars compares the variables of the workspaces whose "variables" the
// file sets with the API's. With opts.Prune it also deletes, from those
// workspaces only, the variables the file leaves out. Every value it
// would send is read and checked first, so that a missing environment
// variable stops it before anything changes.
func PlanVars(ctx context.Context, c *Client, f *File, opts Options, getenv Getenv) (*VarPlan, error) {
	p := &VarPlan{}
	for _, prj := range sortedKeys(f.Projects) {
		for _, name := range sortedKeys(f.Projects[prj].Workspaces) {
			w := f.Projects[prj].Workspaces[name]
			if w.Variables == nil {
				continue
			}
			where := prj + "/" + name
			wsID, err := c.workspaceID(ctx, f.Organization, prj, name)
			if err != nil {
				return nil, fmt.Errorf("workspace %q: %w", where, err)
			}
			remote, err := c.variables(ctx, wsID)
			if err != nil {
				return nil, fmt.Errorf("workspace %q: %w", where, err)
			}
			changes, err := planWorkspace(w.Variables, remote, opts, getenv)
			if err != nil {
				return nil, fmt.Errorf("workspace %q: %w", where, err)
			}
			for _, ch := range changes {
				ch.WorkspaceID, ch.Workspace = wsID, where
				p.Changes = append(p.Changes, ch)
			}
		}
	}
	return p, nil
}

// same tells whether a remote variable is the file's key: environment
// variables' keys are compared without regard to case, as the database
// keeps them unique (index variables_env_key_ci).
func same(category, fileKey, remoteKey string) bool {
	if category == wsvars.Env {
		return strings.EqualFold(fileKey, remoteKey)
	}
	return fileKey == remoteKey
}

func planWorkspace(vars *Variables, remote []remoteVar, opts Options, getenv Getenv) ([]VarChange, error) {
	var out []VarChange
	matched := map[string]bool{}
	for _, c := range []struct {
		category string
		vars     map[string]*Variable
	}{{wsvars.Terraform, vars.Terraform}, {wsvars.Env, vars.Env}} {
		for _, key := range sortedKeys(c.vars) {
			v := c.vars[key]
			var have *remoteVar
			for i := range remote {
				if remote[i].Attributes.Category == c.category && same(c.category, key, remote[i].Attributes.Key) {
					have = &remote[i]
				}
			}
			ch, err := planVar(c.category, key, v, have, getenv)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", c.category, key, err)
			}
			if have != nil {
				matched[have.ID] = true
			}
			if ch != nil {
				out = append(out, *ch)
			}
		}
	}
	if !opts.Prune {
		return out, nil
	}
	// Deletions come first, so that a workspace at its limit of variables
	// (wsvars.MaxVars) has room for the variables the file adds.
	var deletes []VarChange
	for _, r := range remote {
		if !matched[r.ID] {
			deletes = append(deletes, VarChange{Category: r.Attributes.Category, Key: r.Attributes.Key, Op: "-", varID: r.ID})
		}
	}
	return append(deletes, out...), nil
}

// value reads the value the file gives v: its value, or its value_env's.
// ok is false when the file gives none.
func (v *Variable) value(getenv Getenv) (value string, ok bool, err error) {
	switch {
	case v.Value != nil:
		return *v.Value, true, nil
	case v.ValueEnv != nil:
		value, ok := getenv(*v.ValueEnv)
		if !ok {
			return "", false, fmt.Errorf("the environment variable %s of value_env is not set", *v.ValueEnv)
		}
		// CI gives a secret it does not have (a misspelled name, one left
		// out of an environment) as an empty string: an empty value is
		// refused, not written.
		if value == "" {
			return "", false, fmt.Errorf("the environment variable %s of value_env is empty; for an empty value, write \"value\": \"\"", *v.ValueEnv)
		}
		return value, true, nil
	}
	return "", false, nil
}

func planVar(category, key string, v *Variable, have *remoteVar, getenv Getenv) (*VarChange, error) {
	value, hasValue, err := v.value(getenv)
	if err != nil {
		return nil, err
	}
	if hasValue {
		// As the API will check it; the error never quotes the value.
		if err := wsvars.Check(wsvars.Var{Key: key, Category: category, Description: v.Description, HCL: v.HCL, Sensitive: v.Sensitive}, value); err != nil {
			return nil, err
		}
	}
	full := varAttrs{Key: &key, Category: &category, Description: &v.Description, HCL: &v.HCL, Sensitive: &v.Sensitive}
	if hasValue {
		full.Value = &value
		if v.Sensitive {
			full.ValueVersion = v.Version
		}
	}
	ch := &VarChange{Category: category, Key: key}
	if have == nil {
		if !hasValue {
			return nil, fmt.Errorf("creating the variable needs a value: give value or value_env")
		}
		ch.Op, ch.attrs = "+", full
		if v.Sensitive {
			ch.Summary = "sensitive"
		}
		return ch, nil
	}
	h := have.Attributes
	var differ []string
	if h.Key != key {
		differ = append(differ, "key")
	}
	if h.Description != v.Description {
		differ = append(differ, "description")
	}
	if h.HCL != v.HCL {
		differ = append(differ, "hcl")
	}
	if h.Sensitive != v.Sensitive {
		differ = append(differ, "sensitive")
	}
	// A sensitive variable takes no change but its value, and cannot be
	// made non-sensitive: it is deleted and created
	// again, with the file's value.
	if h.Sensitive && len(differ) > 0 {
		if !hasValue {
			return nil, fmt.Errorf("changing %s of a sensitive variable deletes and creates it again, which needs its value: give value_env", strings.Join(differ, ", "))
		}
		ch.Op, ch.varID, ch.attrs, ch.Summary = "-/+", have.ID, full, strings.Join(differ, ", ")
		return ch, nil
	}
	var a varAttrs
	if h.Key != key {
		a.Key = &key
	}
	if h.Description != v.Description {
		a.Description = &v.Description
	}
	if h.HCL != v.HCL {
		a.HCL = &v.HCL
	}
	if h.Sensitive != v.Sensitive {
		a.Sensitive = &v.Sensitive
	}
	if hasValue {
		write := false
		switch {
		case !v.Sensitive:
			// A value the API shows is compared.
			write = h.Value == nil || *h.Value != value
		case !h.Sensitive:
			// Made sensitive: the value is written, whatever version the
			// API holds.
			write = true
		case v.Version == nil:
			// Without a version, a sensitive value is written when the
			// variable is created, or made sensitive, only.
		case h.ValueVersion == nil || *h.ValueVersion != *v.Version:
			write = true
			ch.Summary = fmt.Sprintf("version %s -> %d", versionText(h.ValueVersion), *v.Version)
		}
		if write {
			differ = append(differ, "value")
			a.Value, a.ValueVersion = full.Value, full.ValueVersion
		}
	}
	if len(differ) == 0 {
		return nil, nil
	}
	summary := strings.Join(differ, ", ")
	if ch.Summary != "" {
		summary += " (" + ch.Summary + ")"
	}
	ch.Op, ch.varID, ch.attrs, ch.Summary = "~", have.ID, a, summary
	return ch, nil
}

func versionText(v *int) string {
	if v == nil {
		return "none"
	}
	return fmt.Sprint(*v)
}

// ApplyVars makes the changes of p, in order, and returns how many it
// made: the API has no transaction across requests, so a failure leaves
// the changes before it made.
func ApplyVars(ctx context.Context, c *Client, p *VarPlan) (int, error) {
	for i, ch := range p.Changes {
		var err error
		switch ch.Op {
		case "+":
			err = c.createVar(ctx, ch.WorkspaceID, ch.attrs)
		case "~":
			err = c.updateVar(ctx, ch.WorkspaceID, ch.varID, ch.attrs)
		case "-":
			err = c.deleteVar(ctx, ch.WorkspaceID, ch.varID)
		case "-/+":
			if err = c.deleteVar(ctx, ch.WorkspaceID, ch.varID); err == nil {
				if err = c.createVar(ctx, ch.WorkspaceID, ch.attrs); err != nil {
					err = fmt.Errorf("deleted, but not created again (run config-vars again to create it): %w", err)
				}
			}
		}
		if err != nil {
			return i, fmt.Errorf("workspace %q: %s %s: %w", ch.Workspace, ch.Category, ch.Key, err)
		}
	}
	return len(p.Changes), nil
}
