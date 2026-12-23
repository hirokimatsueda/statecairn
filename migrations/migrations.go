// Package migrations embeds the SQL migrations applied by internal/db/migrate.
package migrations

import "embed"

// FS holds the migration files, NNNN_description.sql.
//
//go:embed *.sql
var FS embed.FS
