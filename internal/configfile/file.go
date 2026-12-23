// Package configfile reads the declarative configuration file of an
// organization's projects and workspaces
// and compares it with the database (config-plan).
//
// The file names teams, projects and workspaces; it changes only what it
// names, and only projects and workspaces that exist. Sensitive values are
// never in it: a sensitive variable names the environment variable that
// holds its value when the variables are applied.
package configfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/notify"
	"github.com/hirokimatsueda/statecairn/internal/teams"
	"github.com/hirokimatsueda/statecairn/internal/vcsrun"
	"github.com/hirokimatsueda/statecairn/internal/wsvars"
)

// MaxSize is the largest file read.
const MaxSize = 1 << 20

// File is the whole file: one organization.
type File struct {
	Comment      string              `json:"comment"`
	Organization string              `json:"organization"`
	Projects     map[string]*Project `json:"projects"`
}

// Project is what the file sets on a project and its workspaces.
type Project struct {
	Comment        string                `json:"comment"`
	Roles          map[string]string     `json:"roles"`
	ApprovalPolicy *ApprovalPolicy       `json:"approval_policy"`
	Notifications  map[string][]string   `json:"notifications"`
	Workspaces     map[string]*Workspace `json:"workspaces"`
}

// Workspace is what the file sets on a workspace. A setting the file
// leaves out is not changed.
type Workspace struct {
	Comment              string              `json:"comment"`
	ProviderLockRequired *bool               `json:"provider_lock_required"`
	RunnerScope          *string             `json:"runner_scope"`
	DriftCheckInterval   *string             `json:"drift_check_interval"`
	ApprovalPolicy       *ApprovalPolicy     `json:"approval_policy"`
	Notifications        map[string][]string `json:"notifications"`
	Roles                map[string]string   `json:"roles"`
	Variables            *Variables          `json:"variables"`
}

// ApprovalPolicy is a policy as set-approval-policy sets it.
type ApprovalPolicy struct {
	Comment           string `json:"comment"`
	ApproverTeam      string `json:"approver_team"`
	Required          *int   `json:"required"`
	AllowSelfApproval bool   `json:"allow_self_approval"`
	AllowAutoApply    bool   `json:"allow_auto_apply"`
}

// Variables are a workspace's variables by category: a Terraform and an
// environment variable may have the same key.
type Variables struct {
	Comment   string               `json:"comment"`
	Terraform map[string]*Variable `json:"terraform"`
	Env       map[string]*Variable `json:"env"`
}

// Variable is one variable. Its value is Value, or the environment
// variable ValueEnv when the variables are applied; with neither, the
// value is not changed. A sensitive variable takes only ValueEnv, and is
// written again when Version goes up.
type Variable struct {
	Comment     string  `json:"comment"`
	Value       *string `json:"value"`
	ValueEnv    *string `json:"value_env"`
	Sensitive   bool    `json:"sensitive"`
	HCL         bool    `json:"hcl"`
	Description string  `json:"description"`
	Version     *int    `json:"version"`
}

// Parse reads and checks a file. Beyond what encoding/json checks, it
// refuses keys it does not know, keys in another case, a key twice in one
// object, null, and anything after the file's object: each would let the
// file say something other than what a reviewer reads.
func Parse(r io.Reader) (*File, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxSize {
		return nil, fmt.Errorf("the file is larger than %d bytes", MaxSize)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := shape(dec, reflect.TypeFor[File](), ""); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("the file has more after its object")
	}
	var f File
	dec = json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, err
	}
	if err := f.check(); err != nil {
		return nil, err
	}
	return &f, nil
}

// shape reads one value of type t from dec, checking the keys of its
// objects (see Parse). path names the value in errors.
func shape(dec *json.Decoder, t reflect.Type, path string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%s: %w", where(path), err)
	}
	if tok == nil {
		return fmt.Errorf("%s: null is not allowed; leave the key out instead", where(path))
	}
	switch tok {
	case json.Delim('{'):
		if t.Kind() != reflect.Struct && t.Kind() != reflect.Map {
			return fmt.Errorf("%s: an object is not allowed here", where(path))
		}
		// encoding/json matches a struct's keys without regard to case;
		// here they must match exactly.
		fields := map[string]reflect.Type{}
		if t.Kind() == reflect.Struct {
			for i := range t.NumField() {
				f := t.Field(i)
				name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				fields[name] = f.Type
			}
		}
		seen := map[string]bool{}
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("%s: %w", where(path), err)
			}
			key := tok.(string)
			if seen[key] {
				return fmt.Errorf("%s: %q appears twice", where(path), key)
			}
			seen[key] = true
			var elem reflect.Type
			var sub string
			if t.Kind() == reflect.Struct {
				var ok bool
				if elem, ok = fields[key]; !ok {
					return fmt.Errorf("%s: unknown key %q", where(path), key)
				}
				sub = path + "." + key
				if path == "" {
					sub = key
				}
			} else {
				elem, sub = t.Elem(), fmt.Sprintf("%s[%q]", path, key)
			}
			if err := shape(dec, elem, sub); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	case json.Delim('['):
		if t.Kind() != reflect.Slice {
			return fmt.Errorf("%s: a list is not allowed here", where(path))
		}
		for i := 0; dec.More(); i++ {
			if err := shape(dec, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	}
	// Scalars: encoding/json checks their types.
	return nil
}

func where(path string) string {
	if path == "" {
		return "the file"
	}
	return path
}

// Names as the database's checks allow them (migrations 0001, 0002).
var (
	projectName   = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9 _-]{1,38}[A-Za-z0-9_-]$`)
	workspaceName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,90}$`)
	teamName      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
	// envName is the name of the environment variable that holds a value.
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// maxComment bounds a comment, which is only for the file's readers.
const maxComment = 1024

func checkComment(path, c string) error {
	if len(c) > maxComment {
		return fmt.Errorf("%s.comment: longer than %d bytes", path, maxComment)
	}
	return nil
}

func (f *File) check() error {
	if f.Organization == "" {
		return errors.New("organization: required")
	}
	if err := checkComment("the file", f.Comment); err != nil {
		return err
	}
	// Project names are unique without regard to case (index projects_name_ci).
	lower := map[string]string{}
	for _, name := range sortedKeys(f.Projects) {
		path := fmt.Sprintf("projects[%q]", name)
		if !projectName.MatchString(name) {
			return fmt.Errorf("%s: not a project name", path)
		}
		if other, ok := lower[strings.ToLower(name)]; ok {
			return fmt.Errorf("%s: the same project as %q", path, other)
		}
		lower[strings.ToLower(name)] = name
		if err := f.Projects[name].check(path); err != nil {
			return err
		}
	}
	return nil
}

func (p *Project) check(path string) error {
	if err := checkComment(path, p.Comment); err != nil {
		return err
	}
	if err := checkRoles(path+".roles", p.Roles, teams.ProjectRoles); err != nil {
		return err
	}
	if err := p.ApprovalPolicy.check(path + ".approval_policy"); err != nil {
		return err
	}
	if err := checkNotifications(path+".notifications", p.Notifications, false); err != nil {
		return err
	}
	for _, name := range sortedKeys(p.Workspaces) {
		wpath := fmt.Sprintf("%s.workspaces[%q]", path, name)
		if !workspaceName.MatchString(name) {
			return fmt.Errorf("%s: not a workspace name", wpath)
		}
		if err := p.Workspaces[name].check(wpath); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspace) check(path string) error {
	if err := checkComment(path, w.Comment); err != nil {
		return err
	}
	if w.RunnerScope != nil && *w.RunnerScope != "project" && *w.RunnerScope != "workspace" {
		return fmt.Errorf("%s.runner_scope: project or workspace", path)
	}
	if w.DriftCheckInterval != nil {
		if _, err := DriftInterval(*w.DriftCheckInterval); err != nil {
			return fmt.Errorf("%s.drift_check_interval: %w", path, err)
		}
	}
	if err := w.ApprovalPolicy.check(path + ".approval_policy"); err != nil {
		return err
	}
	if err := checkNotifications(path+".notifications", w.Notifications, true); err != nil {
		return err
	}
	if err := checkRoles(path+".roles", w.Roles, teams.WorkspaceRoles); err != nil {
		return err
	}
	return w.Variables.check(path + ".variables")
}

// DriftInterval reads a drift_check_interval: "off", or a duration in
// whole seconds within the limits of set-drift-check. It returns 0 for
// "off".
func DriftInterval(v string) (time.Duration, error) {
	if v == "off" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < vcsrun.MinDriftInterval || d > vcsrun.MaxDriftInterval || d%time.Second != 0 {
		return 0, fmt.Errorf(`"off", or whole seconds from %s to %s (for example "24h")`, vcsrun.MinDriftInterval, vcsrun.MaxDriftInterval)
	}
	return d, nil
}

func checkRoles(path string, roles map[string]string, allowed []string) error {
	for _, team := range sortedKeys(roles) {
		if !teamName.MatchString(team) {
			return fmt.Errorf("%s[%q]: not a team name", path, team)
		}
		if !slices.Contains(allowed, roles[team]) {
			return fmt.Errorf("%s[%q]: the role must be one of %s", path, team, strings.Join(allowed, ", "))
		}
	}
	return nil
}

func (a *ApprovalPolicy) check(path string) error {
	if a == nil {
		return nil
	}
	if err := checkComment(path, a.Comment); err != nil {
		return err
	}
	if !teamName.MatchString(a.ApproverTeam) {
		return fmt.Errorf("%s.approver_team: required, the name of a team", path)
	}
	if a.Required == nil {
		// As set-approval-policy without -required.
		a.Required = new(int)
		*a.Required = 1
	}
	if *a.Required < 1 || *a.Required > 5 {
		return fmt.Errorf("%s.required: from 1 to 5", path)
	}
	return nil
}

// checkNotifications checks the destinations and their events, and puts
// the events in the order of as
// set-notification stores them.
func checkNotifications(path string, subs map[string][]string, workspace bool) error {
	for _, dest := range sortedKeys(subs) {
		dpath := fmt.Sprintf("%s[%q]", path, dest)
		if !notify.ValidName(dest) {
			return fmt.Errorf("%s: not a destination name (lower case letters, digits and \"-\")", dpath)
		}
		events := subs[dest]
		if len(events) == 0 {
			return fmt.Errorf("%s: name the events, for example %q", dpath, notify.DefaultEvents)
		}
		for _, e := range events {
			if !notify.ValidEvent(e) {
				return fmt.Errorf("%s: %q is not one of %s", dpath, e, strings.Join(notify.Events, ", "))
			}
			if workspace && e == notify.WorkspaceDeleted {
				return fmt.Errorf("%s: workspace_deleted reaches only a project's subscriptions", dpath)
			}
		}
		slices.SortFunc(events, func(a, b string) int { return slices.Index(notify.Events, a) - slices.Index(notify.Events, b) })
		subs[dest] = slices.Compact(events)
	}
	return nil
}

func (v *Variables) check(path string) error {
	if v == nil {
		return nil
	}
	if err := checkComment(path, v.Comment); err != nil {
		return err
	}
	if n := len(v.Terraform) + len(v.Env); n > wsvars.MaxVars {
		return fmt.Errorf("%s: %d variables, more than %d", path, n, wsvars.MaxVars)
	}
	for _, c := range []struct {
		category string
		vars     map[string]*Variable
	}{{wsvars.Terraform, v.Terraform}, {wsvars.Env, v.Env}} {
		// Environment variables' keys are unique without regard to case
		// (index variables_env_key_ci).
		lower := map[string]string{}
		for _, key := range sortedKeys(c.vars) {
			vpath := fmt.Sprintf("%s.%s[%q]", path, c.category, key)
			if other, ok := lower[strings.ToLower(key)]; ok && c.category == wsvars.Env {
				return fmt.Errorf("%s: the same environment variable as %q", vpath, other)
			}
			lower[strings.ToLower(key)] = key
			if err := c.vars[key].check(vpath, c.category, key); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v *Variable) check(path, category, key string) error {
	if err := checkComment(path, v.Comment); err != nil {
		return err
	}
	if v.Value != nil && v.ValueEnv != nil {
		return fmt.Errorf("%s: value and value_env together", path)
	}
	if v.Sensitive && v.Value != nil {
		return fmt.Errorf("%s: a sensitive value is not written in the file; name its environment variable with value_env", path)
	}
	if v.ValueEnv != nil && !envName.MatchString(*v.ValueEnv) {
		return fmt.Errorf("%s.value_env: not an environment variable name", path)
	}
	if v.Version != nil {
		if !v.Sensitive {
			return fmt.Errorf("%s.version: only for a sensitive variable, whose value cannot be compared", path)
		}
		if *v.Version < 1 || *v.Version > wsvars.MaxValueVersion {
			return fmt.Errorf("%s.version: 1 to %d", path, wsvars.MaxValueVersion)
		}
		// The version says when to write the value again, which only
		// value_env gives.
		if v.ValueEnv == nil {
			return fmt.Errorf("%s.version: goes with value_env, which gives the value to write when the version goes up", path)
		}
	}
	value, hcl := "", v.HCL
	if v.Value != nil {
		value = *v.Value
	} else {
		// The value is checked when it is read, by config-vars.
		hcl = false
	}
	// wsvars' errors never quote the value.
	if err := wsvars.Check(wsvars.Var{Key: key, Category: category, Description: v.Description, HCL: hcl, Sensitive: v.Sensitive}, value); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
