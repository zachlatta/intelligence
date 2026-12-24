package web

import "embed"

// sourceFiles are this package's own files, for tests that check all of them. Listing the directory
// instead would put its subdirectories' modification times in the key of Go's test cache, so a save
// in browsertest would run every test here again.
//
//go:embed *.css *.go *.html *.js
var sourceFiles embed.FS
