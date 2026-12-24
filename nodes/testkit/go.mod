module github.com/PixlHead/patchbay/nodes/testkit

go 1.27.0

require github.com/PixlHead/patchbay/sdk v0.0.0

// The modules of this repository are never published on their own.
replace github.com/PixlHead/patchbay/sdk => ../../sdk
