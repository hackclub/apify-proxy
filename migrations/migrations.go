// Package migrations embeds the forward-only SQL migrations.
package migrations

import "embed"

// FS holds every NNNN_name.up.sql file. There are no down migrations: to undo
// a change, add a new migration.
//
//go:embed *.up.sql
var FS embed.FS
