package main

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

var scriptURLPattern = regexp.MustCompile(`<script src="(app\.js\?v=[0-9a-f]{12})"></script>`)

func getStatic(t *testing.T, staticFS fs.FS, path string) *httptest.ResponseRecorder {
	t.Helper()
	handler, err := newStaticHandler(staticFS)
	if err != nil {
		t.Fatalf("newStaticHandler: %v", err)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	return rr
}

// scriptURL returns the app.js URL that the served page refers to.
func scriptURL(t *testing.T, staticFS fs.FS) string {
	t.Helper()
	rr := getStatic(t, staticFS, "/")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET / Content-Type = %q, want text/html", ct)
	}
	match := scriptURLPattern.FindStringSubmatch(rr.Body.String())
	if match == nil {
		t.Fatal("page has no versioned app.js script tag")
	}
	return match[1]
}

// TestStaticHandler_EmbeddedFiles checks the real page and the script it loads.
func TestStaticHandler_EmbeddedFiles(t *testing.T) {
	staticFS, err := fs.Sub(staticFiles, "static")
	if err != nil {
		t.Fatal(err)
	}
	want, err := fs.ReadFile(staticFS, "app.js")
	if err != nil {
		t.Fatal(err)
	}

	rr := getStatic(t, staticFS, "/"+scriptURL(t, staticFS))
	if rr.Code != http.StatusOK || rr.Body.String() != string(want) {
		t.Errorf("versioned script URL did not serve app.js (status %d)", rr.Code)
	}
}

// TestStaticHandler_VersionFollowsScript checks that the URL changes exactly
// when the script does.
func TestStaticHandler_VersionFollowsScript(t *testing.T) {
	files := func(script string) fs.FS {
		return fstest.MapFS{
			"index.html": {Data: []byte(`<script src="app.js?v=` + appJSVersionPlaceholder + `"></script>`)},
			"app.js":     {Data: []byte(script)},
		}
	}

	first := scriptURL(t, files("one"))
	if again := scriptURL(t, files("one")); again != first {
		t.Errorf("URL changed for the same script: %s, %s", first, again)
	}
	if changed := scriptURL(t, files("two")); changed == first {
		t.Errorf("URL did not change with the script: %s", first)
	}
}

func TestStaticHandler_MissingPlaceholder(t *testing.T) {
	_, err := newStaticHandler(fstest.MapFS{
		"index.html": {Data: []byte(`<script src="app.js"></script>`)},
		"app.js":     {Data: []byte("one")},
	})
	if err == nil {
		t.Error("expected an error when index.html has no version placeholder")
	}
}
