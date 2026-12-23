package ui

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/jackc/pgx/v5"
)

// tokensPath is the page the CLI sends users to from terraform login, with
// ?source=terraform-login (tf:internal/command/login.go:652-657).
const tokensPath = "/app/settings/tokens"

// tokenDays are the lifetimes offered for user tokens; 90 is the maximum
// and 30 the default.
var tokenDays = []int{7, 30, 60, 90}

const defaultTokenDays = 30

// maxDescription bounds a token's description (the table allows 256 bytes).
const maxDescription = 100

// maxActiveTokens bounds the unexpired, unrevoked tokens of a user, so
// that all of them always fit on the page and can be revoked.
const maxActiveTokens = 20

type tokenRow struct {
	ID, Description           string
	Created, Expires, LastUse string
	Status                    string // Active / Expired / Revoked
}

// tokensPage is what the token page template sees.
type tokensPage struct {
	Tokens       []tokenRow
	Days         []int
	DefaultDays  int
	NewToken     string // shown once, right after creation
	FromCLI      bool   // opened from terraform login
	ErrorMessage string
}

func formatTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

// renderTokens shows the user's tokens: every active one (at most
// maxActiveTokens), then the newest inactive ones, 100 in all.
func (h *handler) renderTokens(w http.ResponseWriter, r *http.Request, status int, tp tokensPage) {
	s := sessionFrom(r)
	rows, err := h.db.Query(r.Context(), `SELECT id, description, created_at, expires_at, last_used_at, revoked_at, expires_at <= now()
FROM api_tokens WHERE owner_kind = 'user' AND owner_id = $1
ORDER BY (revoked_at IS NULL AND expires_at > now()) DESC, created_at DESC LIMIT 100`, s.userID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var t tokenRow
		var created, expires time.Time
		var lastUsed, revoked *time.Time
		var expired bool
		if err := rows.Scan(&t.ID, &t.Description, &created, &expires, &lastUsed, &revoked, &expired); err != nil {
			h.internalError(w, r, err)
			return
		}
		t.Created, t.Expires, t.LastUse = formatTime(created), formatTime(expires), "Never"
		if lastUsed != nil {
			t.LastUse = formatTime(*lastUsed)
		}
		switch {
		case revoked != nil:
			t.Status = "Revoked"
		case expired:
			t.Status = "Expired"
		default:
			t.Status = "Active"
		}
		tp.Tokens = append(tp.Tokens, t)
	}
	if err := rows.Err(); err != nil {
		h.internalError(w, r, err)
		return
	}
	tp.Days, tp.DefaultDays = tokenDays, defaultTokenDays
	exp, err := h.expiring(r)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	h.render(w, r, status, "tokens", pageData{Login: s.login, CSRFToken: s.csrfToken(), Maintenance: h.inMaintenance(r), Tokens: &tp, Expiring: exp})
}

func (h *handler) tokens(w http.ResponseWriter, r *http.Request) {
	h.renderTokens(w, r, http.StatusOK, tokensPage{FromCLI: r.URL.Query().Get("source") == "terraform-login"})
}

// createToken issues a user token and shows it once. The response is the
// page itself rather than a redirect, so the token is never put in a URL
// or kept anywhere else.
func (h *handler) createToken(w http.ResponseWriter, r *http.Request) {
	s := sessionFrom(r)
	desc := strings.TrimSpace(r.PostFormValue("description"))
	days, err := strconv.Atoi(r.PostFormValue("days"))
	fromCLI := r.PostFormValue("source") == "terraform-login"
	valid := false
	for _, d := range tokenDays {
		valid = valid || (err == nil && d == days)
	}
	if !valid || utf8.RuneCountInString(desc) > maxDescription || !utf8.ValidString(desc) || strings.ContainsAny(desc, "\x00\r\n") {
		h.renderTokens(w, r, http.StatusBadRequest, tokensPage{FromCLI: fromCLI, ErrorMessage: "Check your input: the description takes up to 100 characters, and the expiry must be one from the list."})
		return
	}
	ctx := r.Context()
	var token string
	full := false
	err = pgx.BeginFunc(ctx, h.db, func(tx pgx.Tx) error {
		// Lock the user's row so that concurrent requests cannot pass the
		// count together.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, s.userID); err != nil {
			return err
		}
		var active int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM api_tokens
WHERE owner_kind = 'user' AND owner_id = $1 AND revoked_at IS NULL AND expires_at > now()`, s.userID).Scan(&active); err != nil {
			return err
		}
		if active >= maxActiveTokens {
			full = true
			return nil
		}
		var err error
		token, _, _, err = auth.IssueToken(ctx, tx, auth.User, s.userID, s.userID, desc, time.Duration(days)*24*time.Hour)
		return err
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if full {
		h.renderTokens(w, r, http.StatusConflict, tokensPage{FromCLI: fromCLI,
			ErrorMessage: fmt.Sprintf("You can have at most %d active tokens. Revoke a token you no longer use, then create a new one.", maxActiveTokens)})
		return
	}
	h.renderTokens(w, r, http.StatusOK, tokensPage{NewToken: token, FromCLI: fromCLI})
}

// revokeAllTokens revokes every token of the user, for example after a
// session may have been taken over, and records each.
func (h *handler) revokeAllTokens(w http.ResponseWriter, r *http.Request) {
	s := sessionFrom(r)
	ctx := r.Context()
	err := pgx.BeginFunc(ctx, h.db, func(tx pgx.Tx) error {
		_, err := auth.RevokeOwnerTokens(ctx, tx, auth.User, s.userID, s.userID, map[string]any{"all": true})
		return err
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	http.Redirect(w, r, tokensPath, http.StatusSeeOther)
}

// revokeToken revokes one of the user's own tokens and records it.
func (h *handler) revokeToken(w http.ResponseWriter, r *http.Request) {
	s := sessionFrom(r)
	ctx := r.Context()
	tokenID := r.PostFormValue("token_id")
	err := pgx.BeginFunc(ctx, h.db, func(tx pgx.Tx) error {
		return auth.RevokeToken(ctx, tx, tokenID, s.userID, s.userID, nil)
	})
	if errors.Is(err, auth.ErrNoSuchToken) {
		// Not the user's, already revoked, or missing: the same answer.
		h.renderTokens(w, r, http.StatusNotFound, tokensPage{ErrorMessage: "That token was not found."})
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	http.Redirect(w, r, tokensPath, http.StatusSeeOther)
}

// safeNext returns next when it is a path inside the UI, so that the
// return after sign-in cannot lead to another site; otherwise /app/.
func safeNext(next string) string {
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" ||
		!strings.HasPrefix(u.Path, "/app/") || strings.Contains(next, "//") || strings.Contains(next, `\`) ||
		strings.HasPrefix(u.Path, "/app/login") || len(next) > 512 || !cleanPath(u.Path) {
		return "/app/"
	}
	return u.RequestURI()
}

// cleanPath tells whether p has no "." or ".." segments (also when
// percent-encoded, as url.Parse decodes them), which a browser would
// resolve to a path outside /app/.
func cleanPath(p string) bool {
	c := path.Clean(p)
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	return c == p
}

// expiringWithin is how soon a token's expiry is told on the home and
// token pages.
const expiringWithin = 7 * 24 * time.Hour

// expiringTokens tells a user of their own active tokens that expire
// within expiringWithin: how many, and when the first one does. Team
// tokens are not included.
type expiringTokens struct {
	Count   int
	Soonest string
}

// expiring finds the user's expiring tokens; nil when there are none.
func (h *handler) expiring(r *http.Request) (*expiringTokens, error) {
	var n int
	var soonest *time.Time
	err := h.db.QueryRow(r.Context(), `SELECT count(*), min(expires_at) FROM api_tokens
WHERE owner_kind = 'user' AND owner_id = $1 AND revoked_at IS NULL
  AND expires_at > now() AND expires_at <= now() + $2::interval`,
		sessionFrom(r).userID, fmt.Sprintf("%d seconds", int(expiringWithin/time.Second))).Scan(&n, &soonest)
	if err != nil || n == 0 {
		return nil, err
	}
	return &expiringTokens{Count: n, Soonest: formatTime(*soonest)}, nil
}
