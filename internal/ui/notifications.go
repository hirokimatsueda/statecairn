package ui

import (
	"errors"
	"net/http"
	"net/url"
	"slices"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/notify"
	"github.com/jackc/pgx/v5"
)

// The project's notification subscriptions, on the workspace list when a
// project is chosen. The organization's owners add
// and remove subscriptions; the project's administrators may change which
// events one sends. A workspace's own subscriptions are not shown.

// subscriptionView is a subscription of the chosen project.
type subscriptionView struct {
	Destination string
	Events      []eventChoice
}

// eventChoice is an event of the form, checked when the subscription
// names it.
type eventChoice struct {
	Name    string
	Checked bool
}

// notificationsView is the chosen project's subscriptions.
type notificationsView struct {
	Subscriptions []subscriptionView
	Editable      bool // the user administers the project
	Paused        bool // maintenance mode
}

// notificationsOf reads the subscriptions of the project named name; nil
// when it has none.
func (h *handler) notificationsOf(r *http.Request, orgID, name string) (*notificationsView, error) {
	ctx := r.Context()
	var prjID string
	err := h.db.QueryRow(ctx, `SELECT id FROM projects WHERE organization_id = $1 AND name = $2`, orgID, name).Scan(&prjID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	rows, err := h.db.Query(ctx, `SELECT destination, events FROM notification_subscriptions WHERE project_id = $1 ORDER BY destination`, prjID)
	if err != nil {
		return nil, err
	}
	subs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (subscriptionView, error) {
		var s subscriptionView
		var events []string
		if err := row.Scan(&s.Destination, &events); err != nil {
			return s, err
		}
		for _, e := range notify.Events {
			s.Events = append(s.Events, eventChoice{Name: e, Checked: slices.Contains(events, e)})
		}
		return s, nil
	})
	if err != nil || len(subs) == 0 {
		return nil, err
	}
	role, _, err := auth.ProjectRole(ctx, h.db, h.principal(r), prjID)
	if err != nil {
		return nil, err
	}
	return &notificationsView{Subscriptions: subs, Editable: auth.Allows(role, auth.AdminProject), Paused: h.inMaintenance(r)}, nil
}

// setNotificationEvents serves POST
// /app/orgs/{org}/projects/{project}/notifications/{destination}: the
// project's administrators set the events of a subscription that the
// owners made. It neither adds nor removes subscriptions.
func (h *handler) setNotificationEvents(w http.ResponseWriter, r *http.Request) {
	if h.refusedInMaintenance(w, r) {
		return
	}
	ctx := r.Context()
	org, project, dest := r.PathValue("org"), r.PathValue("project"), r.PathValue("destination")
	var orgID, prjID string
	err := h.db.QueryRow(ctx, `SELECT o.id, p.id FROM organizations o JOIN projects p ON p.organization_id = o.id
WHERE o.name = $1 AND p.name = $2`, org, project).Scan(&orgID, &prjID)
	if err == nil {
		err = auth.Authorize(ctx, h.db, h.principal(r), auth.ReadOrganization, orgID)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	// A refusal is audited by AuthorizeRole.
	if _, err := auth.AuthorizeRole(ctx, h.db, h.principal(r), auth.AdminProject, prjID); errors.Is(err, jsonapi.ErrNotFound) {
		h.render(w, r, http.StatusForbidden, "error", pageData{Message: "Only the administrators of the project may change its notifications."})
		return
	} else if err != nil {
		h.internalError(w, r, err)
		return
	}
	if err := r.ParseForm(); err != nil {
		h.render(w, r, http.StatusBadRequest, "error", pageData{Message: "The form could not be read."})
		return
	}
	// In the order of notify.Events, so that a set is stored the same way
	// as by set-notification.
	var events []string
	for _, e := range notify.Events {
		if slices.Contains(r.PostForm["events"], e) {
			events = append(events, e)
		}
	}
	for _, e := range r.PostForm["events"] {
		if !notify.ValidEvent(e) {
			h.render(w, r, http.StatusUnprocessableEntity, "error", pageData{Message: "Choose events from the list."})
			return
		}
	}
	if len(events) == 0 {
		h.render(w, r, http.StatusUnprocessableEntity, "error", pageData{Message: "Choose at least one event. To stop the notifications, ask the organization's owners to remove the subscription."})
		return
	}
	userID := sessionFrom(r).userID
	found := true
	err = pgx.BeginFunc(ctx, h.db, func(tx pgx.Tx) error {
		var subID string
		var old []string
		err := tx.QueryRow(ctx, `SELECT id, events FROM notification_subscriptions WHERE project_id = $1 AND destination = $2 FOR UPDATE`,
			prjID, dest).Scan(&subID, &old)
		if errors.Is(err, pgx.ErrNoRows) {
			found = false
			return nil
		} else if err != nil || slices.Equal(old, events) {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE notification_subscriptions SET events = $2 WHERE id = $1`, subID, events); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: userID, Action: "notification.subscription_set",
			TargetType: "notification_subscription", TargetID: subID, Outcome: audit.Success,
			Details: map[string]any{"target_type": "project", "target_id": prjID, "destination": dest, "events": events, "from": old, "source": "ui"}})
	})
	switch {
	case err != nil:
		h.internalError(w, r, err)
	case !found:
		h.notFound(w, r)
	default:
		http.Redirect(w, r, "/app/orgs/"+url.PathEscape(org)+"/workspaces?project="+url.QueryEscape(project)+"#notifications", http.StatusSeeOther)
	}
}
