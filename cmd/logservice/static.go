package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"time"
)

// appJSVersionPlaceholder is replaced in index.html with a hash of app.js.
const appJSVersionPlaceholder = "{{APP_JS_VERSION}}"

// newStaticHandler serves the web UI. The page refers to app.js by a URL that
// contains a hash of its content, so that a deploy which changes the script is
// not hidden by an old copy in a browser or CDN cache.
func newStaticHandler(staticFS fs.FS) (http.Handler, error) {
	script, err := fs.ReadFile(staticFS, "app.js")
	if err != nil {
		return nil, fmt.Errorf("read app.js: %w", err)
	}
	index, err := fs.ReadFile(staticFS, "index.html")
	if err != nil {
		return nil, fmt.Errorf("read index.html: %w", err)
	}
	if !bytes.Contains(index, []byte(appJSVersionPlaceholder)) {
		return nil, fmt.Errorf("index.html does not contain %s", appJSVersionPlaceholder)
	}

	sum := sha256.Sum256(script)
	version := hex.EncodeToString(sum[:6])
	page := bytes.ReplaceAll(index, []byte(appJSVersionPlaceholder), []byte(version))

	files := http.FileServer(http.FS(staticFS))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The file server redirects /index.html to /, so this is the only
		// path at which the page is served.
		if r.URL.Path == "/" {
			http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(page))
			return
		}
		files.ServeHTTP(w, r)
	}), nil
}
