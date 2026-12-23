//go:build kind

// Integration tests against a kind cluster with deploy/base applied.
// They use kubectl for what the test
// sets up, and statecairn's own clients, with the statecairn-api
// ServiceAccount's token, for what the API does: so they also check that
// the RBAC in deploy/base is enough.
//
//	kind create cluster --name statecairn
//	go test -tags kind ./internal/runs/kubeexec/
//
// STATECAIRN_KIND_CONTEXT names another kubectl context.
package kubeexec

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/kube"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runnerapi"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const runnerNS = "statecairn-runners"

func kubeContext() string {
	if c := os.Getenv("STATECAIRN_KIND_CONTEXT"); c != "" {
		return c
	}
	return "kind-statecairn"
}

func kubectl(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("kubectl", append([]string{"--context", kubeContext()}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("kubectl %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// apiClient is a Kubernetes client with the statecairn-api ServiceAccount's
// token, as the API Pod has.
func apiClient(t *testing.T) *kube.Client {
	t.Helper()
	dir := t.TempDir()
	server := kubectl(t, "config", "view", "--raw", "--minify", "-o", "jsonpath={.clusters[0].cluster.server}")
	ca, err := base64.StdEncoding.DecodeString(kubectl(t, "config", "view", "--raw", "--minify", "-o", "jsonpath={.clusters[0].cluster.certificate-authority-data}"))
	if err != nil {
		t.Fatal(err)
	}
	caFile, tokenFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	if err := os.WriteFile(caFile, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte(kubectl(t, "create", "token", "statecairn-api", "-n", "statecairn", "--duration", "1h")), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := kube.New(server, caFile, tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// oneRow answers the executor's one query: the run's workspace scope.
type oneRow struct{ scope, project, workspace string }

func (r oneRow) Scan(dest ...any) error {
	*dest[0].(*string), *dest[1].(*string), *dest[2].(*string) = r.scope, r.project, r.workspace
	return nil
}

type fakeDB struct{ row oneRow }

func (f fakeDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("not used")
}
func (f fakeDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("not used")
}
func (f fakeDB) QueryRow(context.Context, string, ...any) pgx.Row { return f.row }
func (f fakeDB) Begin(context.Context) (pgx.Tx, error)            { return nil, errors.New("not used") }

// The image is never pulled: a Pod that exists is enough for its token.
const testImage = "registry.example.com/statecairn-runner@sha256:1111111111111111111111111111111111111111111111111111111111111111"

func TestKind(t *testing.T) {
	ctx := context.Background()
	kubectl(t, "-n", runnerNS, "patch", "configmap", "statecairn-runner-policy", "--type", "merge", "-p", `{"data":{"image":"`+testImage+`"}}`)
	k := apiClient(t)
	c := cfg
	c.Image = testImage
	runID := "run-KindTest" + time.Now().Format("150405")
	sa := ServiceAccount("project", "prj-KindTestProject1", "ws-x", runs.PlanPhase)
	_ = exec.Command("kubectl", "--context", kubeContext(), "-n", runnerNS, "create", "serviceaccount", sa).Run()
	e, err := New(fakeDB{oneRow{"project", "prj-KindTestProject1", "ws-x"}}, k, c)
	if err != nil {
		t.Fatal(err)
	}
	job := runs.Job{Name: queue.JobName(runID, runs.PlanPhase), RunID: runID, Phase: runs.PlanPhase}
	t.Cleanup(func() { _ = e.Delete(context.Background(), job.Name) })

	// The executor's Job is admitted, and created once.
	if err := e.Start(ctx, job); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := e.Start(ctx, job); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	list, err := e.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range list {
		found = found || s.Name == job.Name
	}
	if !found {
		t.Fatalf("List = %+v", list)
	}
	// So is an apply's, on the apply nodes.
	applyJob := runs.Job{Name: queue.JobName(runID, runs.ApplyPhase), RunID: runID, Phase: runs.ApplyPhase}
	if err := e.Start(ctx, applyJob); err != nil {
		t.Fatalf("Start apply: %v", err)
	}
	if err := e.Delete(ctx, applyJob.Name); err != nil {
		t.Fatal(err)
	}

	// The ValidatingAdmissionPolicy refuses Jobs that are not the runner's.
	for name, change := range map[string]func(spec map[string]any){
		"other image": func(s map[string]any) {
			container(s)["image"] = "registry.example.com/other@sha256:" + strings.Repeat("2", 64)
		},
		"token mounted": func(s map[string]any) { pod(s)["automountServiceAccountToken"] = true },
		"writable root": func(s map[string]any) { securityContext(s)["readOnlyRootFilesystem"] = false },
		"other account": func(s map[string]any) { pod(s)["serviceAccountName"] = "default" },
		"no deadline":   func(s map[string]any) { delete(s["spec"].(map[string]any), "activeDeadlineSeconds") },
		"hostPath volume": func(s map[string]any) {
			pod(s)["volumes"] = append(pod(s)["volumes"].([]map[string]any), map[string]any{"name": "h", "hostPath": map[string]any{"path": "/"}})
		},
		// Node isolation and projected tokens.
		"apply account": func(s map[string]any) {
			pod(s)["serviceAccountName"] = ServiceAccount("project", "prj-KindTestProject1", "ws-x", runs.ApplyPhase)
		},
		"no phase label": func(s map[string]any) {
			delete(s["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["labels"].(map[string]string), LabelPhase)
		},
		"node name":   func(s map[string]any) { pod(s)["nodeName"] = "some-node" },
		"apply nodes": func(s map[string]any) { pod(s)["nodeSelector"] = map[string]string{LabelNodePool: "runner-apply"} },
		"no selector": func(s map[string]any) { delete(pod(s), "nodeSelector") },
		"host aliases": func(s map[string]any) {
			pod(s)["hostAliases"] = []map[string]any{{"ip": "192.0.2.1", "hostnames": []string{"example.com"}}}
		},
		"any toleration": func(s map[string]any) {
			pod(s)["tolerations"] = append(pod(s)["tolerations"].([]map[string]any), map[string]any{"operator": "Exists"})
		},
		"affinity": func(s map[string]any) {
			pod(s)["affinity"] = map[string]any{"nodeAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
				"nodeSelectorTerms": []map[string]any{{"matchExpressions": []map[string]any{{"key": LabelNodePool, "operator": "In", "values": []string{"runner-apply"}}}}}}}}
		},
		"API token": func(s map[string]any) {
			pod(s)["volumes"] = append(pod(s)["volumes"].([]map[string]any), map[string]any{"name": "k", "projected": map[string]any{"sources": []map[string]any{
				{"serviceAccountToken": map[string]any{"path": "token"}}}}})
		},
		// The STS token of web identity is for k3s only: the base policy
		// (EKS) keeps refusing it; the k3s overlay allows it.
		"STS token": func(s map[string]any) {
			pod(s)["volumes"] = append(pod(s)["volumes"].([]map[string]any), map[string]any{"name": "aws-token", "projected": map[string]any{"sources": []map[string]any{
				{"serviceAccountToken": map[string]any{"audience": AWSTokenAudience, "path": "token"}}}}})
		},
	} {
		// Lower case: an invalid name would be refused before the policy runs.
		spec := c.Spec(runs.Job{Name: "sc-refused-" + strings.ToLower(strings.ReplaceAll(name, " ", "-")), RunID: runID, Phase: runs.PlanPhase}, sa)
		change(spec)
		err := k.CreateJob(ctx, runnerNS, spec)
		var se *kube.StatusError
		if !errors.As(err, &se) || (se.Code != http.StatusUnprocessableEntity && se.Code != http.StatusForbidden) {
			t.Errorf("%s: err = %v", name, err)
			_ = k.DeleteJob(ctx, runnerNS, spec["metadata"].(map[string]any)["name"].(string), nil)
		}
	}

	// A token bound to the Job's Pod names its run and phase.
	podName, podUID := waitForPod(t, runID)
	token := kubectl(t, "-n", runnerNS, "create", "token", sa, "--audience", runnerapi.Audience,
		"--bound-object-kind", "Pod", "--bound-object-name", podName, "--bound-object-uid", podUID)
	auth := &runnerapi.TokenReviewAuth{Kube: k, Namespace: runnerNS, JobName: queue.JobName}
	id, err := auth.Authenticate(bearer(token))
	if err != nil || id.RunID != runID || id.Phase != runs.PlanPhase || id.Pod != podName+"/"+podUID {
		t.Fatalf("Authenticate = %+v, %v", id, err)
	}
	// Another audience is refused.
	other := kubectl(t, "-n", runnerNS, "create", "token", sa, "--bound-object-kind", "Pod", "--bound-object-name", podName, "--bound-object-uid", podUID)
	if _, err := (&runnerapi.TokenReviewAuth{Kube: k, Namespace: runnerNS, JobName: queue.JobName}).Authenticate(bearer(other)); !errors.Is(err, runnerapi.ErrUnauthenticated) {
		t.Errorf("other audience: %v", err)
	}

	// Deleting the Job (a cancel) removes the Pod, and its token stops working.
	if err := e.Cancel(ctx, job.Name); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		fresh := &runnerapi.TokenReviewAuth{Kube: k, Namespace: runnerNS, JobName: queue.JobName}
		_, err := fresh.Authenticate(bearer(token))
		if errors.Is(err, runnerapi.ErrUnauthenticated) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the token still works after the Job was deleted: %v", err)
		}
		time.Sleep(2 * time.Second)
	}
}

func bearer(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, runnerapi.Prefix+"/job", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func waitForPod(t *testing.T, runID string) (name, uid string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out := kubectl(t, "-n", runnerNS, "get", "pods", "-l", LabelRun+"="+runID, "-o", "jsonpath={.items[0].metadata.name} {.items[0].metadata.uid}")
		if name, uid, ok := strings.Cut(out, " "); ok && name != "" && uid != "" {
			return name, uid
		}
		if time.Now().After(deadline) {
			t.Fatal("the Job's Pod did not appear")
		}
		time.Sleep(time.Second)
	}
}

func pod(spec map[string]any) map[string]any {
	return spec["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
}

func container(spec map[string]any) map[string]any {
	return pod(spec)["containers"].([]any)[0].(map[string]any)
}

func securityContext(spec map[string]any) map[string]any {
	return container(spec)["securityContext"].(map[string]any)
}

// TestK3sAdmission checks the k3s overlay's ValidatingAdmissionPolicy
// (deploy/k3s): it admits the Jobs of one node with the
// STS token of web identity, and still refuses what the base refuses
// except the node pools. It runs after the overlay is applied over the
// base (CI's kind job), so only when STATECAIRN_KIND_K3S=1.
func TestK3sAdmission(t *testing.T) {
	if os.Getenv("STATECAIRN_KIND_K3S") != "1" {
		t.Skip("set STATECAIRN_KIND_K3S=1 after kubectl apply -k deploy/k3s")
	}
	ctx := context.Background()
	kubectl(t, "-n", runnerNS, "patch", "configmap", "statecairn-runner-policy", "--type", "merge", "-p", `{"data":{"image":"`+testImage+`"}}`)
	k := apiClient(t)
	c := cfg
	c.Image = testImage
	c.RoleARNPrefix = "arn:aws:iam::111122223333:role/sc-runner-"
	c.SingleNode = true
	runID := "run-K3sTest" + time.Now().Format("150405")
	for _, phase := range []runs.Phase{runs.PlanPhase, runs.ApplyPhase} {
		sa := ServiceAccount("project", "prj-KindTestProject1", "ws-x", phase)
		_ = exec.Command("kubectl", "--context", kubeContext(), "-n", runnerNS, "create", "serviceaccount", sa).Run()
		spec := c.Spec(runs.Job{Name: queue.JobName(runID, phase), RunID: runID, Phase: phase}, sa)
		// The API server takes the replaced policy up after a moment.
		deadline := time.Now().Add(time.Minute)
		for {
			err := k.CreateJob(ctx, runnerNS, spec)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the k3s Job is refused: %v", phase, err)
			}
			time.Sleep(2 * time.Second)
		}
		_ = k.DeleteJob(ctx, runnerNS, queue.JobName(runID, phase), nil)
	}

	sa := ServiceAccount("project", "prj-KindTestProject1", "ws-x", runs.PlanPhase)
	for name, change := range map[string]func(spec map[string]any){
		"node selector": func(s map[string]any) { pod(s)["nodeSelector"] = map[string]string{LabelNodePool: "runner-plan"} },
		"toleration": func(s map[string]any) {
			pod(s)["tolerations"] = []map[string]any{{"operator": "Exists"}}
		},
		"node name": func(s map[string]any) { pod(s)["nodeName"] = "some-node" },
		"other audience": func(s map[string]any) {
			pod(s)["volumes"] = append(pod(s)["volumes"].([]map[string]any), map[string]any{"name": "k", "projected": map[string]any{"sources": []map[string]any{
				{"serviceAccountToken": map[string]any{"audience": "vault", "path": "token"}}}}})
		},
		"API token": func(s map[string]any) { pod(s)["automountServiceAccountToken"] = true },
		"other image": func(s map[string]any) {
			container(s)["image"] = "registry.example.com/other@sha256:" + strings.Repeat("2", 64)
		},
		"apply account": func(s map[string]any) {
			pod(s)["serviceAccountName"] = ServiceAccount("project", "prj-KindTestProject1", "ws-x", runs.ApplyPhase)
		},
	} {
		spec := c.Spec(runs.Job{Name: "sc-k3s-refused-" + strings.ReplaceAll(name, " ", "-"), RunID: runID, Phase: runs.PlanPhase}, sa)
		change(spec)
		err := k.CreateJob(ctx, runnerNS, spec)
		var se *kube.StatusError
		if !errors.As(err, &se) || (se.Code != http.StatusUnprocessableEntity && se.Code != http.StatusForbidden) {
			t.Errorf("%s: err = %v", name, err)
			_ = k.DeleteJob(ctx, runnerNS, spec["metadata"].(map[string]any)["name"].(string), nil)
		}
	}
}
