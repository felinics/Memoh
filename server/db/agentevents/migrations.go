// Package agentevents embeds Goose SQL migrations and least-privilege role bootstrap SQL
// for the dedicated AgentSession dynamic events PostgreSQL 18 cluster.
package agentevents

import (
	"embed"
	"io/fs"
)

//go:embed migrations/*.sql
var embeddedMigrations embed.FS

// InitRolesSQL embeds the least-privilege PostgreSQL 18 role bootstrap SQL for the dedicated
// AgentSession events database.
//
//go:embed roles/init-roles.sql
var InitRolesSQL string

// FS exposes the embedded Goose SQL migrations for the dedicated AgentSession events database
// rooted at the migrations directory so db.MigrateUp and dbtest.MigrationFingerprint can read it directly.
var FS fs.FS = mustSub(embeddedMigrations, "migrations")

func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic("agentevents: sub embedded fs " + dir + ": " + err.Error())
	}
	return sub
}
