// Package spec embeds the contract files, so that the engine and its tests read
// the same schemas, examples and SQL that the owner reviews.
package spec

import "embed"

// FS holds the contract files at the paths they have under spec/, such as
// "db/001_init.sql".
//
//go:embed schema/*.json examples/*.json db/*.sql
var FS embed.FS
