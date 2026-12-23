package api

import (
	"errors"
	"net/http"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/jackc/pgx/v5"
)

// errTeamLogin is returned by account/details for a team token. The CLI
// shows the detail when terraform login fails (tf:internal/command/login.go:714-721).
var errTeamLogin = &jsonapi.Error{
	Status: http.StatusForbidden,
	Title:  "forbidden",
	Detail: "team tokens cannot be used for terraform login; write a team token to the CLI configuration instead",
}

type userAttrs struct {
	Username string `json:"username"`
}

// accountDetails serves D-3. The CLI calls it at the end of terraform
// login and shows the username. Only user tokens may log in.
func (s *server) accountDetails(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if p.Kind != auth.User {
		fail(w, r, errTeamLogin)
		return
	}
	var login string
	err := s.db.QueryRow(r.Context(), `SELECT github_login FROM users WHERE id = $1`, p.ID).Scan(&login)
	if errors.Is(err, pgx.ErrNoRows) {
		// Authenticate checks that the owner exists; it may have been
		// deleted since.
		fail(w, r, auth.ErrUnauthenticated)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, http.StatusOK, jsonapi.Resource{Type: "users", ID: p.ID, Attributes: userAttrs{Username: login}}, nil)
}

type organizationAttrs struct {
	Name string `json:"name"`
	// The CLI warns about token lifetimes when an organization enforces a
	// maximum; statecairn has its own limits and does not
	// claim this setting.
	MaxTTLEnabled bool `json:"max-ttl-enabled"`
}

// listOrganizations serves D-5: the organizations where the caller belongs
// to a team. Organizations are identified by name in the API.
func (s *server) listOrganizations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	page, err := jsonapi.ParsePage(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	p := principal(r)
	const mine = `SELECT DISTINCT o.name FROM organizations o
JOIN teams t ON t.organization_id = o.id
WHERE ($1 = 'team' AND t.id = $2)
   OR ($1 = 'user' AND t.id IN (SELECT team_id FROM team_members WHERE user_id = $2))`
	var total int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM (`+mine+`) m`, string(p.Kind), p.ID).Scan(&total); err != nil {
		fail(w, r, err)
		return
	}
	rows, err := s.db.Query(ctx, mine+` ORDER BY o.name LIMIT $3 OFFSET $4`, string(p.Kind), p.ID, page.Size, page.Offset())
	if err != nil {
		fail(w, r, err)
		return
	}
	defer rows.Close()
	var items []jsonapi.Resource
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			fail(w, r, err)
			return
		}
		items = append(items, jsonapi.Resource{Type: "organizations", ID: name, Attributes: organizationAttrs{Name: name}})
	}
	if err := rows.Err(); err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteCollection(w, http.StatusOK, items, page, total, nil)
}
