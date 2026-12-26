package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/jackc/pgx/v5/pgxpool"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestFromEnv(t *testing.T) {
	const url = "postgres://app:secret-password@db.example.com/statecairn"
	c, err := FromEnv(env(map[string]string{
		EnvDatabaseURL:       url,
		EnvTrustedProxyCIDRs: "10.0.0.0/16, 10.1.0.5/16",
		EnvPublicURL:         "https://statecairn.example.com",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != ":8080" || len(c.TrustedProxies) != 2 || c.TrustedProxies[1].String() != "10.1.0.0/16" {
		t.Errorf("config = %+v", c)
	}
	if c.AWSRegion != "" {
		t.Errorf("state storage configured without the variables: %+v", c)
	}
	c, err = FromEnv(env(map[string]string{
		EnvDatabaseURL: url, EnvPublicURL: "https://statecairn.example.com",
		EnvAWSRegion: "ap-northeast-1", EnvStateBucket: "statecairn-state", EnvStateKMSKeyID: "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-state",
		EnvSecretsKMSKeyID: "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-secrets",
	}))
	if err != nil || c.AWSRegion != "ap-northeast-1" || c.StateBucket != "statecairn-state" || c.StateKMSKeyID != "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-state" ||
		c.SecretsKMSKeyID != "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-secrets" {
		t.Errorf("state storage: %+v, %v", c, err)
	}

	c, err = FromEnv(env(map[string]string{
		EnvDatabaseURL: url, EnvPublicURL: "https://statecairn.example.com",
		EnvConfigMaxCompressed: "1048576", EnvConfigMaxUncompressed: " 8388608 ", EnvMaxConcurrentRuns: "3", EnvMaxConcurrentSpeculative: "2",
		EnvRunCreatePerMinute: "0", EnvConfigVersionCreatePerMinute: "120", EnvConfigVersionRetention: "48h",
		EnvConfigVersionKeepApplied: "0",
	}))
	if err != nil || c.ConfigMaxCompressed != 1<<20 || c.ConfigMaxUncompressed != 8<<20 || c.MaxConcurrentRuns != 3 || c.MaxConcurrentSpeculative != 2 ||
		c.CreateLimits.Runs != -1 || c.CreateLimits.ConfigVersions != 120 || c.ConfigRetention != 48*time.Hour || c.KeepApplied != -1 {
		t.Errorf("archive limits: %+v, %v", c, err)
	}

	base := map[string]string{EnvDatabaseURL: url, EnvPublicURL: "https://statecairn.example.com"}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for kk, vv := range base {
			m[kk] = vv
		}
		m[k] = v
		return m
	}
	for name, m := range map[string]map[string]string{
		"no database":              with(EnvDatabaseURL, ""),
		"bad proxies":              with(EnvTrustedProxyCIDRs, "10.0.0.0"),
		"trust everyone":           with(EnvTrustedProxyCIDRs, "0.0.0.0/0"),
		"certificate alone":        with(EnvTLSCertFile, "/etc/tls/cert.pem"),
		"key alone":                with(EnvTLSKeyFile, "/etc/tls/key.pem"),
		"no public URL":            with(EnvPublicURL, ""),
		"GitHub client only":       with(EnvGitHubClientID, "Iv1.id"),
		"GitHub orgs only":         with(EnvGitHubAllowedOrgs, "example-org:1001"),
		"org without ID":           with(EnvGitHubAllowedOrgs, "example-org"),
		"plain http":               with(EnvPublicURL, "http://statecairn.example.com"),
		"region only":              with(EnvAWSRegion, "ap-northeast-1"),
		"compressed too big":       with(EnvConfigMaxCompressed, "67108865"),
		"compressed zero":          with(EnvConfigMaxCompressed, "0"),
		"uncompressed unit":        with(EnvConfigMaxUncompressed, "256MiB"),
		"runs zero":                with(EnvMaxConcurrentRuns, "0"),
		"speculative too many":     with(EnvMaxConcurrentSpeculative, "1001"),
		"negative rate":            with(EnvRunCreatePerMinute, "-1"),
		"rate too high":            with(EnvConfigVersionCreatePerMinute, "10001"),
		"retention unit":           with(EnvConfigVersionRetention, "30d"),
		"retention too short":      with(EnvConfigVersionRetention, "30m"),
		"keep too many":            with(EnvConfigVersionKeepApplied, "1001"),
		"bucket only":              with(EnvStateBucket, "statecairn-state"),
		"KMS key only":             with(EnvStateKMSKeyID, "alias/statecairn-state"),
		"audit without region":     with(EnvAuditBucket, "statecairn-audit"),
		"secrets without state":    with(EnvSecretsKMSKeyID, "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-secrets"),
		"token key without region": with(EnvTokenKMSKeyID, "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-token"),
	} {
		_, err := FromEnv(env(m))
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), "secret-password") {
			t.Errorf("%s: error contains the password: %v", name, err)
		}
	}
}

// The pool has room for work while every holder of a session-level lock
// (minPoolConns) keeps its connection, even if the connection string asks
// for a smaller pool.
func TestPoolConfig(t *testing.T) {
	const url = "postgres://app:secret-password@db.example.com/statecairn"
	for _, tc := range []struct {
		url  string
		want int32
	}{
		{url + "?pool_max_conns=4", minPoolConns},
		{url + "?pool_max_conns=40", 40},
	} {
		c, err := poolConfig(tc.url)
		if err != nil {
			t.Errorf("%s: %v", tc.url, err)
		} else if c.MaxConns != tc.want {
			t.Errorf("%s: %d connections, want %d", tc.url, c.MaxConns, tc.want)
		}
	}
	if _, err := poolConfig("postgres://app:secret-password@db.example.com:port/statecairn"); err == nil || strings.Contains(err.Error(), "secret-password") {
		t.Errorf("bad connection string: %v", err)
	}
}

// The passes that hold a session-level lock on a connection of their own
// and work through the pool do not use up the pool among themselves.
func TestPoolOutlastsLockHolders(t *testing.T) {
	_, app := dbtest.Migrated(t)
	cfg, err := poolConfig(app.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// The reconciler, the notifier, the check run syncer, the drift checks
	// and a push.
	for range 5 {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
	}
	if err := pool.Ping(ctx); err != nil {
		t.Errorf("no connection left for the work: %v", err)
	}
}

// Run serves until its context is done and then stops cleanly, over plain
// HTTP or TLS.
func TestRun(t *testing.T) {
	_, app := dbtest.Migrated(t)
	url := app.Config().ConnString()

	for _, useTLS := range []bool{false, true} {
		c := Config{DatabaseURL: url, PublicURL: "https://statecairn.example.com"}
		client := http.DefaultClient
		scheme := "http"
		if useTLS {
			var pool *x509.CertPool
			c.TLSCertFile, c.TLSKeyFile, pool = writeCertificate(t)
			client = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
			scheme = "https"
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- Run(ctx, c, ln, slog.New(slog.DiscardHandler)) }()

		base := scheme + "://" + ln.Addr().String()
		for _, p := range []struct {
			path string
			want int
		}{{"/readyz", http.StatusNoContent}, {"/app/login", http.StatusOK}, {"/.well-known/terraform.json", http.StatusOK}, {"/api/v2/ping", http.StatusNoContent}} {
			resp, err := getRetry(client, base+p.path)
			if err != nil {
				t.Fatalf("tls=%v %s: %v", useTLS, p.path, err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != p.want {
				t.Errorf("tls=%v %s: %d, want %d", useTLS, p.path, resp.StatusCode, p.want)
			}
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("tls=%v: Run returned %v", useTLS, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not stop")
		}
	}
}

func getRetry(c *http.Client, url string) (*http.Response, error) {
	var err error
	for range 50 {
		var resp *http.Response
		if resp, err = c.Get(url); err == nil {
			return resp, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil, err
}

// writeCertificate writes a self-signed certificate for 127.0.0.1 and
// returns the file names and a pool that trusts it.
func writeCertificate(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}

// The Kubernetes executor's settings come all or none, with the state
// storage, an image by digest and an https runner API URL.
func TestFromEnvRunner(t *testing.T) {
	digest := "registry.example.com/statecairn-runner@sha256:" + strings.Repeat("ab", 32)
	full := map[string]string{
		EnvDatabaseURL: "postgres://app@db.example.com/statecairn", EnvPublicURL: "https://statecairn.example.com",
		EnvAWSRegion: "ap-northeast-1", EnvStateBucket: "statecairn-state", EnvStateKMSKeyID: "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-state",
		EnvRunnerImage: digest, EnvRunnerAPIURL: "https://statecairn-runner-api.statecairn.svc:8443", EnvRunnerCAConfigMap: "statecairn-runner-ca",
		EnvRunnerAPITLSCertFile: "/etc/statecairn/runner-api/tls.crt", EnvRunnerAPITLSKeyFile: "/etc/statecairn/runner-api/tls.key",
	}
	c, err := FromEnv(env(full))
	if err != nil {
		t.Fatal(err)
	}
	if c.Runner.Image != digest || c.Runner.Namespace != "statecairn-runners" || c.RunnerAPIListenAddr != ":8443" {
		t.Errorf("runner config = %+v, listen %s", c.Runner, c.RunnerAPIListenAddr)
	}
	without := func(keys ...string) map[string]string {
		m := map[string]string{}
		for k, v := range full {
			m[k] = v
		}
		for _, k := range keys {
			delete(m, k)
		}
		return m
	}
	set := func(k, v string) map[string]string {
		m := without()
		m[k] = v
		return m
	}
	if c, err := FromEnv(env(without(EnvRunnerImage, EnvRunnerAPIURL, EnvRunnerCAConfigMap, EnvRunnerAPITLSCertFile, EnvRunnerAPITLSKeyFile))); err != nil || c.Runner.Image != "" {
		t.Errorf("none: %+v, %v", c.Runner, err)
	}
	// k3s: web identity and one node.
	k3s := set(EnvRunnerRoleARNPrefix, "arn:aws:iam::111122223333:role/sc-runner-")
	k3s[EnvRunnerSingleNode] = "true"
	if c, err := FromEnv(env(k3s)); err != nil || c.Runner.RoleARNPrefix != k3s[EnvRunnerRoleARNPrefix] || !c.Runner.SingleNode {
		t.Errorf("k3s: %+v, %v", c.Runner, err)
	}
	if c.Runner.RoleARNPrefix != "" || c.Runner.SingleNode {
		t.Errorf("EKS defaults: %+v", c.Runner)
	}
	// The webhook turns events into runs: it needs the App and the runner.
	app := set(EnvGitHubWebhookSecretFile, "/etc/statecairn/github/webhook-secret")
	for k, v := range map[string]string{EnvGitHubClientID: "Iv1.id", EnvGitHubClientSecretFile: "/s", EnvGitHubPrivateKeyFile: "/k",
		EnvGitHubAllowedOrgs: "example-org:1001", EnvGitHubRunCreatePerMinute: "0"} {
		app[k] = v
	}
	if c, err := FromEnv(env(app)); err != nil || c.GitHubRunsPerMinute != -1 {
		t.Errorf("webhook: %d, %v", c.GitHubRunsPerMinute, err)
	}
	if _, err := FromEnv(env(set(EnvGitHubWebhookSecretFile, "/etc/statecairn/github/webhook-secret"))); err == nil {
		t.Error("webhook without the App: accepted")
	}
	// Project Apps ride on the webhook.
	app[EnvGitHubProjectAppsFile] = "/etc/statecairn/github-apps/apps.json"
	if c, err := FromEnv(env(app)); err != nil || c.GitHubProjectAppsFile != app[EnvGitHubProjectAppsFile] {
		t.Errorf("project Apps: %q, %v", c.GitHubProjectAppsFile, err)
	}
	if _, err := FromEnv(env(set(EnvGitHubProjectAppsFile, "/etc/statecairn/github-apps/apps.json"))); err == nil || !strings.Contains(err.Error(), EnvGitHubWebhookSecretFile) {
		t.Errorf("project Apps without the webhook: %v", err)
	}
	delete(app, EnvGitHubProjectAppsFile)
	for _, k := range []string{EnvRunnerImage, EnvRunnerAPIURL, EnvRunnerCAConfigMap, EnvRunnerAPITLSCertFile, EnvRunnerAPITLSKeyFile} {
		delete(app, k)
	}
	if _, err := FromEnv(env(app)); err == nil {
		t.Error("webhook without the runner: accepted")
	}
	for name, m := range map[string]map[string]string{
		"github rate":      set(EnvGitHubRunCreatePerMinute, "-1"),
		"no key":           without(EnvRunnerAPITLSKeyFile),
		"no CA":            without(EnvRunnerCAConfigMap),
		"tag":              set(EnvRunnerImage, "registry.example.com/statecairn-runner:latest"),
		"http":             set(EnvRunnerAPIURL, "http://statecairn-runner-api:8443"),
		"bad namespace":    set(EnvRunnerNamespace, "Runners"),
		"no state storage": without(EnvAWSRegion, EnvStateBucket, EnvStateKMSKeyID),
		"role prefix":      set(EnvRunnerRoleARNPrefix, "arn:aws:iam::111122223333:user/sc-"),
		"single node":      set(EnvRunnerSingleNode, "yes"),
		"namespace alone":  nil, // set below
		"prefix alone":     nil,
	} {
		switch name {
		case "namespace alone":
			m = without(EnvRunnerImage, EnvRunnerAPIURL, EnvRunnerCAConfigMap, EnvRunnerAPITLSCertFile, EnvRunnerAPITLSKeyFile)
			m[EnvRunnerNamespace] = "statecairn-runners"
		case "prefix alone":
			m = without(EnvRunnerImage, EnvRunnerAPIURL, EnvRunnerCAConfigMap, EnvRunnerAPITLSCertFile, EnvRunnerAPITLSKeyFile)
			m[EnvRunnerRoleARNPrefix] = "arn:aws:iam::111122223333:role/sc-runner-"
		}
		if _, err := FromEnv(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
