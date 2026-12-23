// Package compattest runs the real terraform binary against an in-process
// statecairn API server and checks both the CLI result and the sequence of
// HTTP requests the server received.
//
// The tests need the build tag "compat" and run only on Linux, because the
// server's test CA is passed to terraform through SSL_CERT_FILE:
//
//	go test -tags compat ./internal/compattest/
//
// Pass -update to rewrite the golden files under testdata/.
package compattest
