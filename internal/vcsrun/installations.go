package vcsrun

import (
	"context"
	"errors"
	"fmt"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/jackc/pgx/v5"
)

// InstallationApps is the lookup of githubapp.Registry: the App that an
// installation recorded in github_installations belongs to, "" for the
// main App. An installation
// that is not recorded fails: every installation a run names came from a
// link, which records it.
func InstallationApps(q db.Querier) githubapp.InstallationApp {
	return func(ctx context.Context, installation int64) (string, error) {
		var app *string
		err := q.QueryRow(ctx, `SELECT app FROM github_installations WHERE installation_id = $1`, installation).Scan(&app)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("installation %d is not recorded", installation)
		} else if err != nil {
			return "", err
		}
		if app == nil {
			return "", nil
		}
		return *app, nil
	}
}
