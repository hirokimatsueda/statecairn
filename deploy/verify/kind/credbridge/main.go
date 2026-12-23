// Command credbridge serves temporary AWS credentials to the statecairn API
// in the kind verification environment, in place of the EKS Pod Identity
// agent. It is for that environment only
// and is not part of the statecairn images.
//
// It listens on a loopback address, inside the API's pod. A request must
// carry the shared token (AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE on the
// API's side) in its Authorization header. The credentials come from a
// file holding the Credentials of `aws sts assume-role` (AccessKeyId,
// SecretAccessKey, SessionToken, Expiration), read again on every request
// so that a refreshed Secret takes effect. Credentials without a session
// token or an expiry, or expired ones, are refused: static keys are never
// served. Neither the credentials nor the token are logged.
//
//	credbridge -listen 127.0.0.1:2773 -credentials /run/creds/credentials.json -token /run/token/token
package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// path is where the EKS Pod Identity agent serves credentials; the API is
// configured with the same path here.
const path = "/v1/credentials"

// maxFile bounds the files read on each request.
const maxFile = 16 << 10

func main() {
	listen := flag.String("listen", "127.0.0.1:2773", "loopback address to listen on")
	creds := flag.String("credentials", "", "file with the Credentials of aws sts assume-role")
	token := flag.String("token", "", "file with the token the API sends")
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*listen, *creds, *token, logger); err != nil {
		logger.Error("credbridge stopped", "err", err)
		os.Exit(1)
	}
}

func run(listen, creds, token string, logger *slog.Logger) error {
	if creds == "" || token == "" {
		return errors.New("set -credentials and -token")
	}
	if err := checkLoopback(listen); err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              listen,
		Handler:           newHandler(creds, token, time.Now, logger),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
	}
	logger.Info("credbridge listening", "addr", listen)
	return srv.ListenAndServe()
}

// checkLoopback refuses an address other than a loopback IP, so that the
// credentials are reachable from the pod only.
func checkLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-listen: %w", err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("-listen must be a loopback IP address, not %q", host)
	}
	return nil
}

// stsCredentials is the Credentials object of aws sts assume-role (AWS CLI
// reference).
type stsCredentials struct {
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	SessionToken    string `json:"SessionToken"`
	Expiration      string `json:"Expiration"`
}

// agentCredentials is what the SDK's container credentials client reads.
type agentCredentials struct {
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	Token           string `json:"Token"`
	Expiration      string `json:"Expiration"`
}

// agentError is the error shape the same client reads.
type agentError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type handler struct {
	creds, token string
	now          func() time.Time
	logger       *slog.Logger
}

func newHandler(creds, token string, now func() time.Time, logger *slog.Logger) http.Handler {
	return &handler{creds: creds, token: token, now: now, logger: logger}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != path {
		h.fail(w, http.StatusNotFound, "NotFound", "no such path", "not_found")
		return
	}
	if r.Method != http.MethodGet {
		h.fail(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "use GET", "bad_method")
		return
	}
	want, err := readSmall(h.token)
	if err != nil || len(want) == 0 {
		h.fail(w, http.StatusInternalServerError, "TokenUnavailable", "the token file cannot be read", "no_token")
		return
	}
	got := r.Header.Get("Authorization")
	if subtle.ConstantTimeCompare([]byte(got), want) != 1 {
		h.fail(w, http.StatusUnauthorized, "AccessDenied", "wrong or missing token", "denied")
		return
	}
	c, err := h.load()
	if err != nil {
		h.fail(w, http.StatusServiceUnavailable, "CredentialsUnavailable", err.Error(), "unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(c)
	h.logger.Info("served credentials", "expires", c.Expiration)
}

// load reads the credentials file and checks that the credentials are
// temporary and not expired. Its errors carry no values from the file.
func (h *handler) load() (agentCredentials, error) {
	b, err := readSmall(h.creds)
	if err != nil {
		return agentCredentials{}, errors.New("the credentials file cannot be read")
	}
	var c stsCredentials
	if err := json.Unmarshal(b, &c); err != nil {
		return agentCredentials{}, errors.New("the credentials file is not the Credentials of aws sts assume-role")
	}
	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return agentCredentials{}, errors.New("the credentials have no access key")
	}
	if c.SessionToken == "" || c.Expiration == "" {
		return agentCredentials{}, errors.New("the credentials are not temporary (no session token or expiration)")
	}
	exp, err := time.Parse(time.RFC3339, c.Expiration)
	if err != nil {
		return agentCredentials{}, errors.New("the expiration is not an RFC 3339 time")
	}
	if !exp.After(h.now()) {
		return agentCredentials{}, errors.New("the credentials have expired; refresh them")
	}
	return agentCredentials{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, Token: c.SessionToken,
		Expiration: exp.UTC().Format(time.RFC3339)}, nil
}

func (h *handler) fail(w http.ResponseWriter, status int, code, message, outcome string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(agentError{Code: code, Message: message})
	h.logger.Warn("refused a credentials request", "outcome", outcome, "status", status)
}

// readSmall reads a file of at most maxFile bytes, without trailing
// whitespace (a Secret written by hand often ends with a newline).
func readSmall(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxFile {
		return nil, errors.New("file too large")
	}
	return []byte(strings.TrimRight(string(b), " \t\r\n")), nil
}
