// Package web holds the browser client: static HTML, CSS and JS, embedded into the binary.
package web

import "embed"

// Static is the contents of the static directory, including the vendored livekit-client bundle.
//
//go:embed static
var Static embed.FS
