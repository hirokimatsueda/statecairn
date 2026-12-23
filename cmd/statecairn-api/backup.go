package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/awsapi"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/server"
)

// The database backup of the k3s profile:
// pg_dump writes the dump to a file, backup-db seals it with
// statecairn's envelope encryption and puts it in the backup bucket, and
// restore-db-fetch gets one back and opens it to a file for pg_restore.
// Neither command reads the database.

// envBackupBucket names the backup bucket. It is not the State bucket: the
// API's role may delete objects there, and must not be able to delete
// backups.
const envBackupBucket = "STATECAIRN_BACKUP_BUCKET"

const (
	// backupKind is the envelope kind of a backup. The API's role may not
	// decrypt it; only the restore role made for a restore may.
	backupKind = "db-backup"
	// backupScope stands for the organization and the workspace in the
	// encryption context: a backup belongs to the whole instance.
	backupScope = "instance"
	// defaultBackupMax bounds the dump: the envelope seals it in memory in
	// one piece.
	defaultBackupMax = 256 << 20
	// envelopeOverhead is the most an envelope adds to its plaintext: the
	// version, the two length-prefixed header fields at their largest
	// (envelope.go), the nonce and the GCM tag.
	envelopeOverhead = 1 + 2 + 2048 + 2 + 6144 + 12 + 16
	backupTimeLayout = "20060102T150405Z"
)

// backupKeyPattern is the S3 key of a backup: the UTC time it was taken
// and its ID, which is the envelope's object.
var backupKeyPattern = regexp.MustCompile(`^db/([0-9]{8}T[0-9]{6}Z)-(dbb-[0-9A-Za-z]{16})\.dump$`)

func backupContext(backupID string) envelope.Context {
	return envelope.Context{Org: backupScope, Workspace: backupScope, Object: backupID, Kind: backupKind}
}

type backupPutter interface {
	Put(ctx context.Context, key string, body []byte) error
}

type backupGetter interface {
	Get(ctx context.Context, key string, max int64) ([]byte, error)
}

// sealBackup reads the dump in file, seals it under a new backup ID and
// puts it in the bucket. It returns the key and the dump's size.
func sealBackup(ctx context.Context, env *envelope.Envelope, bucket backupPutter, file string, max int64, now time.Time) (string, int64, error) {
	dump, err := readDump(file, max)
	if err != nil {
		return "", 0, err
	}
	defer clear(dump)
	backupID := id.New("dbb")
	sealed, err := env.Seal(ctx, backupContext(backupID), dump)
	if err != nil {
		return "", 0, err
	}
	key := "db/" + now.UTC().Format(backupTimeLayout) + "-" + backupID + ".dump"
	if err := bucket.Put(ctx, key, sealed); err != nil {
		return "", 0, fmt.Errorf("put the backup: %w", err)
	}
	return key, int64(len(dump)), nil
}

// readDump reads a regular, non-empty file of at most max bytes. An empty
// file means pg_dump did not write the dump.
func readDump(file string, max int64) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	switch {
	case !fi.Mode().IsRegular():
		return nil, fmt.Errorf("%s is not a regular file", file)
	case fi.Size() == 0:
		return nil, fmt.Errorf("%s is empty", file)
	case fi.Size() > max:
		return nil, fmt.Errorf("the dump is %d bytes, over the limit of %d (see -max-bytes)", fi.Size(), max)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		clear(b)
		return nil, fmt.Errorf("the dump grew over the limit of %d bytes while it was read", max)
	}
	return b, nil
}

// fetchBackup gets the backup at key, opens it and writes the dump to
// file, which must not exist yet. It returns the dump's size.
func fetchBackup(ctx context.Context, env *envelope.Envelope, bucket backupGetter, key, file string, max int64) (int64, error) {
	m := backupKeyPattern.FindStringSubmatch(key)
	if m == nil {
		return 0, fmt.Errorf("%q is not the key of a backup (db/<time>-dbb-<ID>.dump)", key)
	}
	sealed, err := bucket.Get(ctx, key, max+envelopeOverhead)
	if err != nil {
		if errors.Is(err, awsapi.ErrTooLarge) {
			return 0, fmt.Errorf("the backup is over the limit of %d bytes (see -max-bytes)", max)
		}
		return 0, fmt.Errorf("get the backup: %w", err)
	}
	dump, err := env.Open(ctx, backupContext(m[2]), sealed)
	if err != nil {
		return 0, err
	}
	defer clear(dump)
	if int64(len(dump)) > max {
		return 0, fmt.Errorf("the dump is %d bytes, over the limit of %d (see -max-bytes)", len(dump), max)
	}
	if err := writeNewFile(file, dump); err != nil {
		return 0, err
	}
	return int64(len(dump)), nil
}

// writeNewFile writes b to a new file readable by its owner only, and
// removes the file if writing fails.
func writeNewFile(file string, b []byte) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(file)
		return err
	}
	return nil
}

// backupAWS returns the envelope and the bucket from STATECAIRN_AWS_REGION,
// STATECAIRN_BACKUP_BUCKET and STATECAIRN_STATE_KMS_KEY_ID, with
// credentials from EKS Pod Identity or web identity, like serve.
func backupAWS() (*envelope.Envelope, *awsapi.S3, error) {
	region := os.Getenv(server.EnvAWSRegion)
	bucket := os.Getenv(envBackupBucket)
	keyID := os.Getenv(server.EnvStateKMSKeyID)
	if region == "" || bucket == "" || keyID == "" {
		return nil, nil, fmt.Errorf("set %s, %s and %s", server.EnvAWSRegion, envBackupBucket, server.EnvStateKMSKeyID)
	}
	creds, err := awsapi.NewCredentials(os.Getenv, region, nil)
	if err != nil {
		return nil, nil, err
	}
	kms, err := awsapi.NewKMS(awsapi.KMSConfig{Region: region, Credentials: creds})
	if err != nil {
		return nil, nil, err
	}
	env, err := envelope.New(kms, keyID)
	if err != nil {
		return nil, nil, err
	}
	s3, err := awsapi.NewS3(awsapi.S3Config{Region: region, Bucket: bucket, Credentials: creds})
	if err != nil {
		return nil, nil, err
	}
	return env, s3, nil
}

// runBackupDB seals the dump pg_dump wrote and puts it in the backup
// bucket. It runs in the backup CronJob with a role that may only put
// objects in that bucket and make data keys for backups.
func runBackupDB(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backup-db", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", "the dump pg_dump -Fc wrote")
	max := fs.Int64("max-bytes", defaultBackupMax, "the largest dump to back up")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" || *max <= 0 || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	env, bucket, err := backupAWS()
	if err != nil {
		return err
	}
	start := time.Now()
	key, size, err := sealBackup(ctx, env, bucket, *file, *max, start)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "backed up %d bytes to %s in %s\n", size, key, time.Since(start).Round(time.Millisecond))
	return nil
}

// runRestoreDBFetch gets a backup from the backup bucket, opens it and
// writes the dump for pg_restore. It runs in the restore Job with the role
// made for a restore only.
func runRestoreDBFetch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("restore-db-fetch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	key := fs.String("key", "", "the backup's key in the bucket (db/<time>-dbb-<ID>.dump)")
	file := fs.String("file", "", "where to write the dump; must not exist")
	max := fs.Int64("max-bytes", defaultBackupMax, "the largest dump to fetch")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !backupKeyPattern.MatchString(*key) || *file == "" || *max <= 0 || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	env, bucket, err := backupAWS()
	if err != nil {
		return err
	}
	size, err := fetchBackup(ctx, env, bucket, *key, *file, *max)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "wrote %d bytes from %s to %s\n", size, *key, *file)
	return nil
}
