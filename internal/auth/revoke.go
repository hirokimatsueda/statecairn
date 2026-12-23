package auth

import (
	"context"
	"errors"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// ErrNoSuchToken is returned by RevokeToken when no unrevoked token matches.
var ErrNoSuchToken = errors.New("no such unrevoked token")

// tokenOrg is the organization of a team token's team; user tokens have
// none.
const tokenOrg = `(SELECT organization_id FROM teams WHERE api_tokens.owner_kind = 'team' AND teams.id = api_tokens.owner_id)`

// RevokeToken revokes the unrevoked token tokenID and records it as done by
// principalID. With ownerID set, only a token of that owner matches, so a
// user can revoke only their own. It returns ErrNoSuchToken when nothing
// matched: missing, already revoked, or someone else's.
func RevokeToken(ctx context.Context, q db.Querier, tokenID, ownerID, principalID string, details map[string]any) error {
	var orgID *string
	err := q.QueryRow(ctx, `UPDATE api_tokens SET revoked_at = now()
WHERE id = $1 AND ($2 = '' OR owner_id = $2) AND revoked_at IS NULL
RETURNING `+tokenOrg, tokenID, ownerID).Scan(&orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoSuchToken
	} else if err != nil {
		return err
	}
	return recordRevocation(ctx, q, orgID, tokenID, principalID, details)
}

// RevokeOwnerTokens revokes every unrevoked token of the user or team and
// records each. It returns the IDs of the revoked tokens.
func RevokeOwnerTokens(ctx context.Context, q db.Querier, kind Kind, ownerID, principalID string, details map[string]any) ([]string, error) {
	return revokeWhere(ctx, q, `owner_kind = $1 AND owner_id = $2`, []any{string(kind), ownerID}, principalID, details)
}

// RevokeAllTokens revokes every unrevoked token, of users and teams alike,
// and records each (incident-response.md §4.1). It returns the IDs of the
// revoked tokens.
func RevokeAllTokens(ctx context.Context, q db.Querier, principalID string, details map[string]any) ([]string, error) {
	return revokeWhere(ctx, q, `true`, nil, principalID, details)
}

// revokeWhere revokes the unrevoked tokens that match cond, a fixed SQL
// condition on api_tokens with args as its parameters, and records each.
func revokeWhere(ctx context.Context, q db.Querier, cond string, args []any, principalID string, details map[string]any) ([]string, error) {
	rows, err := q.Query(ctx, `UPDATE api_tokens SET revoked_at = now()
WHERE `+cond+` AND revoked_at IS NULL
RETURNING id, `+tokenOrg, args...)
	if err != nil {
		return nil, err
	}
	type revoked struct {
		id    string
		orgID *string
	}
	var all []revoked
	for rows.Next() {
		var r revoked
		if err := rows.Scan(&r.id, &r.orgID); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(all))
	for _, r := range all {
		if err := recordRevocation(ctx, q, r.orgID, r.id, principalID, details); err != nil {
			return nil, err
		}
		ids = append(ids, r.id)
	}
	return ids, nil
}

func recordRevocation(ctx context.Context, q db.Querier, orgID *string, tokenID, principalID string, details map[string]any) error {
	e := audit.Entry{PrincipalID: principalID, Action: "api_token.revoke", TargetType: "api_token", TargetID: tokenID, Outcome: audit.Success, Details: details}
	if orgID != nil {
		e.OrganizationID = *orgID
	}
	return audit.Record(ctx, q, e)
}

// EndSessions deletes every UI session of the user and records it. It
// returns how many there were.
func EndSessions(ctx context.Context, q db.Querier, userID, principalID string, details map[string]any) (int, error) {
	tag, err := q.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID)
	if err != nil {
		return 0, err
	}
	n := int(tag.RowsAffected())
	d := map[string]any{"sessions": n}
	for k, v := range details {
		d[k] = v
	}
	return n, audit.Record(ctx, q, audit.Entry{PrincipalID: principalID, Action: "session.end_all", TargetType: "user", TargetID: userID, Outcome: audit.Success, Details: d})
}

// EndAllSessions ends the UI sessions of every user, recorded per user as
// EndSessions does. It returns how many sessions there were.
func EndAllSessions(ctx context.Context, q db.Querier, principalID string, details map[string]any) (int, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT user_id FROM sessions ORDER BY user_id`)
	if err != nil {
		return 0, err
	}
	users, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	total := 0
	for _, u := range users {
		n, err := EndSessions(ctx, q, u, principalID, details)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// TokenInfo describes a token for operators. It never holds the token.
type TokenInfo struct {
	ID, OwnerKind, OwnerID, Description, CreatedBy string
	CreatedAt, ExpiresAt                           time.Time
	LastUsedAt, RevokedAt                          *time.Time
}

// Active tells whether the token can still be used.
func (t TokenInfo) Active(now time.Time) bool { return t.RevokedAt == nil && t.ExpiresAt.After(now) }

// ListTokens returns tokens, newest first: all of them, or those of ownerID
// when it is set. Inactive tokens are included only when inactive is true.
func ListTokens(ctx context.Context, q db.Querier, ownerID string, inactive bool) ([]TokenInfo, error) {
	rows, err := q.Query(ctx, `SELECT id, owner_kind, owner_id, description, created_by, created_at, expires_at, last_used_at, revoked_at
FROM api_tokens
WHERE ($1 = '' OR owner_id = $1) AND ($2 OR (revoked_at IS NULL AND expires_at > now()))
ORDER BY created_at DESC, id`, ownerID, inactive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TokenInfo
	for rows.Next() {
		var t TokenInfo
		if err := rows.Scan(&t.ID, &t.OwnerKind, &t.OwnerID, &t.Description, &t.CreatedBy, &t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
