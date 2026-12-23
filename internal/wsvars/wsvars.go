// Package wsvars checks and seals workspace variables, the Terraform and
// environment variables a workspace gives its runs.
// Values are sealed one variable at a time
// under the secrets key; nothing here logs or returns a value in an error.
package wsvars

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/runvars"
)

// Limits.
const (
	MaxVars           = 100
	MaxKeyLen         = 128
	MaxValueLen       = 64 << 10
	MaxDescriptionLen = 512 // characters
	// MaxValueVersion is the largest version of a value
	// (statecairn-value-version): the column is an integer (migration
	// 0043).
	MaxValueVersion = 1<<31 - 1
)

// Kind is the encryption context's sc-kind of a variable's value.
const Kind = "variable"

// Categories.
const (
	Terraform = "terraform"
	Env       = "env"
)

var (
	// terraformKey is a Terraform identifier, as for run variables.
	terraformKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	// envKey is a shell variable name.
	envKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// ErrInvalid is returned for a variable that is refused; its message says
// why without quoting the value.
var ErrInvalid = errors.New("invalid variable")

// ErrForbiddenKey is returned for an environment variable whose name the
// runner must decide (threat-model.md §6.4).
var ErrForbiddenKey = errors.New("forbidden environment variable")

// forbidden lists the environment variables refused by name, and
// forbiddenPrefixes those refused by prefix, upper-cased
// (threat-model.md §6.4). Names are compared without regard to case.
var (
	forbidden = map[string]bool{
		"AWS_ACCESS_KEY_ID": true, "AWS_SECRET_ACCESS_KEY": true, "AWS_SESSION_TOKEN": true, "AWS_PROFILE": true,
		// Older names of the static keys that the AWS SDKs still read
		// (aws-sdk-go credentials/env_provider.go, aws-sdk-go-v2
		// config/env_config.go).
		"AWS_ACCESS_KEY": true, "AWS_SECRET_KEY": true,
		// Credential files, and web identity's role, token and session,
		// which the Job sets on k3s.
		"AWS_SHARED_CREDENTIALS_FILE": true, "AWS_CONFIG_FILE": true, "AWS_WEB_IDENTITY_TOKEN_FILE": true, "AWS_ROLE_ARN": true, "AWS_ROLE_SESSION_NAME": true,
		"TF_CLI_CONFIG_FILE": true, "TF_CLI_ARGS": true, "TF_PLUGIN_CACHE_DIR": true, "TF_DATA_DIR": true, "TF_LOG": true,
		"TF_INPUT": true, "TF_IN_AUTOMATION": true, "TF_WORKSPACE": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
		"PATH": true, "HOME": true, "LD_PRELOAD": true, "LD_LIBRARY_PATH": true, "GODEBUG": true, "TMPDIR": true,
		// The google provider's credentials: a static key, or a token or
		// service account other than the one the owners chose.
		"GOOGLE_APPLICATION_CREDENTIALS": true, "GOOGLE_CREDENTIALS": true, "GOOGLE_CLOUD_KEYFILE_JSON": true, "GCLOUD_KEYFILE_JSON": true,
		"GOOGLE_OAUTH_ACCESS_TOKEN": true, "GOOGLE_IMPERSONATE_SERVICE_ACCOUNT": true,
	}
	// GIT_: the runner configures git through its environment.
	forbiddenPrefixes = []string{"AWS_CONTAINER_", "TF_CLI_ARGS_", "TF_LOG_", "GIT_"}
)

// Forbidden reports whether key may not be an environment variable.
func Forbidden(key string) bool {
	k := strings.ToUpper(key)
	if forbidden[k] {
		return true
	}
	for _, p := range forbiddenPrefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

// Var is a variable's settings as they will be stored.
type Var struct {
	Key, Category, Description string
	HCL, Sensitive             bool
}

// Check checks v and its value. An environment variable with a forbidden
// name returns an error wrapping ErrForbiddenKey; anything else refused
// wraps ErrInvalid.
func Check(v Var, value string) error {
	switch v.Category {
	case Terraform:
		if len(v.Key) > MaxKeyLen || !terraformKey.MatchString(v.Key) {
			return fmt.Errorf("%w: the key must be a Terraform identifier of at most %d characters", ErrInvalid, MaxKeyLen)
		}
	case Env:
		if len(v.Key) > MaxKeyLen || !envKey.MatchString(v.Key) {
			return fmt.Errorf("%w: the key must be an environment variable name of at most %d characters", ErrInvalid, MaxKeyLen)
		}
		if Forbidden(v.Key) {
			return fmt.Errorf("%w: %s is set by the runner and cannot be a workspace variable", ErrForbiddenKey, v.Key)
		}
	default:
		return fmt.Errorf("%w: category must be terraform or env", ErrInvalid)
	}
	if utf8.RuneCountInString(v.Description) > MaxDescriptionLen {
		return fmt.Errorf("%w: the description is longer than %d characters", ErrInvalid, MaxDescriptionLen)
	}
	if len(value) > MaxValueLen {
		return fmt.Errorf("%w: the value is larger than %d bytes", ErrInvalid, MaxValueLen)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: the value is not UTF-8", ErrInvalid)
	}
	// An environment cannot hold NUL; the run would fail to start.
	if v.Category == Env && strings.ContainsRune(value, 0) {
		return fmt.Errorf("%w: an environment variable cannot contain NUL", ErrInvalid)
	}
	// hcl has no effect on environment variables.
	if v.Category == Terraform && v.HCL {
		if err := runvars.CheckExpression(value); err != nil {
			return fmt.Errorf("%w: the value is not one HCL expression: %v", ErrInvalid, err)
		}
	}
	return nil
}

func sealContext(org, workspace, varID string) envelope.Context {
	return envelope.Context{Org: org, Workspace: workspace, Object: varID, Kind: Kind}
}

// Seal seals a variable's value, bound to the variable.
func Seal(ctx context.Context, env *envelope.Envelope, org, workspace, varID, value string) ([]byte, error) {
	return env.Seal(ctx, sealContext(org, workspace, varID), []byte(value))
}

// Open opens what Seal sealed for the same variable.
func Open(ctx context.Context, env *envelope.Envelope, org, workspace, varID string, sealed []byte) (string, error) {
	plain, err := env.Open(ctx, sealContext(org, workspace, varID), sealed)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
