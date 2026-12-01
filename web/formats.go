// Package web exposes the format registry bundled with the frontend.
package web

import _ "embed"

//go:embed src/lib/media-formats.json
var MediaFormats string
