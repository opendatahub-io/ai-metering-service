// Package migrations provides the embedded PostgreSQL schema migrations the
// Metering Service applies at startup (see internal/store/postgres).
package migrations

import "embed"

// FS holds the numbered migration files, applied in order by golang-migrate.
//
//go:embed *.sql
var FS embed.FS
