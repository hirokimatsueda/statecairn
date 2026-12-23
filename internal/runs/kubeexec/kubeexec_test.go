package kubeexec

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/kube"
	"github.com/hirokimatsueda/statecairn/internal/runs"
)

var cfg = Config{
	Namespace:   "statecairn-runners",
	Image:       "registry.example.com/statecairn-runner@sha256:" + strings.Repeat("ab", 32),
	APIURL:      "https://statecairn-runner-api.statecairn.svc:8443",
	CAConfigMap: "statecairn-runner-ca",
}

func TestConfigCheck(t *testing.T) {
	if err := cfg.Check(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"tag":               func(c *Config) { c.Image = "registry.example.com/statecairn-runner:latest" },
		"short digest":      func(c *Config) { c.Image = "registry.example.com/r@sha256:abc" },
		"http":              func(c *Config) { c.APIURL = "http://statecairn-runner-api:8443" },
		"namespace":         func(c *Config) { c.Namespace = "Runners" },
		"configmap":         func(c *Config) { c.CAConfigMap = "" },
		"role prefix, user": func(c *Config) { c.RoleARNPrefix = "arn:aws:iam::111122223333:user/sc-" },
		"role prefix, account": func(c *Config) {
			c.RoleARNPrefix = "arn:aws:iam::1111:role/sc-"
		},
		// 22 characters of name prefix + 43 of the longest ServiceAccount
		// name would pass IAM's 64.
		"role prefix, too long": func(c *Config) { c.RoleARNPrefix = "arn:aws:iam::111122223333:role/" + strings.Repeat("a", 22) },
	} {
		c := cfg
		change(&c)
		if err := c.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestConfigCheckRolePrefix(t *testing.T) {
	for _, p := range []string{
		"arn:aws:iam::111122223333:role/sc-runner-",
		"arn:aws:iam::111122223333:role/statecairn/runners/",
		"arn:aws:iam::111122223333:role/" + strings.Repeat("a", 21),
	} {
		c := cfg
		c.RoleARNPrefix = p
		if err := c.Check(); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	// The longest name fits IAM's limit of 64 characters for a role name.
	if n := len(ServiceAccount("workspace", "", "ws-"+strings.Repeat("Z", 16), runs.ApplyPhase)); n != maxServiceAccountLen {
		t.Errorf("longest ServiceAccount name has %d characters, want %d", n, maxServiceAccountLen)
	}
}

// On k3s, a Job gets the variables for web
// identity and a second projected token, for STS; on one node it has no
// node pool.
func TestSpecWebIdentitySingleNode(t *testing.T) {
	c := cfg
	c.RoleARNPrefix = "arn:aws:iam::111122223333:role/sc-runner-"
	c.SingleNode = true
	d := decodeSpec(t, c.Spec(runs.Job{Name: "sc-abc-plan", RunID: "run-1", Phase: runs.PlanPhase}, "sc-p-x-plan"))
	p := d.Spec.Template.Spec
	env := map[string]string{}
	for _, e := range p.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["AWS_ROLE_ARN"] != "arn:aws:iam::111122223333:role/sc-runner-sc-p-x-plan" ||
		env["AWS_WEB_IDENTITY_TOKEN_FILE"] != awsTokenDir+"/token" || env["AWS_ROLE_SESSION_NAME"] != "run-1-plan" {
		t.Errorf("env %v", env)
	}
	b, _ := json.Marshal(p.Volumes)
	if !strings.Contains(string(b), `"audience":"sts.amazonaws.com"`) || !strings.Contains(string(b), `"audience":"statecairn-runner"`) {
		t.Errorf("volumes %s", b)
	}
	if p.AutomountServiceAccountToken == nil || *p.AutomountServiceAccountToken {
		t.Error("the Kubernetes API token is mounted")
	}
	if len(p.NodeSelector) != 0 {
		t.Errorf("node selector on one node: %v", p.NodeSelector)
	}
	if raw, _ := json.Marshal(c.Spec(runs.Job{Name: "j", RunID: "run-1", Phase: runs.PlanPhase}, "sc-p-x-plan")); strings.Contains(string(raw), "tolerations") {
		t.Error("tolerations on one node")
	}

	// Without the prefix (EKS), none of it.
	d = decodeSpec(t, cfg.Spec(runs.Job{Name: "sc-abc-plan", RunID: "run-1", Phase: runs.PlanPhase}, "sc-p-x-plan"))
	for _, e := range d.Spec.Template.Spec.Containers[0].Env {
		if strings.HasPrefix(e.Name, "AWS_") {
			t.Errorf("EKS Job has %s", e.Name)
		}
	}
	if b, _ := json.Marshal(d.Spec.Template.Spec.Volumes); strings.Contains(string(b), "sts.amazonaws.com") {
		t.Error("EKS Job has the STS token")
	}
}

func TestServiceAccount(t *testing.T) {
	got := ServiceAccount("project", "prj-AbCdEfGhIjKlMnOp", "ws-0000000000000000", runs.PlanPhase)
	if got != "sc-p-"+"4162436445664768496a4b6c4d6e4f70"+"-plan" {
		t.Errorf("project: %s", got)
	}
	ws := ServiceAccount("workspace", "prj-x", "ws-AbCdEfGhIjKlMnOp", runs.ApplyPhase)
	if ws != "sc-w-4162436445664768496a4b6c4d6e4f70-apply" || len(ws) > 63 || strings.ToLower(ws) != ws {
		t.Errorf("workspace: %s", ws)
	}
	// IDs that differ only in case get different names.
	if ServiceAccount("workspace", "", "ws-aaaaaaaaaaaaaaaa", runs.PlanPhase) == ServiceAccount("workspace", "", "ws-AAAAAAAAAAAAAAAA", runs.PlanPhase) {
		t.Error("names collide")
	}
}

// pod is the Job spec's Pod template spec, decoded.
type podSpec struct {
	ServiceAccountName            string            `json:"serviceAccountName"`
	AutomountServiceAccountToken  *bool             `json:"automountServiceAccountToken"`
	EnableServiceLinks            *bool             `json:"enableServiceLinks"`
	TerminationGracePeriodSeconds int64             `json:"terminationGracePeriodSeconds"`
	RestartPolicy                 string            `json:"restartPolicy"`
	NodeSelector                  map[string]string `json:"nodeSelector"`
	SecurityContext               struct {
		RunAsNonRoot   bool  `json:"runAsNonRoot"`
		RunAsUser      int64 `json:"runAsUser"`
		SeccompProfile struct {
			Type string `json:"type"`
		} `json:"seccompProfile"`
	} `json:"securityContext"`
	Containers []struct {
		Image           string `json:"image"`
		SecurityContext struct {
			AllowPrivilegeEscalation *bool `json:"allowPrivilegeEscalation"`
			ReadOnlyRootFilesystem   bool  `json:"readOnlyRootFilesystem"`
			Capabilities             struct {
				Drop []string `json:"drop"`
			} `json:"capabilities"`
		} `json:"securityContext"`
		Env []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"env"`
	} `json:"containers"`
	Volumes []map[string]any `json:"volumes"`
}

type jobDoc struct {
	Metadata struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		BackoffLimit          *int  `json:"backoffLimit"`
		ActiveDeadlineSeconds int64 `json:"activeDeadlineSeconds"`
		Template              struct {
			Metadata struct {
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec podSpec `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

func decodeSpec(t *testing.T, spec map[string]any) jobDoc {
	t.Helper()
	b, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var d jobDoc
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestSpec(t *testing.T) {
	for _, phase := range []runs.Phase{runs.PlanPhase, runs.ApplyPhase} {
		d := decodeSpec(t, cfg.Spec(runs.Job{Name: "sc-abc-" + string(phase), RunID: "run-1", Phase: phase}, "sc-p-x-"+string(phase)))
		p := d.Spec.Template.Spec
		c := p.Containers[0]
		if d.Metadata.Name != "sc-abc-"+string(phase) || d.Metadata.Namespace != cfg.Namespace ||
			d.Metadata.Labels[LabelRun] != "run-1" || d.Spec.Template.Metadata.Labels[LabelPhase] != string(phase) || d.Spec.Template.Metadata.Labels[LabelManaged] != "true" {
			t.Errorf("%s: metadata %+v", phase, d.Metadata)
		}
		wantDeadline, wantGrace := int64(3600), int64(60)
		if phase == runs.ApplyPhase {
			wantDeadline, wantGrace = 7200, 600
		}
		if d.Spec.BackoffLimit == nil || *d.Spec.BackoffLimit != 0 || d.Spec.ActiveDeadlineSeconds != wantDeadline || p.TerminationGracePeriodSeconds != wantGrace {
			t.Errorf("%s: limits %+v", phase, d.Spec)
		}
		if p.ServiceAccountName != "sc-p-x-"+string(phase) || p.AutomountServiceAccountToken == nil || *p.AutomountServiceAccountToken ||
			p.EnableServiceLinks == nil || *p.EnableServiceLinks || p.RestartPolicy != "Never" ||
			p.NodeSelector[LabelNodePool] != "runner-"+string(phase) {
			t.Errorf("%s: pod %+v", phase, p)
		}
		if !p.SecurityContext.RunAsNonRoot || p.SecurityContext.RunAsUser == 0 || p.SecurityContext.SeccompProfile.Type != "RuntimeDefault" ||
			c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation || !c.SecurityContext.ReadOnlyRootFilesystem ||
			len(c.SecurityContext.Capabilities.Drop) != 1 || c.SecurityContext.Capabilities.Drop[0] != "ALL" || c.Image != cfg.Image {
			t.Errorf("%s: security %+v %+v", phase, p.SecurityContext, c.SecurityContext)
		}
		env := map[string]string{}
		for _, e := range c.Env {
			env[e.Name] = e.Value
		}
		if env["STATECAIRN_RUNNER_API"] != cfg.APIURL || env["STATECAIRN_RUNNER_CA_FILE"] == "" || env["HOME"] == "" {
			t.Errorf("%s: env %v", phase, env)
		}
		// Only emptyDir, projected and configMap volumes (PSA restricted).
		for _, v := range p.Volumes {
			_, e := v["emptyDir"]
			_, pr := v["projected"]
			_, cm := v["configMap"]
			if !e && !pr && !cm {
				t.Errorf("%s: volume %v", phase, v)
			}
		}
		if b, _ := json.Marshal(p.Volumes); !strings.Contains(string(b), `"audience":"statecairn-runner"`) {
			t.Errorf("%s: no projected token for the runner API", phase)
		}
	}
}

// fakeKube is a Kubernetes API that keeps Jobs in memory.
type fakeKube struct {
	mu       sync.Mutex
	jobs     map[string]map[string]any
	statuses map[string]kube.JobStatus
	requests []string
}

func (f *fakeKube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	base := "/apis/batch/v1/namespaces/statecairn-runners/jobs"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == base:
		var job map[string]any
		b, _ := io.ReadAll(r.Body)
		if json.Unmarshal(b, &job) != nil {
			http.Error(w, `{"reason":"BadRequest"}`, http.StatusBadRequest)
			return
		}
		name := job["metadata"].(map[string]any)["name"].(string)
		if _, ok := f.jobs[name]; ok {
			http.Error(w, `{"reason":"AlreadyExists"}`, http.StatusConflict)
			return
		}
		f.jobs[name] = job
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(b)
	case r.Method == http.MethodGet && r.URL.Path == base:
		var items []kube.Job
		for name := range f.jobs {
			items = append(items, kube.Job{Metadata: kube.ObjectMeta{Name: name}, Status: f.statuses[name]})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, base+"/"):
		name := strings.TrimPrefix(r.URL.Path, base+"/")
		if _, ok := f.jobs[name]; !ok {
			http.Error(w, `{"reason":"NotFound"}`, http.StatusNotFound)
			return
		}
		delete(f.jobs, name)
		_, _ = io.WriteString(w, `{}`)
	default:
		http.Error(w, `{"reason":"NotFound"}`, http.StatusNotFound)
	}
}

func TestExecutor(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ws, cv, runID := id.New("ws"), id.New("cv"), id.New("run")
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, []any{ws, boot.OrganizationID, boot.ProjectID}},
		{`INSERT INTO configuration_versions (id, workspace_id, status, object_key, size_bytes, sha256, created_by) VALUES ($1, $2, 'uploaded', 'k', 1, decode(repeat('00', 32), 'hex'), 'system')`, []any{cv, ws}},
		{`INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by) VALUES ($1, $2, $3, 'planning', '1.17.1', 'system')`, []any{runID, ws, cv}},
	} {
		if _, err := admin.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}

	f := &fakeKube{jobs: map[string]map[string]any{}, statuses: map[string]kube.JobStatus{}}
	srv := httptest.NewTLSServer(f)
	defer srv.Close()
	dir := t.TempDir()
	ca, token := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("api-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := kube.New(srv.URL, ca, token)
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(app, k, cfg)
	if err != nil {
		t.Fatal(err)
	}

	job := runs.Job{Name: "sc-job-plan", RunID: runID, Phase: runs.PlanPhase}
	if err := e.Start(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(ctx, job); err != nil {
		t.Errorf("second Start: %v", err)
	}
	created := decodeSpec(t, f.jobs["sc-job-plan"])
	if want := ServiceAccount("project", boot.ProjectID, ws, runs.PlanPhase); created.Spec.Template.Spec.ServiceAccountName != want {
		t.Errorf("service account %q, want %q", created.Spec.Template.Spec.ServiceAccountName, want)
	}
	// A workspace with its own scope gets its own ServiceAccount.
	if _, err := admin.Exec(ctx, `UPDATE workspaces SET runner_scope = 'workspace' WHERE id = $1`, ws); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(ctx, runs.Job{Name: "sc-job-apply", RunID: runID, Phase: runs.ApplyPhase}); err != nil {
		t.Fatal(err)
	}
	if got := decodeSpec(t, f.jobs["sc-job-apply"]).Spec.Template.Spec.ServiceAccountName; got != ServiceAccount("workspace", "", ws, runs.ApplyPhase) {
		t.Errorf("workspace scope: %s", got)
	}

	f.statuses["sc-job-plan"] = kube.JobStatus{Conditions: []struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	}{{Type: "Failed", Status: "True"}}}
	list, err := e.List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("List = %v, %v", list, err)
	}
	for _, s := range list {
		want := runs.JobRunning
		if s.Name == "sc-job-plan" {
			want = runs.JobFailed
		}
		if s.State != want {
			t.Errorf("%s: state %v", s.Name, s.State)
		}
	}

	if err := e.Cancel(ctx, "sc-job-plan"); err != nil {
		t.Fatal(err)
	}
	if err := e.Delete(ctx, "sc-job-apply"); err != nil {
		t.Fatal(err)
	}
	if err := e.Delete(ctx, "sc-job-apply"); err != nil {
		t.Errorf("deleting a deleted job: %v", err)
	}
	reqs := strings.Join(f.requests, "\n")
	for _, want := range []string{
		"POST /apis/batch/v1/namespaces/statecairn-runners/jobs?fieldValidation=Strict",
		"GET /apis/batch/v1/namespaces/statecairn-runners/jobs?labelSelector=statecairn.hirokimatsueda.github.io%2Fmanaged%3Dtrue",
		"DELETE /apis/batch/v1/namespaces/statecairn-runners/jobs/sc-job-plan?propagationPolicy=Background\n",
		"DELETE /apis/batch/v1/namespaces/statecairn-runners/jobs/sc-job-apply?gracePeriodSeconds=0&propagationPolicy=Background",
	} {
		if !strings.Contains(reqs+"\n", want) {
			t.Errorf("no request %q in\n%s", want, reqs)
		}
	}
}

func TestState(t *testing.T) {
	cond := func(typ string) kube.JobStatus {
		return kube.JobStatus{Conditions: []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		}{{Type: typ, Status: "True"}}}
	}
	for name, c := range map[string]struct {
		s    kube.JobStatus
		want runs.JobState
	}{
		"running":   {kube.JobStatus{Active: 1}, runs.JobRunning},
		"complete":  {cond("Complete"), runs.JobSucceeded},
		"failed":    {cond("Failed"), runs.JobFailed},
		"succeeded": {kube.JobStatus{Succeeded: 1}, runs.JobSucceeded},
		"pod fail":  {kube.JobStatus{Failed: 1}, runs.JobFailed},
	} {
		if got := state(c.s); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
