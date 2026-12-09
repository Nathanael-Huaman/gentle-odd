package design

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func createServiceTestWorkspace(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	designRoot := filepath.Join(ws, "design")
	if err := os.MkdirAll(filepath.Join(designRoot, "alpha", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
		"title": "Alpha Design",
		"brief": "Test brief",
		"feature": "odd/tasks/alpha.md",
		"artboards": [
			{"file": "01-main.html", "title": "Main", "tradeoff": "Clear", "width": 1440, "height": 900},
			{"file": "sub/02-alt.html", "title": "Alt", "tradeoff": "Dense", "width": 1280, "height": 800}
		]
	}`
	if err := os.WriteFile(filepath.Join(designRoot, "alpha", "design.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "alpha", "01-main.html"), []byte("<!doctype html><html><body>Main</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designRoot, "alpha", "sub", "02-alt.html"), []byte("<!doctype html><html><body>Alt</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	return ws
}

func skipIfBindBlocked(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "operation not permitted") {
		t.Skipf("loopback socket bind blocked in sandbox: %v", err)
	}
}

func TestServiceListEmptyDesignsSystemAndStaleSources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := NewService()

	emptyWS := t.TempDir()
	res, err := svc.RunDesignTool(ctx, emptyWS, DesignToolParams{Action: "list"})
	if err != nil {
		t.Fatalf("list empty workspace: %v", err)
	}
	if !strings.Contains(res.Texts[0], "No designs in design/ yet.") {
		t.Fatalf("unexpected empty list text: %s", res.Texts[0])
	}
	if _, err := svc.RunDesignTool(ctx, emptyWS, DesignToolParams{Action: "list", Cwd: filepath.Join(emptyWS, "missing")}); err == nil {
		t.Fatal("expected error for missing cwd override")
	}

	ws := createServiceTestWorkspace(t)
	designRoot := filepath.Join(ws, "design")
	if err := os.WriteFile(filepath.Join(designRoot, "system.html"), []byte("<!doctype html><html><body>Sys</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	sysMD := filepath.Join(designRoot, "system.md")
	if err := os.WriteFile(sysMD, []byte("# System\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(sysMD, past, past); err != nil {
		t.Fatal(err)
	}

	// Create 23 design source files (cap is 20 in text & paths, total=23 in details).
	srcDir := filepath.Join(ws, "src", "tokens")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 23; i++ {
		p := filepath.Join(srcDir, fmt.Sprintf("tokens-%02d.css", i))
		if err := os.WriteFile(p, []byte(":root { --c: #111; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	res, err = svc.RunDesignTool(ctx, emptyWS, DesignToolParams{Action: "list", Cwd: ws})
	if err != nil {
		t.Fatalf("list populated workspace: %v", err)
	}
	text := res.Texts[0]
	if !strings.Contains(text, "Designs in design/ (1):") ||
		!strings.Contains(text, "System board: design/system.html") ||
		!strings.Contains(text, "Design sources (23):") ||
		!strings.Contains(text, "… 3 more") ||
		!strings.Contains(text, "older than 23 sources changed after it") {
		t.Fatalf("list text missing expected sections:\n%s", text)
	}

	dsMap, ok := res.Details["designSources"].(map[string]any)
	if !ok {
		t.Fatalf("designSources details wrong type: %T", res.Details["designSources"])
	}
	if total, _ := dsMap["total"].(int); total != 23 {
		t.Fatalf("designSources.total = %v, want 23", dsMap["total"])
	}
	if paths, _ := dsMap["paths"].([]string); len(paths) != 20 {
		t.Fatalf("len(designSources.paths) = %d, want 20", len(paths))
	}
}

func TestServiceOpenRefreshSwitchAndStop(t *testing.T) {
	t.Setenv("GENTLE_DESIGN_OPEN_BROWSER", "0")
	ctx := context.Background()
	ws1 := createServiceTestWorkspace(t)
	ws2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws2, "design"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws2, "design", "system.html"), []byte("<!doctype html><html><body>Sys</body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	svc := NewService()
	defer svc.Stop()

	// Open most recent valid design in ws1.
	res, err := svc.RunDesignTool(ctx, ws1, DesignToolParams{Action: "open"})
	skipIfBindBlocked(t, err)
	if err != nil {
		t.Fatalf("open ws1 failed: %v", err)
	}
	url1, _ := res.Details["url"].(string)
	if !strings.Contains(url1, "/d/alpha/") {
		t.Fatalf("expected /d/alpha/ in url %q", url1)
	}
	if opened, _ := res.Details["opened"].(bool); opened {
		t.Fatalf("expected opened=false with GENTLE_DESIGN_OPEN_BROWSER=0")
	}
	if bd, _ := res.Details["browserDisabled"].(bool); !bd {
		t.Fatalf("expected browserDisabled=true")
	}

	// List on ws1 reports canvas running at url1; list on ws2 reports not running.
	list1, err := svc.RunDesignTool(ctx, ws1, DesignToolParams{Action: "list"})
	if err != nil {
		t.Fatalf("list ws1 failed: %v", err)
	}
	if !strings.Contains(list1.Texts[0], "Canvas: running at "+url1) {
		t.Fatalf("expected running canvas in ws1 list:\n%s", list1.Texts[0])
	}
	list2, err := svc.RunDesignTool(ctx, ws2, DesignToolParams{Action: "list"})
	if err != nil {
		t.Fatalf("list ws2 failed: %v", err)
	}
	if !strings.Contains(list2.Texts[0], "Canvas: not running.") {
		t.Fatalf("expected not running canvas in ws2 list:\n%s", list2.Texts[0])
	}

	// Connect an SSE client to ws1's handler via in-process pipe and verify re-opening triggers refreshed=true.
	svc.mu.Lock()
	srv1 := svc.server
	svc.mu.Unlock()
	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()

	rw, pr := newPipeResponseWriter()
	host := fmt.Sprintf("127.0.0.1:%d", srv1.Port())
	sseReq := httptest.NewRequest(http.MethodGet, "http://"+host+"/"+srv1.Token()+"/events", nil).WithContext(sseCtx)
	sseReq.Host = host
	sseReq.RequestURI = "/" + srv1.Token() + "/events"

	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		srv1.Handler().ServeHTTP(rw, sseReq)
		_ = rw.pw.Close()
	}()
	defer func() {
		sseCancel()
		_ = pr.Close()
		<-sseDone
	}()

	reader := bufio.NewReader(pr)
	if line, err := reader.ReadString('\n'); err != nil || !strings.Contains(line, "retry:") {
		t.Fatalf("expected SSE retry header, got %q err=%v", line, err)
	}

	refRes, err := svc.RunDesignTool(ctx, ws1, DesignToolParams{Action: "open", Slug: "alpha"})
	if err != nil {
		t.Fatalf("open refresh failed: %v", err)
	}
	if refreshed, _ := refRes.Details["refreshed"].(bool); !refreshed {
		t.Fatalf("expected refreshed=true, got %+v", refRes.Details)
	}

	var sawShow bool
	for i := 0; i < 6; i++ {
		ln, rerr := reader.ReadString('\n')
		if rerr != nil {
			break
		}
		if strings.Contains(ln, "event: show") {
			sawShow = true
			break
		}
	}
	if !sawShow {
		t.Fatal("expected SSE stream to receive event: show on refresh")
	}

	// Switching to ws2 (system.html only) closes srv1 and opens system-only view.
	res2, err := svc.RunDesignTool(ctx, ws2, DesignToolParams{Action: "open"})
	if err != nil {
		t.Fatalf("open ws2 system-only failed: %v", err)
	}
	if srv1.Running() {
		t.Fatal("expected previous server to be closed when switching workspaces")
	}
	url2, _ := res2.Details["url"].(string)
	if strings.Contains(url2, "/d/") {
		t.Fatalf("expected system-only root URL, got %q", url2)
	}
	if !svc.Status().Running || svc.Status().Slug != nil {
		t.Fatalf("expected Status().Running=true with Slug=nil, got %+v", svc.Status())
	}

	// Stop twice: first true, second false.
	stop1, err := svc.RunDesignTool(ctx, ws2, DesignToolParams{Action: "stop"})
	if err != nil {
		t.Fatalf("stop 1 failed: %v", err)
	}
	if stopped, _ := stop1.Details["stopped"].(bool); !stopped {
		t.Fatal("expected first stop to return stopped=true")
	}
	stop2, err := svc.RunDesignTool(ctx, ws2, DesignToolParams{Action: "stop"})
	if err != nil {
		t.Fatalf("stop 2 failed: %v", err)
	}
	if stopped, _ := stop2.Details["stopped"].(bool); stopped {
		t.Fatal("expected second stop to return stopped=false")
	}
}

func TestServiceImplementAndHandoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ws := createServiceTestWorkspace(t)
	designRoot := filepath.Join(ws, "design")
	svc := NewService()

	// Add an open comment on 01-main.html and a part on sub/02-alt.html.
	c, err := NewCommentStore(designRoot).Add("alpha", CommentInput{
		File:     "01-main.html",
		Selector: "h1.hero",
		Excerpt:  "Welcome",
		Comment:  "Increase contrast",
		Viewport: &Viewport{Width: 390, Height: 844},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPartsStore(designRoot).Add("alpha", PartInput{
		File:     "sub/02-alt.html",
		Selector: "nav.sidebar",
		Excerpt:  "Nav",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Invalid target fails cleanly.
	if _, err := svc.RunDesignTool(ctx, ws, DesignToolParams{Action: "implement", Target: "alpha/missing.html"}); err == nil {
		t.Fatal("expected error for unknown artboard")
	}

	// Implement marks handoff sent and includes open comments.
	implRes, err := svc.RunDesignTool(ctx, ws, DesignToolParams{Action: "implement", Target: "alpha/01-main.html"})
	if err != nil {
		t.Fatalf("implement failed: %v", err)
	}
	msg := implRes.Texts[0]
	if !strings.Contains(msg, "Implement the design artboard design/alpha/01-main.html") ||
		!strings.Contains(msg, c.ID) ||
		!strings.Contains(msg, "Phone 390 × 844") ||
		!strings.Contains(msg, "odd/tasks/alpha.md") {
		t.Fatalf("unexpected implement output:\n%s", msg)
	}

	// Reject non-loopback previewUrl.
	if _, err := svc.RunDesignTool(ctx, ws, DesignToolParams{
		Action:     "handoff",
		Target:     "alpha/01-main.html",
		Status:     "implemented",
		PreviewURL: "https://example.com/preview",
	}); err == nil {
		t.Fatal("expected error for non-loopback previewUrl")
	}

	// Handoff artboard with valid loopback previewUrl.
	hRes, err := svc.RunDesignTool(ctx, ws, DesignToolParams{
		Action:     "handoff",
		Target:     "alpha/01-main.html",
		Status:     "implemented",
		Note:       "Built hero component",
		PreviewURL: "http://localhost:3000/hero",
	})
	if err != nil {
		t.Fatalf("handoff artboard failed: %v", err)
	}
	if !strings.Contains(hRes.Texts[0], "chosen artboard of design/alpha") ||
		!strings.Contains(hRes.Texts[0], "http://localhost:3000/hero") {
		t.Fatalf("unexpected handoff text:\n%s", hRes.Texts[0])
	}

	// Part handoff on sub/02-alt.html does NOT mutate chosen.
	pRes, err := svc.RunDesignTool(ctx, ws, DesignToolParams{
		Action: "handoff",
		Target: "alpha/sub/02-alt.html",
		Part:   p.ID,
		Status: "in_progress",
		Note:   "Porting sidebar",
	})
	if err != nil {
		t.Fatalf("handoff part failed: %v", err)
	}
	if !strings.Contains(pRes.Texts[0], "No direction is chosen by it.") {
		t.Fatalf("unexpected part handoff text: %s", pRes.Texts[0])
	}
	hdoc, err := NewHandoffStore(designRoot).Read("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if hdoc.Chosen == nil || *hdoc.Chosen != "01-main.html" {
		t.Fatalf("chosen mutated after part handoff: %v", hdoc.Chosen)
	}
}

func TestServiceCommentsListAndResolve(t *testing.T) {
	t.Parallel()
	ws := createServiceTestWorkspace(t)
	designRoot := filepath.Join(ws, "design")

	// Add second design with corrupt comments.json to test warning preservation.
	betaDir := filepath.Join(designRoot, "beta")
	if err := os.MkdirAll(betaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(betaDir, "design.json"), []byte(`{"title":"Beta","artboards":[{"file":"01-b.html","title":"B","width":1200,"height":800}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(betaDir, "comments.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}

	cs := NewCommentStore(designRoot)
	c1, err := cs.Add("alpha", CommentInput{File: "01-main.html", Selector: "header", Excerpt: "Top", Comment: "Tighten padding"})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := cs.Add("alpha", CommentInput{File: "sub/02-alt.html", Selector: "footer", Excerpt: "Bot", Comment: "Align links"})
	if err != nil {
		t.Fatal(err)
	}

	svc := NewService()

	// List all designs: finds both open comments and preserves corrupt file warning.
	allRes, err := svc.RunCommentsTool(ws, CommentsToolParams{Action: "list"})
	if err != nil {
		t.Fatalf("list all comments failed: %v", err)
	}
	if !strings.Contains(allRes.Texts[0], c1.ID) || !strings.Contains(allRes.Texts[0], c2.ID) || !strings.Contains(allRes.Texts[0], "Unreadable comment files:") {
		t.Fatalf("unexpected list all output:\n%s", allRes.Texts[0])
	}

	// List filtered by slug and file.
	filtRes, err := svc.RunCommentsTool(ws, CommentsToolParams{Action: "list", Slug: "alpha", File: "01-main.html"})
	if err != nil {
		t.Fatalf("list filtered failed: %v", err)
	}
	if !strings.Contains(filtRes.Texts[0], c1.ID) || strings.Contains(filtRes.Texts[0], c2.ID) {
		t.Fatalf("filtered list mismatch:\n%s", filtRes.Texts[0])
	}

	// Resolve c1 + unknown id with multi-line note (normalized to single line).
	resRes, err := svc.RunCommentsTool(ws, CommentsToolParams{
		Action: "resolve",
		Slug:   "alpha",
		Ids:    []string{c1.ID, "missing-id"},
		Note:   "Reduced padding\n  to 12px",
	})
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if !strings.Contains(resRes.Texts[0], "Resolved 1 comment in design/alpha: "+c1.ID) ||
		!strings.Contains(resRes.Texts[0], "Unknown ids: missing-id.") {
		t.Fatalf("unexpected resolve text:\n%s", resRes.Texts[0])
	}

	doc, err := cs.Read("alpha")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range doc.Comments {
		if c.ID == c1.ID && c.Resolution != "Reduced padding to 12px" {
			t.Fatalf("note normalization mismatch: %q", c.Resolution)
		}
	}

	if _, err := svc.RunCommentsTool(ws, CommentsToolParams{Action: "resolve", Ids: []string{c2.ID}}); err == nil {
		t.Fatal("expected error when slug missing on resolve")
	}
	if _, err := svc.RunCommentsTool(ws, CommentsToolParams{Action: "resolve", Slug: "alpha"}); err == nil {
		t.Fatal("expected error when ids empty on resolve")
	}
}

func TestServicePinnedWorkspaceAndSymlinkCanonicalization(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	parent := t.TempDir()
	realWS := createServiceTestWorkspace(t)
	outside := t.TempDir()

	// Create a symlink pointing to realWS and a subdir inside realWS.
	wsLink := filepath.Join(parent, "ws-link")
	if err := os.Symlink(realWS, wsLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	sub := filepath.Join(realWS, "nested")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(realWS, "escape")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}

	resolvedLink, err := resolveWorkspaceCwd(wsLink, "")
	if err != nil {
		t.Fatalf("resolveWorkspaceCwd failed: %v", err)
	}
	canonicalReal, err := filepath.EvalSymlinks(realWS)
	if err != nil {
		t.Fatal(err)
	}
	if resolvedLink != canonicalReal {
		t.Fatalf("resolveWorkspaceCwd did not canonicalize symlink: got %q, want %q", resolvedLink, canonicalReal)
	}

	svc := NewServiceWithOptions(ServiceOptions{PinnedCwd: wsLink})
	if _, err := svc.RunDesignTool(ctx, realWS, DesignToolParams{Action: "list"}); err != nil {
		t.Fatalf("pinned service list failed: %v", err)
	}
	if _, err := svc.RunDesignTool(ctx, realWS, DesignToolParams{Action: "list", Cwd: realWS}); err != nil {
		t.Fatalf("pinned service list with exact canonical cwd failed: %v", err)
	}
	if _, err := svc.RunDesignTool(ctx, realWS, DesignToolParams{Action: "list", Cwd: sub}); err != nil {
		t.Fatalf("pinned service list with subdirectory failed: %v", err)
	}
	if _, err := svc.RunDesignTool(ctx, realWS, DesignToolParams{Action: "list", Cwd: outside}); err == nil {
		t.Fatal("expected escaping absolute cwd to be rejected")
	}
	if _, err := svc.RunDesignTool(ctx, realWS, DesignToolParams{Action: "list", Cwd: escapeLink}); err == nil {
		t.Fatal("expected escaping symlink cwd to be rejected")
	}
	if _, err := svc.RunCommentsTool(realWS, CommentsToolParams{Action: "list", Cwd: outside}); err == nil {
		t.Fatal("expected RunCommentsTool to reject escaping cwd")
	}

	// PinWorkspace: true without PinnedCwd pins against defaultCwd.
	svcPinDefault := NewServiceWithOptions(ServiceOptions{PinWorkspace: true})
	if _, err := svcPinDefault.RunDesignTool(ctx, realWS, DesignToolParams{Action: "list", Cwd: outside}); err == nil {
		t.Fatal("expected PinWorkspace: true to pin against defaultCwd")
	}
}

func TestServiceOpenStopConcurrencyRace(t *testing.T) {
	t.Setenv("GENTLE_DESIGN_OPEN_BROWSER", "0")
	ctx := context.Background()
	ws1 := createServiceTestWorkspace(t)
	ws2 := createServiceTestWorkspace(t)

	svc := NewService()
	defer svc.Stop()

	// Probe whether socket bind is allowed in this environment.
	if _, err := svc.RunDesignTool(ctx, ws1, DesignToolParams{Action: "open"}); err != nil {
		skipIfBindBlocked(t, err)
		t.Fatalf("initial open failed: %v", err)
	}

	var mu sync.Mutex
	var observed []*Server
	record := func() {
		svc.mu.Lock()
		srv := svc.server
		svc.mu.Unlock()
		if srv != nil {
			mu.Lock()
			observed = append(observed, srv)
			mu.Unlock()
		}
	}
	record()

	const workers = 6
	const iters = 8
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				switch (w + i) % 4 {
				case 0:
					_, _ = svc.RunDesignTool(ctx, ws1, DesignToolParams{Action: "open"})
					record()
				case 1:
					_, _ = svc.RunDesignTool(ctx, ws2, DesignToolParams{Action: "open"})
					record()
				case 2:
					svc.Stop()
				case 3:
					st := svc.Status()
					if st.Running && st.URL == "" {
						t.Errorf("inconsistent running status with empty URL: %+v", st)
					}
				}
			}
		}()
	}
	wg.Wait()

	// Final Stop must leave no running active server and no leaked historical server.
	svc.Stop()
	if st := svc.Status(); st.Running {
		t.Fatalf("expected stopped service after final Stop(), got %+v", st)
	}
	for i, srv := range observed {
		if srv.Running() {
			t.Fatalf("leaked running server #%d after concurrent open/stop and final Stop()", i)
		}
	}
}
