package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUIServesCompiledAssetsAndKeepsAPI(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "assets"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>BackupHub</html>"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("export const ready = true;"), 0600); err != nil {
		t.Fatal(err)
	}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	handler, err := WithUI(api, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		status int
		body   string
	}{
		{"/", 200, "BackupHub"},
		{"/assets/app.js", 200, "ready"},
		{"/api/v1/health", 204, ""},
		{"/assets/", 404, ""},
		{"/missing", 404, ""},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s: %d expected %d", tc.path, w.Code, tc.status)
		}
		if !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s: missing content", tc.path)
		}
		if tc.path == "/" && !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self'") {
			t.Error("no UI CSP")
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 405 {
		t.Fatalf("POST accepted on UI: %d", w.Code)
	}
}
func TestUIFailsClosedWithoutBuild(t *testing.T) {
	if _, err := WithUI(http.NotFoundHandler(), t.TempDir()); err == nil {
		t.Fatal("missing build accepted")
	}
}

func TestUILogoIsExplicitlyAllowed(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "assets"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"index.html": "<html>BackupHub</html>", "logo.svg": "<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>", "private.txt": "not public"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	h, err := WithUI(http.NotFoundHandler(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/logo.svg", nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/svg+xml" || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Content-Security-Policy") != uiPolicy {
			t.Fatalf("logo %s: %d %v", method, w.Code, w.Header())
		}
		if method == http.MethodGet && !strings.Contains(w.Body.String(), "<svg") {
			t.Fatal("missing SVG")
		}
		if method == http.MethodHead && w.Body.Len() != 0 {
			t.Fatal("HEAD returned body")
		}
	}
	for _, path := range []string{"/private.txt", "/logo.svg/", "/index.html", "/assets/../private.txt", "/assets/%2e%2e/private.txt", "/assets/../../private.txt"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != 404 && w.Code != 400 {
			t.Fatalf("unexpected public path %s: %d", path, w.Code)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/logo.svg", nil))
	if w.Code != 405 {
		t.Fatalf("POST logo: %d", w.Code)
	}
	if err := os.Remove(filepath.Join(dir, "logo.svg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "logo.svg"), 0700); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/logo.svg", nil))
	if w.Code != 404 {
		t.Fatalf("directory exposed: %d", w.Code)
	}
}
