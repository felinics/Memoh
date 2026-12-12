// Package migrations embeds unified flat Goose SQL migrations for the primary OLTP database.
package migrations

import "embed"

// FS embeds flat primary OLTP SQL migrations.
//
//go:embed *.sql
var FS embed.FS
