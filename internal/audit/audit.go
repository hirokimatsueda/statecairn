// Package audit appends entries to the audit log.
// The application's database role may
// only insert and select, so entries cannot be changed afterwards.
package audit

import (
	"context"
	"encoding/json"
	"net/netip"

	"github.com/hirokimatsueda/statecairn/internal/db"
)

// Outcome is the result of the recorded operation.
type Outcome string

// Outcomes allowed by the audit_log table.
const (
	Success Outcome = "success"
	Denied  Outcome = "denied"
	Error   Outcome = "error"
)

// System is the principal of operations not made by a user or team, such
// as the bootstrap command.
const System = "system"

// Entry is one audit log entry.
type Entry struct {
	OrganizationID string // empty when the operation has no organization
	PrincipalID    string
	Action         string // for example "workspace.lock"
	TargetType     string
	TargetID       string
	Outcome        Outcome
	// Details may hold IDs, key names, attribute names and counts only:
	// never values, state contents or tokens.
	Details map[string]any
}

type sourceKey struct{}

type source struct {
	requestID string
	ip        string
}

// WithSource returns a context whose entries record the request ID and
// the client's IP address. Either may be empty.
func WithSource(ctx context.Context, requestID, ip string) context.Context {
	return context.WithValue(ctx, sourceKey{}, source{requestID, ip})
}

// ClientIP returns the client address set by WithSource, or "".
func ClientIP(ctx context.Context) string {
	src, _ := ctx.Value(sourceKey{}).(source)
	return src.ip
}

// Record appends e to the audit log.
func Record(ctx context.Context, q db.Querier, e Entry) error {
	details := []byte("{}")
	if len(e.Details) > 0 {
		var err error
		if details, err = json.Marshal(e.Details); err != nil {
			return err
		}
	}
	src, _ := ctx.Value(sourceKey{}).(source)
	_, err := q.Exec(ctx, `INSERT INTO audit_log
  (organization_id, principal_id, action, target_type, target_id, outcome, request_id, source_ip, details)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		nullable(e.OrganizationID), e.PrincipalID, e.Action, e.TargetType, e.TargetID,
		string(e.Outcome), nullable(src.requestID), ipOrNull(src.ip), details)
	return err
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ipOrNull drops values that are not IP addresses rather than failing the
// operation being recorded.
func ipOrNull(s string) *string {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return nil
	}
	v := a.Unmap().String()
	return &v
}
