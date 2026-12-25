module github.com/PixlHead/patchbay/nodes/ssh

go 1.27.0

require (
	github.com/PixlHead/patchbay/sdk v0.0.0
	golang.org/x/crypto v0.62.0
)

require golang.org/x/sys v0.51.0 // indirect

// The modules of this repository are never published on their own.
replace github.com/PixlHead/patchbay/sdk => ../../sdk
