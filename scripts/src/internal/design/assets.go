package design

import (
	"embed"
	"io/fs"
	"path"
)

//go:embed assets/design-canvas/*
var canvasAssetsFS embed.FS

// CanvasAssetAllowlist defines the exact 29 static files served under
// /<token>/assets/<name>. index.html is the HTML template and MUST NOT be
// included here.
var CanvasAssetAllowlist = map[string]string{
	"canvas.js":          "text/javascript; charset=utf-8",
	"canvas-boot.js":     "text/javascript; charset=utf-8",
	"canvas-store.js":    "text/javascript; charset=utf-8",
	"canvas-api.js":      "text/javascript; charset=utf-8",
	"canvas-ui.js":       "text/javascript; charset=utf-8",
	"canvas-view.js":     "text/javascript; charset=utf-8",
	"canvas-focus.js":    "text/javascript; charset=utf-8",
	"canvas-boards.js":   "text/javascript; charset=utf-8",
	"canvas-handoffs.js": "text/javascript; charset=utf-8",
	"canvas-compare.js":  "text/javascript; charset=utf-8",
	"canvas-events.js":   "text/javascript; charset=utf-8",
	"canvas-comments.js": "text/javascript; charset=utf-8",
	"canvas-popover.js":  "text/javascript; charset=utf-8",
	"canvas-messages.js": "text/javascript; charset=utf-8",
	"canvas-menu.js":     "text/javascript; charset=utf-8",
	"canvas-rail.js":     "text/javascript; charset=utf-8",
	"canvas-theme.js":    "text/javascript; charset=utf-8",
	"theme-early.js":     "text/javascript; charset=utf-8",
	"canvas-sizes.js":    "text/javascript; charset=utf-8",
	"canvas-layout.js":   "text/javascript; charset=utf-8",
	"canvas-minimap.js":  "text/javascript; charset=utf-8",
	"canvas-export.js":   "text/javascript; charset=utf-8",
	"canvas-parts.js":    "text/javascript; charset=utf-8",
	"canvas-tokens.js":   "text/javascript; charset=utf-8",
	"canvas-checks.js":   "text/javascript; charset=utf-8",
	"canvas-i18n.js":     "text/javascript; charset=utf-8",
	"canvas-i18n-es.js":  "text/javascript; charset=utf-8",
	"canvas.css":         "text/css; charset=utf-8",
	"inspector.js":       "text/javascript; charset=utf-8",
}

// ReadCanvasAsset returns the embedded static asset bytes and its Content-Type
// if name is a safe segment present in CanvasAssetAllowlist.
func ReadCanvasAsset(name string) ([]byte, string, error) {
	if !SafeSegment(name) {
		return nil, "", newError("not-found", "not found", ErrNotFound)
	}
	contentType, ok := CanvasAssetAllowlist[name]
	if !ok {
		return nil, "", newError("not-found", "not found", ErrNotFound)
	}
	data, err := fs.ReadFile(canvasAssetsFS, path.Join("assets/design-canvas", name))
	if err != nil {
		return nil, "", err
	}
	return data, contentType, nil
}

// ReadCanvasIndexHTML returns the embedded canvas index.html template.
func ReadCanvasIndexHTML() (string, error) {
	data, err := fs.ReadFile(canvasAssetsFS, "assets/design-canvas/index.html")
	if err != nil {
		return "", err
	}
	return string(data), nil
}
