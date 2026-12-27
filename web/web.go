// Package web holds the browser app, compiled into the server binary.
package web

import "embed"

//go:embed index.html style.css app.js
var Files embed.FS
