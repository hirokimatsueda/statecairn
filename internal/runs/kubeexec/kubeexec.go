// Package kubeexec runs the phases of runs as Kubernetes Jobs:
// one Job per run and phase, in the
// runners' namespace, with the statecairn-runner image. It implements
// runs.Executor for the queue.
package kubeexec

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/kube"
	"github.com/hirokimatsueda/statecairn/internal/runs"
)

// The labels on runner Jobs and their Pods. The
// runner API reads run and phase from the Pod (runnerapi.LabelRun).
const (
	LabelManaged = "statecairn.hirokimatsueda.github.io/managed"
	LabelRun     = "statecairn.hirokimatsueda.github.io/run"
	LabelPhase   = "statecairn.hirokimatsueda.github.io/phase"
	// LabelNodePool is the node label and taint that keep plans and
	// applies on their own nodes (T3).
	LabelNodePool = "statecairn.hirokimatsueda.github.io/node-pool"
)

// Paths inside the runner container.
const (
	tokenDir = "/var/run/secrets/statecairn"
	caDir    = "/etc/statecairn/ca"
	homeDir  = "/home/runner"
	// TokenAudience is the audience of the runner's projected token
	// (runnerapi.Audience).
	TokenAudience = "statecairn-runner"
	// awsTokenDir holds the projected token that STS takes for web
	// identity on k3s.
	awsTokenDir = "/var/run/secrets/statecairn-aws"
	// AWSTokenAudience is that token's audience, which the IAM
	// OIDC provider lists and the roles' trust policies require.
	AWSTokenAudience = "sts.amazonaws.com"
)

// Config is how runner Jobs are made.
type Config struct {
	Namespace   string // the runners' namespace
	Image       string // statecairn-runner, by digest
	APIURL      string // the runner API as runners reach it (https://…)
	CAConfigMap string // ConfigMap with the runner API's CA as ca.crt
	// RoleARNPrefix, when set, gives runner Pods AWS credentials by web
	// identity instead of EKS Pod Identity: the role is
	// RoleARNPrefix + the ServiceAccount's name, for example
	// arn:aws:iam::111122223333:role/sc-runner- and sc-p-…-plan.
	RoleARNPrefix string
	// SingleNode leaves out the node pools of the phases, for a cluster of
	// one node. The admission policy must be relaxed to match.
	SingleNode bool
}

var (
	imagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9./:_-]*@sha256:[0-9a-f]{64}$`)
	namePattern  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// roleARNPrefixPattern is an IAM role ARN up to the start of the
	// ServiceAccount's name. A role name has at most 64 characters (IAM
	// user guide "IAM object quotas") and the longest ServiceAccount name
	// is maxServiceAccountLen, so the name's own prefix is kept short.
	roleARNPrefixPattern = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/([\w+=,.@-]+/)*[\w+=,.@-]{0,21}$`)
)

// maxServiceAccountLen is the length of the longest ServiceAccount name:
// "sc-w-", 16 hex-encoded ID characters and "-apply".
const maxServiceAccountLen = 5 + 32 + 6

// Check validates c.
func (c Config) Check() error {
	switch {
	case !namePattern.MatchString(c.Namespace):
		return errors.New("kubeexec: the runner namespace is not a valid name")
	case !imagePattern.MatchString(c.Image):
		return errors.New("kubeexec: the runner image must be given by digest (…@sha256:<64 hex digits>)")
	case !namePattern.MatchString(c.CAConfigMap):
		return errors.New("kubeexec: the CA ConfigMap is not a valid name")
	case c.RoleARNPrefix != "" && !roleARNPrefixPattern.MatchString(c.RoleARNPrefix):
		return fmt.Errorf("kubeexec: the runner role ARN prefix must be arn:aws:iam::<account>:role/[path/]<at most %d characters>", 64-maxServiceAccountLen)
	}
	u, err := url.Parse(c.APIURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return errors.New("kubeexec: the runner API URL must be https")
	}
	return nil
}

// ServiceAccount is the ServiceAccount of a run's Jobs (kubernetes.md §3):
// the project's (sc-p-…) unless the workspace has its own
// (sc-w-…). The ID's random part is hex-encoded, as names are lower case
// and IDs are not.
func ServiceAccount(scope, projectID, workspaceID string, phase runs.Phase) string {
	if scope == "workspace" {
		return "sc-w-" + idHex(workspaceID, "ws-") + "-" + string(phase)
	}
	return "sc-p-" + idHex(projectID, "prj-") + "-" + string(phase)
}

func idHex(id, prefix string) string {
	return hex.EncodeToString([]byte(strings.TrimPrefix(id, prefix)))
}

// Phase settings. The run's tokens for other
// clouds last as long.
func deadline(p runs.Phase) int64 { return p.DeadlineSeconds() }

func grace(p runs.Phase) int64 { return p.GraceSeconds() }

// Spec is the Job for a phase of a run, run by serviceAccount.
func (c Config) Spec(j runs.Job, serviceAccount string) map[string]any {
	pool := "runner-" + string(j.Phase)
	labels := map[string]string{LabelManaged: "true", LabelRun: j.RunID, LabelPhase: string(j.Phase)}
	emptyDir := func(name, size string) map[string]any {
		return map[string]any{"name": name, "emptyDir": map[string]any{"sizeLimit": size}}
	}
	container := map[string]any{
		"name":  "runner",
		"image": c.Image,
		"env": []map[string]any{
			{"name": "STATECAIRN_RUNNER_API", "value": c.APIURL},
			{"name": "STATECAIRN_RUNNER_TOKEN_FILE", "value": tokenDir + "/token"},
			{"name": "STATECAIRN_RUNNER_CA_FILE", "value": caDir + "/ca.crt"},
			{"name": "STATECAIRN_RUNNER_WORK_DIR", "value": "/work"},
			{"name": "HOME", "value": homeDir},
		},
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"readOnlyRootFilesystem":   true,
			"runAsNonRoot":             true,
			"capabilities":             map[string]any{"drop": []string{"ALL"}},
		},
		"resources": map[string]any{
			"requests": map[string]string{"cpu": "500m", "memory": "1Gi", "ephemeral-storage": "2Gi"},
			"limits":   map[string]string{"cpu": "2", "memory": "4Gi", "ephemeral-storage": "8Gi"},
		},
		"volumeMounts": []map[string]any{
			{"name": "work", "mountPath": "/work"},
			{"name": "tmp", "mountPath": "/tmp"},
			{"name": "home", "mountPath": homeDir},
			{"name": "sc-token", "mountPath": tokenDir, "readOnly": true},
			{"name": "sc-ca", "mountPath": caDir, "readOnly": true},
		},
	}
	volumes := []map[string]any{
		emptyDir("work", "6Gi"),
		emptyDir("tmp", "1Gi"),
		emptyDir("home", "1Gi"),
		{"name": "sc-token", "projected": map[string]any{"sources": []map[string]any{
			{"serviceAccountToken": map[string]any{"audience": TokenAudience, "expirationSeconds": 3600, "path": "token"}},
		}}},
		{"name": "sc-ca", "configMap": map[string]any{"name": c.CAConfigMap, "items": []map[string]any{{"key": "ca.crt", "path": "ca.crt"}}}},
	}
	if c.RoleARNPrefix != "" {
		// Web identity: the variables the AWS SDKs and the
		// Terraform AWS provider read, with a token for STS only. The
		// session name shows the run and phase in CloudTrail.
		container["env"] = append(container["env"].([]map[string]any),
			map[string]any{"name": "AWS_ROLE_ARN", "value": c.RoleARNPrefix + serviceAccount},
			map[string]any{"name": "AWS_WEB_IDENTITY_TOKEN_FILE", "value": awsTokenDir + "/token"},
			map[string]any{"name": "AWS_ROLE_SESSION_NAME", "value": j.RunID + "-" + string(j.Phase)})
		container["volumeMounts"] = append(container["volumeMounts"].([]map[string]any),
			map[string]any{"name": "aws-token", "mountPath": awsTokenDir, "readOnly": true})
		volumes = append(volumes, map[string]any{"name": "aws-token", "projected": map[string]any{"sources": []map[string]any{
			{"serviceAccountToken": map[string]any{"audience": AWSTokenAudience, "expirationSeconds": 3600, "path": "token"}},
		}}})
	}
	podSpec := map[string]any{
		"restartPolicy":                 "Never",
		"serviceAccountName":            serviceAccount,
		"automountServiceAccountToken":  false,
		"enableServiceLinks":            false,
		"terminationGracePeriodSeconds": grace(j.Phase),
		"securityContext": map[string]any{
			"runAsNonRoot":   true,
			"runAsUser":      65532,
			"runAsGroup":     65532,
			"fsGroup":        65532,
			"seccompProfile": map[string]any{"type": "RuntimeDefault"},
		},
		"containers": []any{container},
		"volumes":    volumes,
	}
	if !c.SingleNode {
		podSpec["nodeSelector"] = map[string]string{LabelNodePool: pool}
		podSpec["tolerations"] = []map[string]any{
			{"key": LabelNodePool, "operator": "Equal", "value": pool, "effect": "NoSchedule"},
		}
	}
	return map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]any{"name": j.Name, "namespace": c.Namespace, "labels": labels},
		"spec": map[string]any{
			"backoffLimit":            0, // an apply is never run again by itself
			"activeDeadlineSeconds":   deadline(j.Phase),
			"ttlSecondsAfterFinished": 3600,
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec":     podSpec,
			},
		},
	}
}

// Executor creates, lists and deletes runner Jobs.
type Executor struct {
	db   db.Querier
	kube *kube.Client
	cfg  Config
}

// New returns an executor; db must reach the runs and workspaces tables.
func New(q db.Querier, k *kube.Client, cfg Config) (*Executor, error) {
	if q == nil || k == nil {
		return nil, errors.New("kubeexec: a database and a Kubernetes client are required")
	}
	if err := cfg.Check(); err != nil {
		return nil, err
	}
	return &Executor{db: q, kube: k, cfg: cfg}, nil
}

// Start creates the Job; one that exists already counts as created, since
// the queue may hand the same job twice.
func (e *Executor) Start(ctx context.Context, j runs.Job) error {
	var scope, projectID, workspaceID string
	if err := e.db.QueryRow(ctx, `SELECT w.runner_scope, w.project_id, w.id FROM runs r JOIN workspaces w ON w.id = r.workspace_id WHERE r.id = $1`, j.RunID).
		Scan(&scope, &projectID, &workspaceID); err != nil {
		return fmt.Errorf("kubeexec: reading the run: %w", err)
	}
	err := e.kube.CreateJob(ctx, e.cfg.Namespace, e.cfg.Spec(j, ServiceAccount(scope, projectID, workspaceID, j.Phase)))
	if kube.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// List reports the runner Jobs.
func (e *Executor) List(ctx context.Context) ([]runs.JobStatus, error) {
	jobs, err := e.kube.ListJobs(ctx, e.cfg.Namespace, LabelManaged+"=true")
	if err != nil {
		return nil, err
	}
	out := make([]runs.JobStatus, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, runs.JobStatus{Name: j.Metadata.Name, State: state(j.Status)})
	}
	return out, nil
}

// state reads a Job's status: done when it succeeded or failed (a Job
// past its deadline is Failed), running otherwise.
func state(s kube.JobStatus) runs.JobState {
	for _, c := range s.Conditions {
		if c.Status != "True" {
			continue
		}
		switch c.Type {
		case "Complete":
			return runs.JobSucceeded
		case "Failed":
			return runs.JobFailed
		}
	}
	switch {
	case s.Succeeded > 0:
		return runs.JobSucceeded
	case s.Failed > 0:
		return runs.JobFailed
	}
	return runs.JobRunning
}

// Cancel deletes the Job with its Pods' grace, so that the runner gets
// SIGTERM, stops terraform and reports.
func (e *Executor) Cancel(ctx context.Context, name string) error {
	return e.kube.DeleteJob(ctx, e.cfg.Namespace, name, nil)
}

// Delete removes the Job and its Pods at once.
func (e *Executor) Delete(ctx context.Context, name string) error {
	zero := int64(0)
	return e.kube.DeleteJob(ctx, e.cfg.Namespace, name, &zero)
}
