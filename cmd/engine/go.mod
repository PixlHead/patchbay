module github.com/PixlHead/patchbay/cmd/engine

go 1.27.0

require (
	github.com/PixlHead/patchbay/core v0.0.0
	github.com/PixlHead/patchbay/nodes/discord v0.0.0
	github.com/PixlHead/patchbay/nodes/ssh v0.0.0
	github.com/PixlHead/patchbay/nodes/testkit v0.0.0
	github.com/PixlHead/patchbay/sdk v0.0.0
	github.com/PixlHead/patchbay/spec v0.0.0
	github.com/jackc/pgx/v5 v5.13.0
)

require (
	github.com/expr-lang/expr v1.18.2 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

// The modules of this repository are never published on their own.
replace (
	github.com/PixlHead/patchbay/core => ../../core
	github.com/PixlHead/patchbay/nodes/discord => ../../nodes/discord
	github.com/PixlHead/patchbay/nodes/ssh => ../../nodes/ssh
	github.com/PixlHead/patchbay/nodes/testkit => ../../nodes/testkit
	github.com/PixlHead/patchbay/sdk => ../../sdk
	github.com/PixlHead/patchbay/spec => ../../spec
)
