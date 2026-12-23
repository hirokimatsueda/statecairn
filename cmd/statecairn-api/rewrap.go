package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/hirokimatsueda/statecairn/internal/awsapi"
	"github.com/hirokimatsueda/statecairn/internal/rewrap"
	"github.com/hirokimatsueda/statecairn/internal/server"
)

// runRewrapKeys moves the envelopes of one of statecairn's KMS keys from
// the old key to the new one with KMS ReEncrypt, or with -dry-run counts
// them. It is meant to run as a Kubernetes
// Job with a role made for the key change only: kms:ReEncryptFrom on
// the old key, kms:ReEncryptTo on the new one, and for the state key
// s3:ListBucket, s3:GetObject and s3:PutObject on the State bucket. It
// reads STATECAIRN_AWS_REGION, and for the state key
// STATECAIRN_STATE_BUCKET, and takes credentials only from EKS Pod
// Identity or web identity, like serve.
//
// It may run while the API serves, and may be run again: what is already
// under the new key is skipped.
func runRewrapKeys(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rewrap-keys", flag.ContinueOnError)
	fs.SetOutput(stderr)
	key := fs.String("key", "", "which key: state or secrets")
	from := fs.String("from", "", "the old key's ARN (a key ARN, not an alias)")
	to := fs.String("to", "", "the new key's ARN (a key ARN, not an alias)")
	dryRun := fs.Bool("dry-run", false, "count the envelopes under each key and change nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	k := rewrap.Key(*key)
	if (k != rewrap.State && k != rewrap.Secrets) || *from == "" || *to == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	region := os.Getenv(server.EnvAWSRegion)
	bucket := os.Getenv(server.EnvStateBucket)
	if region == "" || (k == rewrap.State && bucket == "") {
		return fmt.Errorf("set %s, and for the state key %s", server.EnvAWSRegion, server.EnvStateBucket)
	}
	creds, err := awsapi.NewCredentials(os.Getenv, region, nil)
	if err != nil {
		return err
	}
	kms, err := awsapi.NewKMS(awsapi.KMSConfig{Region: region, Credentials: creds})
	if err != nil {
		return err
	}
	job := &rewrap.Job{Key: k, From: *from, To: *to, DryRun: *dryRun, KMS: kms, Log: stderr}
	if k == rewrap.State {
		if job.Blobs, err = awsapi.NewS3(awsapi.S3Config{Region: region, Bucket: bucket, Credentials: creds}); err != nil {
			return err
		}
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	job.DB = conn
	r, err := job.Run(ctx)
	printReport(stdout, r, *dryRun)
	if err != nil {
		return err
	}
	switch {
	case *dryRun:
		fmt.Fprintf(stdout, "%d envelopes are under the old key\n", r.Left())
	case r.Failed() > 0:
		return fmt.Errorf("%d envelopes could not be moved (listed above); keep the old key enabled", r.Failed())
	default:
		fmt.Fprintln(stdout, "done; check with -dry-run that none is left under the old key")
	}
	return nil
}

// printReport writes the counts by place.
func printReport(w io.Writer, r rewrap.Report, dryRun bool) {
	if len(r) == 0 {
		return
	}
	first := "MOVED"
	if dryRun {
		first = "OLD"
	}
	fmt.Fprintf(w, "%-32s %8s %8s %8s %8s %8s\n", "PLACE", first, "NEW", "OTHER", "GONE", "FAILED")
	places := make([]string, 0, len(r))
	for p := range r {
		places = append(places, p)
	}
	slices.Sort(places)
	for _, p := range places {
		c := r[p]
		fmt.Fprintf(w, "%-32s %8d %8d %8d %8d %8d\n", p, c.Moved, c.New, c.Other, c.Gone, c.Failed)
	}
}
