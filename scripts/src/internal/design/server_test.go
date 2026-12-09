package design

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var validPNGBytes = []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}

func setupTestDesignRoot(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	designRoot := filepath.Join(tmp, "design")
	slugDir := filepath.Join(designRoot, "demo", "sub")
	if err := os.MkdirAll(slugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
		"title": "Demo Design",
		"brief": "Compare layouts",
		"feature": "odd/tasks/demo.md",
		"artboards": [
			{"file": "01-hero.html", "title": "Hero", "tradeoff": "High impact", "width": 1440, "height": 900},
			{"file": "sub/02-grid.html", "title": "Grid", "tradeoff": "Dense", "width": 1280, "height": 800}
		]
	}`
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "design.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "01-hero.html"), []byte("<!doctype html><html><body><h1>Hero</h1></body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slugDir, "02-grid.html"), []byte("<!doctype html><html><body><h1>Grid</h1></BODY></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "style.css"), []byte("body { color: #111; }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "system.html"), []byte("<!doctype html><html><body><div>Tokens</div></body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	sysMD := "# Design System\n\n## Colors\n| Token | Value |\n| --- | --- |\n| `--bg` | `#ffffff` |\n"
	if err := os.WriteFile(filepath.Join(designRoot, "system.md"), []byte(sysMD), 0o644); err != nil {
		t.Fatal(err)
	}
	return designRoot
}

func newTestServerHandler(t *testing.T, designRoot string, onDeliver func(DeliveryMessage) (bool, error)) (*Server, http.Handler, string) {
	t.Helper()
	srv, h, err := NewTestHandler(ServerOptions{
		DesignRoot:   designRoot,
		OnDeliver:    onDeliver,
		PollInterval: 20 * time.Millisecond,
		Debounce:     20 * time.Millisecond,
	}, 41234)
	if err != nil {
		t.Fatalf("NewTestHandler failed: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, h, srv.Token()
}

func doReq(h http.Handler, method, host, target string, headers map[string]string, body []byte) *httptest.ResponseRecorder {
	var rBody io.Reader
	if body != nil {
		rBody = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1/", rBody)
	req.Host = host
	req.RequestURI = target
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertBaseHeadersOn(t *testing.T, h http.Header) {
	t.Helper()
	if got := h.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := h.Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q, want no-referrer", got)
	}
}

func assertBaseHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	assertBaseHeadersOn(t, rec.Header())
}

func TestAssetsAllowlistAndReads(t *testing.T) {
	if len(CanvasAssetAllowlist) != 29 {
		t.Fatalf("CanvasAssetAllowlist count = %d, want 29", len(CanvasAssetAllowlist))
	}
	if _, ok := CanvasAssetAllowlist["index.html"]; ok {
		t.Fatal("index.html MUST NOT be in CanvasAssetAllowlist")
	}
	if _, ok := CanvasAssetAllowlist["NOTICE.md"]; ok {
		t.Fatal("NOTICE.md MUST NOT be in CanvasAssetAllowlist")
	}

	for name, wantCT := range CanvasAssetAllowlist {
		data, ct, err := ReadCanvasAsset(name)
		if err != nil {
			t.Fatalf("ReadCanvasAsset(%q) failed: %v", name, err)
		}
		if len(data) == 0 {
			t.Fatalf("ReadCanvasAsset(%q) returned empty bytes", name)
		}
		if ct != wantCT {
			t.Fatalf("ReadCanvasAsset(%q) contentType = %q, want %q", name, ct, wantCT)
		}
	}

	for _, blocked := range []string{"index.html", "NOTICE.md", "../index.html", ".hidden", "missing.js"} {
		if _, _, err := ReadCanvasAsset(blocked); !errors.Is(err, ErrNotFound) {
			t.Fatalf("ReadCanvasAsset(%q) error = %v, want ErrNotFound", blocked, err)
		}
	}

	html, err := ReadCanvasIndexHTML()
	if err != nil || !strings.Contains(html, "{{CONFIG}}") {
		t.Fatalf("ReadCanvasIndexHTML failed: err=%v len=%d", err, len(html))
	}
}

func TestBrowserValidationAndLauncher(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:41234/tok/",
		"http://localhost:8080/tok/d/demo/",
		"https://127.0.0.1:8443/",
		"http://[::1]:3000/",
	}
	for _, u := range valid {
		if !IsLoopbackBrowserURL(u) {
			t.Errorf("IsLoopbackBrowserURL(%q) = false, want true", u)
		}
	}
	invalid := []string{
		"",
		"https://example.com/",
		"http://192.168.1.5:8080/",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"http://user:pass@127.0.0.1:8080/",
		"http://127.0.0.1:8080/a b",
		"http://127.0.0.1:8080/\n",
	}
	for _, u := range invalid {
		if IsLoopbackBrowserURL(u) {
			t.Errorf("IsLoopbackBrowserURL(%q) = true, want false", u)
		}
	}

	// GENTLE_DESIGN_OPEN_BROWSER=0 skips spawning.
	called := false
	opened, err := openBrowserWith("http://127.0.0.1:8080/", "darwin", func(k string) string {
		if k == "GENTLE_DESIGN_OPEN_BROWSER" {
			return "0"
		}
		return ""
	}, func(string, ...string) error {
		called = true
		return nil
	})
	if err != nil || opened || called {
		t.Fatalf("expected skip when GENTLE_DESIGN_OPEN_BROWSER=0, got opened=%v err=%v called=%v", opened, err, called)
	}

	// Darwin uses /usr/bin/open with URL arg directly.
	var gotBin string
	var gotArgs []string
	opened, err = openBrowserWith("http://127.0.0.1:8080/tok/", "darwin", func(string) string { return "" }, func(bin string, args ...string) error {
		gotBin = bin
		gotArgs = args
		return nil
	})
	if err != nil || !opened || gotBin != "/usr/bin/open" || len(gotArgs) != 1 || gotArgs[0] != "http://127.0.0.1:8080/tok/" {
		t.Fatalf("darwin launch mismatch: opened=%v err=%v bin=%q args=%v", opened, err, gotBin, gotArgs)
	}

	// Linux uses xdg-open with URL arg directly.
	opened, err = openBrowserWith("https://localhost:9000/tok/", "linux", func(string) string { return "" }, func(bin string, args ...string) error {
		gotBin = bin
		gotArgs = args
		return nil
	})
	if err != nil || !opened || gotBin != "xdg-open" || len(gotArgs) != 1 || gotArgs[0] != "https://localhost:9000/tok/" {
		t.Fatalf("linux launch mismatch: opened=%v err=%v bin=%q args=%v", opened, err, gotBin, gotArgs)
	}

	// Non-loopback rejected before spawn.
	if opened, err := OpenBrowser("https://evil.example/"); err == nil || opened {
		t.Fatalf("expected error for non-loopback URL, got opened=%v err=%v", opened, err)
	}
}

func TestServerRejectsNonLoopbackListenAddr(t *testing.T) {
	designRoot := setupTestDesignRoot(t)
	for _, addr := range []string{"0.0.0.0:0", "192.168.1.10:8080", "[::]:0", "example.com:8080"} {
		if _, err := NewServer(ServerOptions{DesignRoot: designRoot, ListenAddr: addr}); err == nil {
			t.Errorf("NewServer(%q) succeeded, want non-loopback error", addr)
		}
	}
}

func TestServerSecurityInvariants(t *testing.T) {
	designRoot := setupTestDesignRoot(t)
	outside := filepath.Join(filepath.Dir(designRoot), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.html"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.html"), filepath.Join(designRoot, "demo", "escape.html")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "font.woff2"), []byte("woff"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink changing extension from .html to .txt post-realpath
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "real.txt"), []byte("txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(designRoot, "demo", "real.txt"), filepath.Join(designRoot, "demo", "masked.html")); err != nil {
		t.Fatal(err)
	}

	_, h, tok := newTestServerHandler(t, designRoot, nil)
	host := "127.0.0.1:41234"
	origin := "http://" + host

	// 1. Bad Host -> 421
	for _, badHost := range []string{"evil.example:41234", "127.0.0.1:9999", ""} {
		rec := doReq(h, http.MethodGet, badHost, "/"+tok+"/", nil, nil)
		if rec.Code != http.StatusMisdirectedRequest {
			t.Fatalf("Host=%q status=%d, want 421", badHost, rec.Code)
		}
		assertBaseHeaders(t, rec)
	}

	// Valid localhost Host allowed.
	rec := doReq(h, http.MethodGet, "localhost:41234", "/"+tok+"/", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("localhost Host status=%d, want 200", rec.Code)
	}

	// 2. Bad or missing token -> 404
	for _, badPath := range []string{"/", "/wrongtoken/", "/"+tok} {
		rec := doReq(h, http.MethodGet, host, badPath, nil, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("path=%q status=%d, want 404", badPath, rec.Code)
		}
	}

	// 3. Unknown route -> 404 even on POST; known route wrong method -> 405 with Allow
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/no-such-route", map[string]string{"Origin": origin, "Content-Type": "application/json"}, []byte("{}"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown POST status=%d, want 404", rec.Code)
	}
	rec = doReq(h, http.MethodDelete, host, "/"+tok+"/api/designs", map[string]string{"Origin": origin}, nil)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" {
		t.Fatalf("wrong method status=%d Allow=%q, want 405 GET", rec.Code, rec.Header().Get("Allow"))
	}

	// 4. Malformed URL escape -> 400
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/%ZZ", nil, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed escape status=%d, want 400", rec.Code)
	}

	// 5. POST Origin & Content-Type CSRF checks
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/comments", map[string]string{"Content-Type": "application/json"}, []byte("{}"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST missing Origin status=%d, want 403", rec.Code)
	}
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/comments", map[string]string{"Origin": "https://evil.example", "Content-Type": "application/json"}, []byte("{}"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST bad Origin status=%d, want 403", rec.Code)
	}
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/comments", map[string]string{"Origin": origin, "Content-Type": "text/plain"}, []byte("{}"))
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("POST bad Content-Type status=%d, want 415", rec.Code)
	}
	// Multi-header Origin / Content-Type smuggling checks
	for _, origins := range [][]string{{origin, "https://evil.example"}, {"https://evil.example", origin}, {origin, origin}} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/", bytes.NewReader([]byte("{}")))
		req.Host = host
		req.RequestURI = "/" + tok + "/api/comments"
		for _, o := range origins {
			req.Header.Add("Origin", o)
		}
		req.Header.Set("Content-Type", "application/json")
		mrec := httptest.NewRecorder()
		h.ServeHTTP(mrec, req)
		if mrec.Code != http.StatusForbidden {
			t.Fatalf("POST multi-Origin %v status=%d, want 403", origins, mrec.Code)
		}
	}
	for _, cts := range [][]string{{"application/json", "text/plain"}, {"text/plain", "application/json"}, {"application/json", "application/json"}} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/", bytes.NewReader([]byte("{}")))
		req.Host = host
		req.RequestURI = "/" + tok + "/api/comments"
		req.Header.Set("Origin", origin)
		for _, ct := range cts {
			req.Header.Add("Content-Type", ct)
		}
		mrec := httptest.NewRecorder()
		h.ServeHTTP(mrec, req)
		if mrec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("POST multi-Content-Type %v status=%d, want 415", cts, mrec.Code)
		}
	}

	// 6. GET Origin rules: null allowed ONLY on files/*, system.html, assets/inspector.js
	for _, p := range []string{"/" + tok + "/files/demo/01-hero.html", "/" + tok + "/system.html", "/" + tok + "/assets/inspector.js"} {
		rec = doReq(h, http.MethodGet, host, p, map[string]string{"Origin": "null"}, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s with Origin: null status=%d, want 200", p, rec.Code)
		}
		if corp := rec.Header().Get("Cross-Origin-Resource-Policy"); corp != "" {
			t.Fatalf("GET %s should omit CORP header, got %q", p, corp)
		}
	}
	for _, p := range []string{"/" + tok + "/", "/" + tok + "/api/designs", "/" + tok + "/assets/canvas.js"} {
		rec = doReq(h, http.MethodGet, host, p, map[string]string{"Origin": "null"}, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s with Origin: null status=%d, want 403", p, rec.Code)
		}
		rec = doReq(h, http.MethodGet, host, p, map[string]string{"Origin": "https://evil.example"}, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s with evil Origin status=%d, want 403", p, rec.Code)
		}
	}

	// 7. Canvas index CSP, CORP, and #gd-config (OnDeliver == nil)
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/d/demo/", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /d/demo/ status=%d, want 200", rec.Code)
	}
	assertBaseHeaders(t, rec)
	if got := rec.Header().Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
		t.Fatalf("canvas CORP = %q, want same-origin", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != canvasCSP {
		t.Fatalf("canvas CSP mismatch:\ngot:  %s\nwant: %s", got, canvasCSP)
	}
	cfgRe := regexp.MustCompile(`<script id="gd-config" type="application/json">(.*?)</script>`)
	m := cfgRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatal("missing #gd-config script in canvas HTML")
	}
	var cfg struct {
		Base     string          `json:"base"`
		Slug     *string         `json:"slug"`
		Delivery map[string]bool `json:"delivery"`
	}
	if err := json.Unmarshal([]byte(m[1]), &cfg); err != nil {
		t.Fatalf("unmarshal #gd-config failed: %v", err)
	}
	if cfg.Base != "/"+tok+"/" || cfg.Slug == nil || *cfg.Slug != "demo" {
		t.Fatalf("unexpected #gd-config base/slug: %+v", cfg)
	}
	if !cfg.Delivery["comment"] || cfg.Delivery["batch"] || cfg.Delivery["implement"] || cfg.Delivery["variant"] || cfg.Delivery["part"] {
		t.Fatalf("unexpected #gd-config delivery when OnDeliver==nil: %+v", cfg.Delivery)
	}

	// 8. /assets/index.html blocked, inspector.js omits CORP, other 28 canvas assets send CORP: same-origin
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/assets/index.html", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/assets/index.html status=%d, want 404", rec.Code)
	}
	for name := range CanvasAssetAllowlist {
		arec := doReq(h, http.MethodGet, host, "/"+tok+"/assets/"+name, nil, nil)
		if arec.Code != http.StatusOK {
			t.Fatalf("GET /assets/%s status=%d, want 200", name, arec.Code)
		}
		assertBaseHeaders(t, arec)
		corp := arec.Header().Get("Cross-Origin-Resource-Policy")
		if name == "inspector.js" {
			if corp != "" {
				t.Fatalf("GET /assets/inspector.js CORP = %q, want empty", corp)
			}
		} else if corp != "same-origin" {
			t.Fatalf("GET /assets/%s CORP = %q, want same-origin", name, corp)
		}
	}

	// 9. Symlink escape, disallowed ext, masked ext -> 404
	for _, p := range []string{
		"/" + tok + "/files/demo/escape.html",
		"/" + tok + "/files/demo/font.woff2",
		"/" + tok + "/files/demo/masked.html",
		"/" + tok + "/files/demo/../system.html",
		"/" + tok + "/files/demo/.screenshots/x.png",
	} {
		rec = doReq(h, http.MethodGet, host, p, nil, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status=%d, want 404", p, rec.Code)
		}
	}

	// 10. Artboard CSP & inspector injection (case-insensitive </body> and missing </body>)
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/files/demo/sub/02-grid.html", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET artboard status=%d, want 200", rec.Code)
	}
	assertBaseHeaders(t, rec)
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "sandbox allow-scripts") || !strings.Contains(csp, "connect-src 'none'") || !strings.Contains(csp, "frame-src 'none'") || !strings.Contains(csp, "frame-ancestors http://127.0.0.1:41234 http://localhost:41234") {
		t.Fatalf("unexpected artboard CSP: %q", csp)
	}
	wantTag := `<script src="/` + tok + `/assets/inspector.js"></script>`
	if !strings.Contains(rec.Body.String(), wantTag+"</BODY>") {
		t.Fatalf("inspector tag not injected before </BODY>: %s", rec.Body.String())
	}
	if got := InjectInspector("<div>no body</div>", "/t/"); got != "<div>no body</div><script src=\"/t/assets/inspector.js\"></script>" {
		t.Fatalf("InjectInspector without body = %q", got)
	}
	// Unicode case-folding regression: U+0130 ('İ') expands and U+212A ('K') shrinks under strings.ToLower
	unicodeHTML := "<html><body><p>İstanbul Kelvin İİKK</p></BODY></html>"
	wantUnicode := "<html><body><p>İstanbul Kelvin İİKK</p><script src=\"/t/assets/inspector.js\"></script></BODY></html>"
	if got := InjectInspector(unicodeHTML, "/t/"); got != wantUnicode {
		t.Fatalf("InjectInspector Unicode regression:\ngot:  %q\nwant: %q", got, wantUnicode)
	}

	// 11. Body limits -> 413 with Connection: close
	bigDefault := []byte(fmt.Sprintf(`{"file":"%s"}`, strings.Repeat("a", 17*1024)))
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/implement", map[string]string{"Origin": origin, "Content-Type": "application/json"}, bigDefault)
	if rec.Code != http.StatusRequestEntityTooLarge || rec.Header().Get("Connection") != "close" {
		t.Fatalf("oversized default body: status=%d Connection=%q", rec.Code, rec.Header().Get("Connection"))
	}

	bigLayout := []byte(fmt.Sprintf(`{"arrangement":"row","positions":{"%s":{"x":0,"y":0}}}`, strings.Repeat("a", 65*1024)))
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/layout", map[string]string{"Origin": origin, "Content-Type": "application/json"}, bigLayout)
	if rec.Code != http.StatusRequestEntityTooLarge || rec.Header().Get("Connection") != "close" {
		t.Fatalf("oversized layout body: status=%d Connection=%q", rec.Code, rec.Header().Get("Connection"))
	}

	bigCommentNonShot := []byte(fmt.Sprintf(`{"slug":"demo","file":"01-hero.html","selector":"h1","comment":%q}`, strings.Repeat("x", 17*1024)))
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/comments", map[string]string{"Origin": origin, "Content-Type": "application/json"}, bigCommentNonShot)
	if rec.Code != http.StatusRequestEntityTooLarge || rec.Header().Get("Connection") != "close" {
		t.Fatalf("oversized non-screenshot comment JSON: status=%d Connection=%q", rec.Code, rec.Header().Get("Connection"))
	}
}

func TestServerAPIFlowsWithAndWithoutDelivery(t *testing.T) {
	designRoot := setupTestDesignRoot(t)
	host := "127.0.0.1:41234"
	origin := "http://" + host
	postHeaders := map[string]string{"Origin": origin, "Content-Type": "application/json"}

	var delivered []DeliveryMessage
	var deliverErr error
	var deliverQueued bool
	srv, h, tok := newTestServerHandler(t, designRoot, func(msg DeliveryMessage) (bool, error) {
		delivered = append(delivered, msg)
		return deliverQueued, deliverErr
	})
	_ = srv

	// #gd-config delivery flags enabled when OnDeliver != nil
	rec := doReq(h, http.MethodGet, host, "/"+tok+"/", nil, nil)
	if !strings.Contains(rec.Body.String(), `"part":true`) || !strings.Contains(rec.Body.String(), `"implement":true`) {
		t.Fatalf("expected enabled delivery flags in #gd-config, got %s", rec.Body.String())
	}

	// System, tokens, designs, manifest
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/system", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"exists":true`) {
		t.Fatalf("GET /api/system = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/system/tokens", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"--bg"`) {
		t.Fatalf("GET /api/system/tokens = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"demo"`) {
		t.Fatalf("GET /api/designs = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/demo", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Demo Design"`) {
		t.Fatalf("GET /api/designs/demo = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/missing", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/designs/missing = %d, want 404", rec.Code)
	}

	// Comment collect + screenshot + viewport -> 201
	shotB64 := base64.StdEncoding.EncodeToString(validPNGBytes)
	commentBody := fmt.Sprintf(`{"slug":"demo","file":"01-hero.html","selector":"h1","excerpt":"Hero","comment":"Make bigger","mode":"collect","viewport":{"width":390,"height":844},"screenshot":{"mimeType":"image/png","data":%q}}`, shotB64)
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/comments", postHeaders, []byte(commentBody))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST collect comment = %d %s", rec.Code, rec.Body.String())
	}
	var addResp struct {
		OK   bool   `json:"ok"`
		ID   string `json:"id"`
		Sent bool   `json:"sent"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &addResp); err != nil || addResp.ID == "" || addResp.Sent {
		t.Fatalf("unexpected collect response: %s", rec.Body.String())
	}

	// Screenshot endpoint carries CORP: same-origin
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/demo/comments/"+addResp.ID+"/screenshot", nil, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Fatalf("GET screenshot = %d CT=%q CORP=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Cross-Origin-Resource-Policy"))
	}

	// Send-all -> 202 and marks sent
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/comments/send-all", postHeaders, []byte{})
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), addResp.ID) {
		t.Fatalf("POST send-all = %d %s", rec.Code, rec.Body.String())
	}
	if len(delivered) != 1 || delivered[0].Kind != DeliveryCommentsBatch {
		t.Fatalf("expected DeliveryCommentsBatch, got %+v", delivered)
	}

	// Edit sent comment text -> triggers edit delivery
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/comments/"+addResp.ID+"/text", postHeaders, []byte(`{"comment":"Make even bolder"}`))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"sent":true`) {
		t.Fatalf("POST text edit = %d %s", rec.Code, rec.Body.String())
	}
	if len(delivered) != 2 || delivered[1].Kind != DeliveryCommentEdit || delivered[1].Previous != "Make bigger" {
		t.Fatalf("expected DeliveryCommentEdit, got %+v", delivered)
	}

	// Resolve comment, then editing text returns 409 comment-resolved
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/comments/"+addResp.ID+"/status", postHeaders, []byte(`{"status":"resolved"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST status resolve = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/comments/"+addResp.ID+"/text", postHeaders, []byte(`{"comment":"Blocked edit"}`))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "comment-resolved") {
		t.Fatalf("POST edit resolved = %d %s, want 409 comment-resolved", rec.Code, rec.Body.String())
	}

	// Implement handoff: delivery failure reverts handoff
	deliverErr = errors.New("agent busy")
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/implement", postHeaders, []byte(`{"file":"01-hero.html"}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST implement on failure = %d, want 500", rec.Code)
	}
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/demo/handoffs", nil, nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "01-hero.html") {
		t.Fatalf("handoff should have reverted on delivery failure: %s", rec.Body.String())
	}

	// Implement handoff success + queued
	deliverErr = nil
	deliverQueued = true
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/implement", postHeaders, []byte(`{"file":"01-hero.html"}`))
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"queued":true`) {
		t.Fatalf("POST implement success = %d %s", rec.Code, rec.Body.String())
	}

	// Variant
	deliverQueued = false
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/variant", postHeaders, []byte(`{"file":"01-hero.html","instruction":"Make it compact"}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST variant = %d %s", rec.Code, rec.Body.String())
	}

	// Implement-part & parts/remove
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/implement-part", postHeaders, []byte(`{"file":"01-hero.html","selector":"h1","excerpt":"Hero","note":"Animate"}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST implement-part = %d %s", rec.Code, rec.Body.String())
	}
	var partResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &partResp)
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/demo/parts", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), partResp.ID) {
		t.Fatalf("GET parts = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/parts/remove", postHeaders, []byte(fmt.Sprintf(`{"id":%q}`, partResp.ID)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST parts/remove = %d %s", rec.Code, rec.Body.String())
	}

	// Layout GET (null) -> POST save -> GET -> corrupt 422
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/demo/layout", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"layout":null`) {
		t.Fatalf("GET initial layout = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/layout", postHeaders, []byte(`{"arrangement":"free","positions":{"01-hero.html":{"x":100,"y":200}}}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST layout = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/layout", postHeaders, []byte(`{"arrangement":"row","positions":{},"extra":1}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST layout with unknown key = %d, want 400", rec.Code)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "layout.json"), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/demo/layout", nil, nil)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "unreadable-layout") {
		t.Fatalf("GET corrupt layout = %d %s, want 422", rec.Code, rec.Body.String())
	}

	// Antigravity stdio MCP mode (OnDeliver == nil): comments/handoffs/parts persist cleanly to disk without 500 errors
	_, hNoPush, tok2 := newTestServerHandler(t, designRoot, nil)
	rec = doReq(hNoPush, http.MethodPost, host, "/"+tok2+"/api/comments", postHeaders, []byte(`{"slug":"demo","file":"01-hero.html","selector":"h1","comment":"Saved for pickup","mode":"send"}`))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"sent":false`) {
		t.Fatalf("OnDeliver==nil comment = %d %s, want 201 sent:false", rec.Code, rec.Body.String())
	}
	rec = doReq(hNoPush, http.MethodPost, host, "/"+tok2+"/api/designs/demo/implement", postHeaders, []byte(`{"file":"sub/02-grid.html"}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("OnDeliver==nil implement = %d %s, want 202", rec.Code, rec.Body.String())
	}
	rec = doReq(hNoPush, http.MethodPost, host, "/"+tok2+"/api/designs/demo/variant", postHeaders, []byte(`{"file":"01-hero.html","instruction":"Try minimal"}`))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("OnDeliver==nil variant = %d, want 501", rec.Code)
	}
	rec = doReq(hNoPush, http.MethodPost, host, "/"+tok2+"/api/designs/demo/implement-part", postHeaders, []byte(`{"file":"01-hero.html","selector":"h1","excerpt":"Hero","note":"Saved part"}`))
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"queued":false`) {
		t.Fatalf("OnDeliver==nil implement-part = %d %s, want 202 queued:false", rec.Code, rec.Body.String())
	}
	var noPushPart struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &noPushPart)
	rec = doReq(hNoPush, http.MethodGet, host, "/"+tok2+"/api/designs/demo/parts", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), noPushPart.ID) {
		t.Fatalf("OnDeliver==nil part should persist on disk: %d %s", rec.Code, rec.Body.String())
	}
}

func TestServerFailurePathsAndCorruptStores(t *testing.T) {
	designRoot := setupTestDesignRoot(t)
	host := "127.0.0.1:41234"
	origin := "http://" + host
	postHeaders := map[string]string{"Origin": origin, "Content-Type": "application/json"}

	var deliverErr error
	srv, h, tok := newTestServerHandler(t, designRoot, func(msg DeliveryMessage) (bool, error) {
		return false, deliverErr
	})

	// 1. OnDeliver error on POST /api/comments (mode: "send") -> 500 with saved:true and sent:false
	deliverErr = errors.New("agent down")
	rec := doReq(h, http.MethodPost, host, "/"+tok+"/api/comments", postHeaders, []byte(`{"slug":"demo","file":"01-hero.html","selector":"h1","comment":"Will fail send","mode":"send"}`))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"saved":true`) || !strings.Contains(rec.Body.String(), `"sent":false`) {
		t.Fatalf("POST comment delivery failure = %d %s, want 500 saved:true sent:false", rec.Code, rec.Body.String())
	}
	var failCommentResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &failCommentResp)

	// 2. OnDeliver error on POST /api/designs/demo/comments/send-all -> 500 with saved:true and sent:false
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/comments/send-all", postHeaders, []byte{})
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"saved":true`) || !strings.Contains(rec.Body.String(), `"sent":false`) {
		t.Fatalf("POST send-all delivery failure = %d %s, want 500 saved:true sent:false", rec.Code, rec.Body.String())
	}

	// 3. Deliver a comment cleanly, then fail OnDeliver on POST /api/designs/demo/comments/<id>/text -> 500 with saved:true
	deliverErr = nil
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/comments", postHeaders, []byte(`{"slug":"demo","file":"01-hero.html","selector":"h1","comment":"Initial sent text","mode":"send"}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST comment setup = %d %s", rec.Code, rec.Body.String())
	}
	var sentResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sentResp)

	deliverErr = errors.New("edit failed")
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/comments/"+sentResp.ID+"/text", postHeaders, []byte(`{"comment":"Edited text saved locally"}`))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"saved":true`) || !strings.Contains(rec.Body.String(), `"sent":false`) {
		t.Fatalf("POST text edit delivery failure = %d %s, want 500 saved:true sent:false", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/demo/comments", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Edited text saved locally") {
		t.Fatalf("edited text should persist on disk despite delivery failure: %d %s", rec.Code, rec.Body.String())
	}

	// 4. OnDeliver error on POST /api/designs/demo/implement-part -> 500 and rolls back part from parts.json
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/implement-part", postHeaders, []byte(`{"file":"01-hero.html","selector":"h1","excerpt":"Hero","note":"Should roll back"}`))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"delivery-failed"`) {
		t.Fatalf("POST implement-part failure = %d %s, want 500 delivery-failed", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodGet, host, "/"+tok+"/api/designs/demo/parts", nil, nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Should roll back") {
		t.Fatalf("failed implement-part should have rolled back: %d %s", rec.Code, rec.Body.String())
	}

	// 5. HTTP 400 invalid screenshot (forged magic bytes and bad mimeType)
	forgedB64 := base64.StdEncoding.EncodeToString([]byte("<html>not png</html>"))
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/comments", postHeaders, []byte(fmt.Sprintf(`{"slug":"demo","file":"01-hero.html","selector":"h1","comment":"bad shot","screenshot":{"mimeType":"image/png","data":%q}}`, forgedB64)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid-screenshot") {
		t.Fatalf("forged screenshot = %d %s, want 400 invalid-screenshot", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/comments", postHeaders, []byte(`{"slug":"demo","file":"01-hero.html","selector":"h1","comment":"bad mime","screenshot":{"mimeType":"image/svg+xml","data":"AAAA"}}`))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid-screenshot") {
		t.Fatalf("bad mime screenshot = %d %s, want 400 invalid-screenshot", rec.Code, rec.Body.String())
	}

	// 6. HTTP 409 part-not-sent when removing a non-sent part
	deliverErr = nil
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/implement-part", postHeaders, []byte(`{"file":"01-hero.html","selector":"h1","excerpt":"Hero","note":"In progress part"}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST implement-part setup = %d %s", rec.Code, rec.Body.String())
	}
	var partResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &partResp)
	if _, err := srv.parts.SetStatus("demo", partResp.ID, "in_progress", ""); err != nil {
		t.Fatalf("SetStatus in_progress failed: %v", err)
	}
	rec = doReq(h, http.MethodPost, host, "/"+tok+"/api/designs/demo/parts/remove", postHeaders, []byte(fmt.Sprintf(`{"id":%q}`, partResp.ID)))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "part-not-sent") {
		t.Fatalf("POST parts/remove on in_progress part = %d %s, want 409 part-not-sent", rec.Code, rec.Body.String())
	}

	// 7. HTTP 422 on corrupt design.json, comments.json, handoffs.json, parts.json, layout.json
	corruptRoot := filepath.Join(designRoot, "corrupt")
	if err := os.MkdirAll(corruptRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		file     string
		endpoint string
		wantErr  string
	}{
		{"design.json", "/api/designs/corrupt", "invalid-manifest"},
		{"comments.json", "/api/designs/corrupt/comments", "invalid-comments"},
		{"handoffs.json", "/api/designs/corrupt/handoffs", "invalid-handoffs"},
		{"parts.json", "/api/designs/corrupt/parts", "invalid-parts"},
		{"layout.json", "/api/designs/corrupt/layout", "unreadable-layout"},
	} {
		if err := os.WriteFile(filepath.Join(corruptRoot, tc.file), []byte("{corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}
		crec := doReq(h, http.MethodGet, host, "/"+tok+tc.endpoint, nil, nil)
		if crec.Code != http.StatusUnprocessableEntity || !strings.Contains(crec.Body.String(), tc.wantErr) {
			t.Fatalf("GET %s with corrupt %s = %d %s, want 422 %s", tc.endpoint, tc.file, crec.Code, crec.Body.String(), tc.wantErr)
		}
	}
}

type pipeResponseWriter struct {
	header http.Header
	pw     *io.PipeWriter
	mu     sync.Mutex
	code   int
}

func newPipeResponseWriter() (*pipeResponseWriter, *io.PipeReader) {
	pr, pw := io.Pipe()
	return &pipeResponseWriter{
		header: make(http.Header),
		pw:     pw,
	}, pr
}

func (w *pipeResponseWriter) Header() http.Header { return w.header }

func (w *pipeResponseWriter) WriteHeader(status int) {
	w.mu.Lock()
	w.code = status
	w.mu.Unlock()
}

func (w *pipeResponseWriter) Write(p []byte) (int, error) {
	return w.pw.Write(p)
}

func (w *pipeResponseWriter) Flush() {}

func TestServerSSEStreamWatcherAndClientCap(t *testing.T) {
	designRoot := setupTestDesignRoot(t)
	srv, h, tok := newTestServerHandler(t, designRoot, nil)
	host := "127.0.0.1:41234"

	if srv.WatcherRunning() {
		t.Fatal("watcher must NOT run before any SSE client subscribes")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rw, pr := newPipeResponseWriter()
	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/"+tok+"/events", nil).WithContext(ctx)
	req.Host = host
	req.RequestURI = "/" + tok + "/events"

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rw, req)
		_ = rw.pw.Close()
	}()

	reader := bufio.NewReader(pr)
	line1, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line1, "retry: 2000") {
		t.Fatalf("expected retry: 2000, got %q err=%v", line1, err)
	}
	assertBaseHeadersOn(t, rw.Header())
	if got := rw.Header().Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
		t.Fatalf("/events CORP = %q, want same-origin", got)
	}
	if got := rw.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'none'" {
		t.Fatalf("/events CSP = %q, want frame-ancestors 'none'", got)
	}
	if !srv.WatcherRunning() {
		t.Fatal("watcher must be running while SSE client is connected")
	}

	// Show event
	reached := srv.Show("demo")
	if reached != 1 {
		t.Fatalf("Show returned %d, want 1", reached)
	}
	var sawShow bool
	for i := 0; i < 10; i++ {
		ln, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read error waiting for show: %v", err)
		}
		if strings.Contains(ln, `"slug":"demo"`) {
			sawShow = true
			break
		}
	}
	if !sawShow {
		t.Fatal("did not receive event: show on SSE stream")
	}

	// File change on disk triggers event: change via watcher
	if err := os.WriteFile(filepath.Join(designRoot, "demo", "01-hero.html"), []byte("<!doctype html><html><body><h1>Updated</h1></body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	var sawChange bool
	for i := 0; i < 20; i++ {
		ln, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read error waiting for change: %v", err)
		}
		if strings.Contains(ln, `"file":"01-hero.html"`) {
			sawChange = true
			break
		}
	}
	if !sawChange {
		t.Fatal("did not receive event: change on SSE stream")
	}

	// Max 16 concurrent SSE clients cap (1 already connected -> add 15 more, 17th gets 503)
	var extraCancels []context.CancelFunc
	var extraWg sync.WaitGroup
	for i := 0; i < maxSSEClients-1; i++ {
		cctx, ccancel := context.WithCancel(context.Background())
		extraCancels = append(extraCancels, ccancel)
		erw, epr := newPipeResponseWriter()
		ereq := httptest.NewRequest(http.MethodGet, "http://"+host+"/"+tok+"/events", nil).WithContext(cctx)
		ereq.Host = host
		ereq.RequestURI = "/" + tok + "/events"
		extraWg.Add(1)
		go func() {
			defer extraWg.Done()
			h.ServeHTTP(erw, ereq)
			_ = erw.pw.Close()
		}()
		go func() { _, _ = io.Copy(io.Discard, epr) }()
	}

	deadline := time.Now().Add(2 * time.Second)
	for srv.ConnectedClients() < maxSSEClients && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.ConnectedClients() != maxSSEClients {
		t.Fatalf("ConnectedClients() = %d, want %d", srv.ConnectedClients(), maxSSEClients)
	}

	rec503 := doReq(h, http.MethodGet, host, "/"+tok+"/events", nil, nil)
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("17th SSE client status=%d, want 503", rec503.Code)
	}

	for _, ccancel := range extraCancels {
		ccancel()
	}
	extraWg.Wait()

	cancel()
	<-done
	_ = pr.Close()

	// After last SSE client disconnects, watcher stops cleanly.
	deadline = time.Now().Add(2 * time.Second)
	for srv.WatcherRunning() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.WatcherRunning() {
		t.Fatal("expected watcher to stop after last SSE client disconnected")
	}
}

func TestServerLiveSocketBind(t *testing.T) {
	designRoot := setupTestDesignRoot(t)
	srv, err := NewServer(ServerOptions{DesignRoot: designRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := srv.Start(ctx); err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) || strings.Contains(strings.ToLower(err.Error()), "operation not permitted") {
			t.Skipf("sandbox blocks live TCP loopback listen: %v", err)
		}
		t.Fatalf("Start failed: %v", err)
	}

	if !srv.Running() || srv.Port() <= 0 {
		t.Fatalf("unexpected server state: running=%v port=%d", srv.Running(), srv.Port())
	}
	u := srv.URL("demo")
	if !strings.HasPrefix(u, fmt.Sprintf("http://127.0.0.1:%d/%s/d/demo/", srv.Port(), srv.Token())) {
		t.Fatalf("unexpected URL: %q", u)
	}

	resp, err := http.Get(u)
	if err != nil {
		if errors.Is(err, syscall.EPERM) || strings.Contains(strings.ToLower(err.Error()), "operation not permitted") {
			t.Skipf("sandbox blocks live TCP loopback dial: %v", err)
		}
		t.Fatalf("live GET failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("live GET status=%d, want 200", resp.StatusCode)
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if srv.Running() {
		t.Fatal("expected Running() == false after Close()")
	}
}

func TestServerContextCancelDoesNotDeadlock(t *testing.T) {
	designRoot := setupTestDesignRoot(t)
	srv, err := NewServer(ServerOptions{DesignRoot: designRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	if err := srv.Start(ctx); err != nil {
		if errors.Is(err, syscall.EPERM) || strings.Contains(strings.ToLower(err.Error()), "operation not permitted") {
			t.Skipf("sandbox blocks live TCP loopback listen: %v", err)
		}
		t.Fatalf("Start failed: %v", err)
	}

	cancel()

	deadline := time.Now().Add(2 * time.Second)
	for srv.Running() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.Running() {
		t.Fatal("expected Running() == false within 2s after context cancel")
	}

	done := make(chan error, 1)
	go func() {
		done <- srv.Close()
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close failed after context cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("srv.Close() deadlocked after context cancel")
	}

	if srv.Running() {
		t.Fatal("expected Running() == false after Close()")
	}
}
