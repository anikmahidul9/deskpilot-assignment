// Package migrations embeds the SQL migration files so the API binary can apply
// them on startup without relying on a working directory, while still allowing
// the goose CLI to run them directly from the migrations/ folder.
package migrations

import "embed"

// FS contains the goose SQL files.
//
//go:embed *.sql
var FS embed.FS
