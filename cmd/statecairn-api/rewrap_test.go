package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/rewrap"
	"github.com/hirokimatsueda/statecairn/internal/server"
)

const (
	oldKey = "arn:aws:kms:ap-northeast-1:111122223333:key/00000000-0000-0000-0000-000000000000"
	newKey = "arn:aws:kms:ap-northeast-1:111122223333:key/11111111-1111-1111-1111-111111111111"
)

// rewrap-keys checks its arguments and its AWS settings before it reaches
// AWS or the database (the job itself is tested in internal/rewrap).
func TestRewrapKeysArguments(t *testing.T) {
	for _, args := range [][]string{
		{"rewrap-keys"},
		{"rewrap-keys", "-key", "token", "-from", oldKey, "-to", newKey},
		{"rewrap-keys", "-key", "state", "-to", newKey},
		{"rewrap-keys", "-key", "state", "-from", oldKey},
		{"rewrap-keys", "-key", "state", "-from", oldKey, "-to", newKey, "extra"},
	} {
		if err := run(context.Background(), args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%q: %v", args, err)
		}
	}
	t.Setenv(server.EnvAWSRegion, "")
	t.Setenv(server.EnvStateBucket, "")
	if err := run(context.Background(), []string{"rewrap-keys", "-key", "secrets", "-from", oldKey, "-to", newKey}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), server.EnvAWSRegion) {
		t.Errorf("no Region: %v", err)
	}
	t.Setenv(server.EnvAWSRegion, "ap-northeast-1")
	if err := run(context.Background(), []string{"rewrap-keys", "-key", "state", "-from", oldKey, "-to", newKey}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), server.EnvStateBucket) {
		t.Errorf("state key without a bucket: %v", err)
	}
}

func TestPrintReport(t *testing.T) {
	var b bytes.Buffer
	printReport(&b, rewrap.Report{"s3:state/": {Moved: 3, New: 1}, "db:runs.env_ciphertext": {Failed: 2}}, true)
	got := b.String()
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "OLD") || !strings.HasPrefix(lines[1], "db:runs.env_ciphertext") || !strings.HasPrefix(lines[2], "s3:state/") {
		t.Errorf("report:\n%s", got)
	}
}
