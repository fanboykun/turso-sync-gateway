// A separate module, so that the Turso SDK and its native libraries are not
// dependencies of the gateway.
module github.com/fanboykun/turso-sync-gateway/e2e

go 1.27.5

require turso.tech/database/tursogo v0.9.0-pre.9

require (
	github.com/ebitengine/purego v0.9.1 // indirect
	github.com/tursodatabase/turso-go-platform-libs v0.9.0-pre.9 // indirect
	golang.org/x/sys v0.38.0 // indirect
)
