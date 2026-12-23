package ui

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/jackc/pgx/v5"
)

// GitHubLogin signs users in with the GitHub App's user authorization.
type GitHubLogin struct {
	OAuth *githubapp.OAuth
	// App checks memberships with an installation token.
	App *githubapp.App
	// AllowedOrgs are the GitHub organizations whose members may sign in,
	// by login and numeric ID.
	AllowedOrgs []githubapp.Org
}

// oauthCookie keeps the state, the PKCE verifier and the page to return
// to between the redirect to GitHub and the callback, for at most 10
// minutes.
const oauthCookie = "__Host-sc_oauth"

const callbackPath = "/app/login/callback"

// startLogin sends the browser to GitHub with a new state and PKCE
// challenge. It is a POST, so the origin check of secure applies.
func (h *handler) startLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	next := base64.RawURLEncoding.EncodeToString([]byte(safeNext(r.PostFormValue("next"))))
	state := base64.RawURLEncoding.EncodeToString(random32())
	verifier := base64.RawURLEncoding.EncodeToString(random32()) // 43 characters (RFC 7636)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	http.SetCookie(w, &http.Cookie{
		Name: oauthCookie, Value: state + "." + verifier + "." + next, Path: "/", MaxAge: 600,
		Secure: true, HttpOnly: true,
		// The callback is a top-level navigation from github.com, which
		// Lax allows.
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, h.github.OAuth.AuthorizeURL(h.origin+callbackPath, state, challenge), http.StatusSeeOther)
}

// loginFailed shows a failure without the details, which are logged.
func (h *handler) loginFailed(w http.ResponseWriter, r *http.Request, status int, msg string, err error) {
	if err != nil {
		slog.WarnContext(r.Context(), "ui: login failed", "err", err)
	}
	h.render(w, r, status, "error", pageData{Message: msg})
}

// callback completes the sign-in: it checks the state, exchanges the code,
// identifies the user, checks that they belong to an allowed organization,
// records them, synchronizes their teams and starts a session. The GitHub
// token is used for identification only and is not stored.
func (h *handler) callback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c, err := r.Cookie(oauthCookie)
	http.SetCookie(w, &http.Cookie{Name: oauthCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	const retry = "Sign-in failed. Please try again."
	if err != nil {
		h.loginFailed(w, r, http.StatusBadRequest, retry, errors.New("no OAuth cookie"))
		return
	}
	parts := strings.Split(c.Value, ".")
	ok := len(parts) == 3
	var state, verifier, next string
	if ok {
		state, verifier = parts[0], parts[1]
		b, err := base64.RawURLEncoding.DecodeString(parts[2])
		ok = err == nil
		next = safeNext(string(b))
	}
	q := r.URL.Query()
	if !ok || state == "" || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
		h.loginFailed(w, r, http.StatusBadRequest, retry, errors.New("state mismatch"))
		return
	}
	code := q.Get("code")
	if code == "" {
		// The user declined, or GitHub reported an error.
		h.loginFailed(w, r, http.StatusBadRequest, retry, errors.New("no code in the callback"))
		return
	}

	token, err := h.github.OAuth.Exchange(ctx, code, verifier, h.origin+callbackPath)
	if err != nil {
		h.loginFailed(w, r, http.StatusBadGateway, retry, err)
		return
	}
	user, err := h.github.OAuth.User(ctx, token)
	if err != nil {
		h.loginFailed(w, r, http.StatusBadGateway, retry, err)
		return
	}

	allowed, err := h.allowedMember(ctx, user.Login)
	if err != nil {
		h.loginFailed(w, r, http.StatusBadGateway, retry, err)
		return
	}
	githubPrincipal := "github:" + strconv.FormatInt(user.ID, 10)
	if !allowed {
		// Someone who has left the allowed organizations keeps no access:
		// if they were a user here, their tokens and sessions end now.
		// The user row stays, so that a
		// return to the organization restores sign-in.
		err := pgx.BeginFunc(ctx, h.db, func(tx pgx.Tx) error {
			if err := audit.Record(ctx, tx, audit.Entry{PrincipalID: githubPrincipal, Action: "session.login", TargetType: "github_user",
				TargetID: strconv.FormatInt(user.ID, 10), Outcome: audit.Denied, Details: map[string]any{"reason": "not_in_allowed_organization"}}); err != nil {
				return err
			}
			var userID string
			err := tx.QueryRow(ctx, `SELECT id FROM users WHERE github_id = $1`, user.ID).Scan(&userID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			} else if err != nil {
				return err
			}
			reason := map[string]any{"reason": "left_allowed_organization"}
			if _, err := auth.RevokeOwnerTokens(ctx, tx, auth.User, userID, audit.System, reason); err != nil {
				return err
			}
			_, err = auth.EndSessions(ctx, tx, userID, audit.System, reason)
			return err
		})
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		h.loginFailed(w, r, http.StatusForbidden, "This account cannot sign in.", nil)
		return
	}
	teams, err := h.teamMemberships(ctx, user.Login)
	if err != nil {
		h.loginFailed(w, r, http.StatusBadGateway, retry, err)
		return
	}

	var cookie *http.Cookie
	disabled := false
	err = pgx.BeginFunc(ctx, h.db, func(tx pgx.Tx) error {
		var userID string
		err := tx.QueryRow(ctx, `INSERT INTO users (id, github_id, github_login, last_login_at) VALUES ($1, $2, $3, now())
ON CONFLICT (github_id) DO UPDATE SET github_login = EXCLUDED.github_login, last_login_at = now()
RETURNING id, is_disabled`, id.New("user"), user.ID, user.Login).Scan(&userID, &disabled)
		if err != nil || disabled {
			return err
		}
		changes, err := syncTeams(ctx, tx, userID, teams)
		if err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Entry{PrincipalID: userID, Action: "session.login", TargetType: "user", TargetID: userID,
			Outcome: audit.Success, Details: map[string]any{"github_id": user.ID, "teams_added": changes.added, "teams_removed": changes.removed}}); err != nil {
			return err
		}
		cookie, err = NewSession(ctx, tx, userID)
		return err
	})
	if err != nil {
		h.internalError(w, r, fmt.Errorf("login: %w", err))
		return
	}
	if disabled {
		h.loginFailed(w, r, http.StatusForbidden, "This account is disabled.", nil)
		return
	}
	http.SetCookie(w, cookie)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// allowedMember tells whether the user belongs to one of the allowed
// organizations. An error from GitHub fails the login rather than letting
// the user in (githubapp.IsOrgMember).
func (h *handler) allowedMember(ctx context.Context, login string) (bool, error) {
	for _, org := range h.github.AllowedOrgs {
		member, err := h.github.App.IsOrgMember(ctx, org, login)
		if err != nil {
			return false, err
		}
		if member {
			return true, nil
		}
	}
	return false, nil
}

// teamMemberships checks every statecairn team linked to a GitHub team of
// an allowed organization, and returns whether the user is an active
// member of each (team ID -> member). Teams are matched by the numeric
// IDs recorded by link-team; a team with only a slug is not synchronized.
func (h *handler) teamMemberships(ctx context.Context, login string) (map[string]bool, error) {
	orgs := make(map[int64]githubapp.Org, len(h.github.AllowedOrgs))
	ids := make([]int64, 0, len(h.github.AllowedOrgs))
	for _, o := range h.github.AllowedOrgs {
		orgs[o.ID] = o
		ids = append(ids, o.ID)
	}
	rows, err := h.db.Query(ctx, `SELECT id, github_org_id, github_team_id FROM teams
WHERE github_org_id = ANY($1) AND github_team_id IS NOT NULL`, ids)
	if err != nil {
		return nil, err
	}
	type link struct {
		id            string
		orgID, teamID int64
	}
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.id, &l.orgID, &l.teamID); err != nil {
			rows.Close()
			return nil, err
		}
		links = append(links, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(links))
	for _, l := range links {
		member, err := h.github.App.IsActiveTeamMember(ctx, orgs[l.orgID], l.teamID, login)
		if err != nil {
			return nil, err
		}
		out[l.id] = member
	}
	return out, nil
}

type teamChanges struct{ added, removed []string }

// syncTeams makes the user's memberships of the linked teams match GitHub,
// and records each change in the audit log. Teams not
// linked to GitHub are left alone.
func syncTeams(ctx context.Context, tx pgx.Tx, userID string, teams map[string]bool) (teamChanges, error) {
	var ch teamChanges
	ids := make([]string, 0, len(teams))
	for teamID := range teams {
		ids = append(ids, teamID)
	}
	sort.Strings(ids)
	for _, teamID := range ids {
		var orgID, action string
		var err error
		if teams[teamID] {
			action = "team.add_member"
			err = tx.QueryRow(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)
ON CONFLICT (team_id, user_id) DO NOTHING
RETURNING (SELECT organization_id FROM teams WHERE id = $1)`, teamID, userID).Scan(&orgID)
			if errors.Is(err, pgx.ErrNoRows) {
				// Already a member: only note when it was confirmed.
				_, err = tx.Exec(ctx, `UPDATE team_members SET synced_at = now() WHERE team_id = $1 AND user_id = $2`, teamID, userID)
				if err != nil {
					return ch, err
				}
				continue
			}
		} else {
			action = "team.remove_member"
			err = tx.QueryRow(ctx, `DELETE FROM team_members WHERE team_id = $1 AND user_id = $2
RETURNING (SELECT organization_id FROM teams WHERE id = $1)`, teamID, userID).Scan(&orgID)
			if errors.Is(err, pgx.ErrNoRows) {
				continue // was not a member
			}
		}
		if err != nil {
			return ch, err
		}
		if teams[teamID] {
			ch.added = append(ch.added, teamID)
		} else {
			ch.removed = append(ch.removed, teamID)
		}
		if err := audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: action,
			TargetType: "team", TargetID: teamID, Outcome: audit.Success, Details: map[string]any{"user_id": userID, "source": "github_sync"}}); err != nil {
			return ch, err
		}
	}
	return ch, nil
}

// StaleTeamLinks returns the teams that name a GitHub team but are not
// synchronized at sign-in: linked by slug only, or to an organization that
// is not allowed. Their memberships are no longer kept in step with GitHub,
// so the server warns about them at startup.
func StaleTeamLinks(ctx context.Context, q db.Querier, allowed []githubapp.Org) ([]string, error) {
	ids := make([]int64, 0, len(allowed))
	for _, o := range allowed {
		ids = append(ids, o.ID)
	}
	rows, err := q.Query(ctx, `SELECT id FROM teams
WHERE (github_org IS NOT NULL OR github_team_slug IS NOT NULL)
  AND (github_team_id IS NULL OR NOT (github_org_id = ANY($1)))
ORDER BY id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
