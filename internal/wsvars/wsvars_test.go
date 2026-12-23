package wsvars

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
)

func TestForbidden(t *testing.T) {
	for _, k := range []string{
		"AWS_ACCESS_KEY_ID", "aws_secret_access_key", "Aws_Session_Token", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "aws_container_x",
		"AWS_ROLE_ARN", "aws_role_session_name", "TF_CLI_ARGS", "TF_CLI_ARGS_plan", "tf_log", "TF_LOG_PROVIDER", "TF_WORKSPACE", "https_proxy", "no_proxy",
		"PATH", "home", "LD_PRELOAD", "GODEBUG", "TMPDIR", "SSL_CERT_DIR",
		"AWS_ACCESS_KEY", "aws_secret_key",
		"GIT_SSH_COMMAND", "git_config_count", "Git_Askpass", "GIT_CONFIG_KEY_0",
		"GOOGLE_APPLICATION_CREDENTIALS", "google_credentials", "GOOGLE_CLOUD_KEYFILE_JSON", "GCLOUD_KEYFILE_JSON", "GOOGLE_OAUTH_ACCESS_TOKEN", "GOOGLE_IMPERSONATE_SERVICE_ACCOUNT",
	} {
		if !Forbidden(k) {
			t.Errorf("%s allowed", k)
		}
	}
	for _, k := range []string{"AWS_REGION", "AWS_DEFAULT_REGION", "TF_VAR_x", "TFE_PARALLELISM", "GITHUB_TOKEN", "PATHS", "TF_LOGS", "GIT", "GITLAB_TOKEN", "GOOGLE_PROJECT", "GOOGLE_REGION"} {
		if Forbidden(k) {
			t.Errorf("%s refused", k)
		}
	}
}

func TestCheck(t *testing.T) {
	ok := []struct {
		v     Var
		value string
	}{
		{Var{Key: "region", Category: Terraform}, "ap-northeast-1"},
		{Var{Key: "tags", Category: Terraform, HCL: true}, "{\n  team = \"a\"\n}"},
		{Var{Key: "empty", Category: Terraform}, ""},
		{Var{Key: "with-dash", Category: Terraform}, "x\ny"}, // a string may hold anything
		{Var{Key: "AWS_REGION", Category: Env, HCL: true}, "not hcl"},
		{Var{Key: "x", Category: Env, Description: strings.Repeat("説", MaxDescriptionLen)}, ""},
		{Var{Key: strings.Repeat("k", MaxKeyLen), Category: Terraform}, strings.Repeat("v", MaxValueLen)},
	}
	for _, c := range ok {
		if err := Check(c.v, c.value); err != nil {
			t.Errorf("%+v: %v", c.v, err)
		}
	}
	bad := []struct {
		v     Var
		value string
		want  error
	}{
		{Var{Key: "1x", Category: Terraform}, "", ErrInvalid},
		{Var{Key: "a.b", Category: Terraform}, "", ErrInvalid},
		{Var{Key: "with-dash", Category: Env}, "", ErrInvalid},
		{Var{Key: strings.Repeat("k", MaxKeyLen+1), Category: Terraform}, "", ErrInvalid},
		{Var{Key: "x", Category: "other"}, "", ErrInvalid},
		{Var{Key: "x", Category: Terraform, Description: strings.Repeat("d", MaxDescriptionLen+1)}, "", ErrInvalid},
		{Var{Key: "x", Category: Terraform}, strings.Repeat("v", MaxValueLen+1), ErrInvalid},
		{Var{Key: "x", Category: Terraform}, "\xff", ErrInvalid},
		{Var{Key: "x", Category: Terraform, HCL: true}, "1\ny = 2", ErrInvalid},
		{Var{Key: "x", Category: Terraform, HCL: true}, "", ErrInvalid},
		{Var{Key: "aws_access_key_id", Category: Env}, "AKIA", ErrForbiddenKey},
		{Var{Key: "x", Category: Env}, "a\x00b", ErrInvalid},
	}
	for _, c := range bad {
		err := Check(c.v, c.value)
		if !errors.Is(err, c.want) {
			t.Errorf("%+v: %v, want %v", c.v, err, c.want)
		}
		if err != nil && c.value != "" && strings.Contains(err.Error(), c.value) {
			t.Errorf("%+v: the error quotes the value", c.v)
		}
	}
}

func TestSealOpen(t *testing.T) {
	ctx := context.Background()
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"secret", ""} {
		sealed, err := Seal(ctx, env, "org-a", "ws-a", "var-a", value)
		if err != nil {
			t.Fatal(err)
		}
		if value != "" && strings.Contains(string(sealed), value) {
			t.Error("the sealed value holds the plaintext")
		}
		if got, err := Open(ctx, env, "org-a", "ws-a", "var-a", sealed); err != nil || got != value {
			t.Errorf("Open = %q, %v", got, err)
		}
		// Bound to the variable.
		if _, err := Open(ctx, env, "org-a", "ws-a", "var-b", sealed); err == nil {
			t.Error("opened for another variable")
		}
	}
}
