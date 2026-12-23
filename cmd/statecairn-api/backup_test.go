package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/server"
)

func backupEnvelope(t *testing.T, kms *fakeaws.KMS) *envelope.Envelope {
	t.Helper()
	env, err := envelope.New(kms, fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// A backup goes to the bucket sealed for its own ID with the db-backup
// kind, and restore-db-fetch's part writes the same bytes back.
func TestBackupRoundTrip(t *testing.T) {
	ctx := context.Background()
	kms := fakeaws.NewKMS()
	env := backupEnvelope(t, kms)
	bucket := fakeaws.NewS3()
	dir := t.TempDir()
	dump := []byte("PGDMP pretend dump with a secret-looking line\n")
	in := filepath.Join(dir, "in.dump")
	if err := os.WriteFile(in, dump, 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 14, 18, 0, 5, 0, time.FixedZone("JST", 9*3600))
	key, size, err := sealBackup(ctx, env, bucket, in, 1024, now)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(dump)) {
		t.Errorf("size %d", size)
	}
	m := backupKeyPattern.FindStringSubmatch(key)
	if m == nil || m[1] != "20261214T090005Z" {
		t.Fatalf("key %q", key)
	}
	objs := bucket.Objects()
	if len(objs) != 1 || bytes.Contains(objs[key], dump) {
		t.Fatalf("objects: %d, plaintext stored: %v", len(objs), bytes.Contains(objs[key], dump))
	}
	// The envelope opens only as this backup of the db-backup kind.
	if _, err := env.Open(ctx, backupContext(m[2]), objs[key]); err != nil {
		t.Fatal(err)
	}
	for _, c := range []envelope.Context{
		{Org: backupScope, Workspace: backupScope, Object: m[2], Kind: "state"},
		backupContext("dbb-0000000000000000"),
	} {
		if _, err := env.Open(ctx, c, objs[key]); err == nil {
			t.Errorf("opened as %+v", c)
		}
	}

	out := filepath.Join(dir, "out.dump")
	n, err := fetchBackup(ctx, env, bucket, key, out, 1024)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(dump)) || !bytes.Equal(got, dump) {
		t.Errorf("fetched %d bytes %q", n, got)
	}
	if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode: %v %v", fi, err)
	}
	// An existing file is never overwritten.
	if _, err := fetchBackup(ctx, env, bucket, key, out, 1024); err == nil {
		t.Error("overwrote an existing file")
	}
}

func TestBackupRefusesBadDumps(t *testing.T) {
	ctx := context.Background()
	env := backupEnvelope(t, fakeaws.NewKMS())
	bucket := fakeaws.NewS3()
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.dump")
	big := filepath.Join(dir, "big.dump")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, make([]byte, 11), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{"empty": empty, "over the limit": big, "missing": filepath.Join(dir, "none"), "directory": dir} {
		if _, _, err := sealBackup(ctx, env, bucket, file, 10, time.Now()); err == nil {
			t.Errorf("%s: backed up", name)
		}
	}
	if len(bucket.Objects()) != 0 {
		t.Error("something was put")
	}
	// A failed put is reported.
	bucket.FailPuts(errors.New("denied"))
	ok := filepath.Join(dir, "ok.dump")
	if err := os.WriteFile(ok, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sealBackup(ctx, env, bucket, ok, 10, time.Now()); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("failed put: %v", err)
	}
}

func TestFetchBackupRefuses(t *testing.T) {
	ctx := context.Background()
	env := backupEnvelope(t, fakeaws.NewKMS())
	bucket := fakeaws.NewS3()
	dir := t.TempDir()
	in := filepath.Join(dir, "in.dump")
	if err := os.WriteFile(in, bytes.Repeat([]byte("d"), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	key, _, err := sealBackup(ctx, env, bucket, in, 1024, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	sealed := bucket.Objects()[key]

	// The envelope is bound to the ID in its key: copied under another
	// ID, it does not open.
	moved := "db/20261214T090005Z-dbb-0000000000000000.dump"
	if err := bucket.Put(ctx, moved, sealed); err != nil {
		t.Fatal(err)
	}
	// A changed byte does not open either.
	tampered := bytes.Clone(sealed)
	tampered[len(tampered)-1] ^= 1
	changed := "db/20261214T090005Z-dbb-1111111111111111.dump"
	if err := bucket.Put(ctx, changed, tampered); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		key string
		max int64
	}{
		"moved":          {moved, 1024},
		"tampered":       {changed, 1024},
		"missing":        {"db/20261214T090005Z-dbb-2222222222222222.dump", 1024},
		"over the limit": {key, 10},
		"not a backup":   {"state/org-a/ws-b/sv-c.json", 1024},
		"traversal":      {"db/../x.dump", 1024},
	}
	for name, c := range cases {
		out := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".out")
		if _, err := fetchBackup(ctx, env, bucket, c.key, out, c.max); err == nil {
			t.Errorf("%s: fetched", name)
		}
		if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: left a file: %v", name, err)
		}
	}
}

// The commands check their arguments and settings before they reach AWS.
func TestBackupCommandArguments(t *testing.T) {
	const key = "db/20261214T090005Z-dbb-0123456789abcdef.dump"
	for _, args := range [][]string{
		{"backup-db"},
		{"backup-db", "-file", "x", "extra"},
		{"backup-db", "-file", "x", "-max-bytes", "0"},
		{"restore-db-fetch", "-file", "x"},
		{"restore-db-fetch", "-key", key},
		{"restore-db-fetch", "-key", "db/x.dump", "-file", "x"},
		{"restore-db-fetch", "-key", key, "-file", "x", "-max-bytes", "-1"},
	} {
		if err := run(context.Background(), args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%q: %v", args, err)
		}
	}
	t.Setenv(server.EnvAWSRegion, "ap-northeast-1")
	t.Setenv(server.EnvStateKMSKeyID, fakeaws.AliasARN)
	t.Setenv(envBackupBucket, "")
	for _, args := range [][]string{
		{"backup-db", "-file", "x"},
		{"restore-db-fetch", "-key", key, "-file", "x"},
	} {
		if err := run(context.Background(), args, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), envBackupBucket) {
			t.Errorf("%q without a bucket: %v", args, err)
		}
	}
}
