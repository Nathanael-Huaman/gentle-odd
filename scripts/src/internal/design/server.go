package design

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultListenAddr     = "127.0.0.1:0"
	defaultTestPort       = 41000
	defaultBodyLimit      = 16 * 1024
	commentBodyLimit      = 8 * 1024 * 1024
	layoutBodyLimit       = 64 * 1024
	maxServedFileBytes    = 32 * 1024 * 1024
	maxSSEClients         = 16
	sseClientBuffer       = 64
	sseHeartbeatInterval  = 15 * time.Second
	variantInstructionMax = 2000
	systemBoardFile       = "system.html"
	systemBoardWidth      = 1440
	systemBoardHeight     = 1200

	canvasCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-src 'self' http://localhost:* http://127.0.0.1:* https://localhost:* https://127.0.0.1:*; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

var (
	tokenShapeRegex  = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	base64ShapeRegex = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)

	allowedFileTypes = map[string]string{
		".html": "text/html; charset=utf-8",
		".css":  "text/css; charset=utf-8",
		".js":   "text/javascript; charset=utf-8",
		".json": "application/json; charset=utf-8",
		".svg":  "image/svg+xml",
		".png":  "image/png",
		".jpg":  "image/jpeg",
		".jpeg": "image/jpeg",
		".webp": "image/webp",
		".gif":  "image/gif",
	}
)

// DeliveryKind identifies the type of action passed to OnDeliver.
type DeliveryKind string

const (
	DeliveryComment       DeliveryKind = "comment"
	DeliveryCommentEdit   DeliveryKind = "comment_edit"
	DeliveryCommentsBatch DeliveryKind = "comments_batch"
	DeliveryImplement     DeliveryKind = "implement"
	DeliveryVariant       DeliveryKind = "variant"
	DeliveryImplementPart DeliveryKind = "implement_part"
)

// DeliveryMessage describes a comment, handoff, variant, or part delivery
// triggered by the Design Canvas UI.
type DeliveryMessage struct {
	Kind        DeliveryKind
	Slug        string
	File        string
	Comment     *Comment
	Previous    string
	Comments    []Comment
	Instruction string
	Part        *Part
	Text        string
}

// ServerOptions configures a Design Canvas HTTP + SSE server.
type ServerOptions struct {
	DesignRoot   string
	ListenAddr   string
	InitialSlug  string
	RandomToken  func() string
	OnDeliver    func(msg DeliveryMessage) (queued bool, err error)
	PollInterval time.Duration
	Debounce     time.Duration
}

type sseClient struct {
	ch chan string
}

type httpErr struct {
	status int
	reason string
	body   map[string]any
}

func (e *httpErr) Error() string { return e.reason }

// Server is the loopback HTTP + SSE host for the Gentle Design Canvas.
type Server struct {
	designRoot  string
	listenAddr  string
	initialSlug string
	token       string
	base        string
	template    string
	onDeliver   func(msg DeliveryMessage) (queued bool, err error)

	comments *CommentStore
	handoffs *HandoffStore
	parts    *PartsStore
	layouts  *LayoutStore
	watcher  *Watcher

	slugLocksMu sync.Mutex
	slugLocks   map[string]*pathLock

	mu           sync.RWMutex
	port         int
	origin       string
	ownOrigins   map[string]struct{}
	allowedHosts map[string]struct{}
	running      bool
	closing      bool
	httpServer   *http.Server
	closeCh      chan struct{}
	closeDone    chan struct{}
	stopCtx      func() bool
	wg           sync.WaitGroup

	clientsMu sync.Mutex
	clients   map[*sseClient]struct{}
	watchMu   sync.Mutex
}

// NewServer creates and validates a stopped Design Canvas Server.
func NewServer(opts ServerOptions) (*Server, error) {
	if opts.DesignRoot == "" || !filepath.IsAbs(opts.DesignRoot) {
		return nil, errors.New("designRoot must be an absolute path")
	}
	listenAddr := opts.ListenAddr
	if listenAddr == "" {
		listenAddr = defaultListenAddr
	}
	if err := validateLoopbackListenAddr(listenAddr); err != nil {
		return nil, err
	}
	if opts.InitialSlug != "" && !ValidSlug(opts.InitialSlug) {
		return nil, errors.New("initialSlug must be kebab-case")
	}

	var token string
	if opts.RandomToken != nil {
		token = opts.RandomToken()
	} else {
		var err error
		token, err = generateCapabilityToken()
		if err != nil {
			return nil, err
		}
	}
	if !tokenShapeRegex.MatchString(token) {
		return nil, errors.New("token must be 16-128 base64url characters")
	}

	template, err := ReadCanvasIndexHTML()
	if err != nil {
		return nil, err
	}

	s := &Server{
		designRoot:   opts.DesignRoot,
		listenAddr:   listenAddr,
		initialSlug:  opts.InitialSlug,
		token:        token,
		base:         "/" + token + "/",
		template:     template,
		onDeliver:    opts.OnDeliver,
		comments:     NewCommentStore(opts.DesignRoot),
		handoffs:     NewHandoffStore(opts.DesignRoot),
		parts:        NewPartsStore(opts.DesignRoot),
		layouts:      NewLayoutStore(opts.DesignRoot),
		slugLocks:    make(map[string]*pathLock),
		ownOrigins:   make(map[string]struct{}),
		allowedHosts: make(map[string]struct{}),
		closeDone:    make(chan struct{}),
		clients:      make(map[*sseClient]struct{}),
	}

	var watchOpts []WatcherOption
	if opts.PollInterval > 0 || opts.Debounce > 0 {
		watchOpts = append(watchOpts, WithWatcherIntervals(opts.PollInterval, opts.Debounce))
	}
	s.watcher = NewWatcher(opts.DesignRoot, func(ev ChangeEvent) {
		payload, err := json.Marshal(ev)
		if err != nil {
			return
		}
		s.broadcast(fmt.Sprintf("event: change\ndata: %s\n\n", payload))
	}, watchOpts...)

	return s, nil
}

// NewTestHandler creates a Server configured for direct in-process testing
// via httptest.NewRecorder() without opening a TCP socket.
func NewTestHandler(opts ServerOptions, port int) (*Server, http.Handler, error) {
	s, err := NewServer(opts)
	if err != nil {
		return nil, nil, err
	}
	if port <= 0 {
		if _, pStr, perr := net.SplitHostPort(s.listenAddr); perr == nil {
			if parsed, convErr := strconv.Atoi(pStr); convErr == nil && parsed > 0 {
				port = parsed
			}
		}
	}
	if port <= 0 {
		port = defaultTestPort
	}
	s.mu.Lock()
	s.configureBoundPortLocked("127.0.0.1", port)
	s.closeCh = make(chan struct{})
	s.mu.Unlock()
	return s, s.Handler(), nil
}

func validateLoopbackListenAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 0 || p > 65535 {
		return fmt.Errorf("invalid listen port in %q", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen address %q must be loopback (e.g. 127.0.0.1:0)", addr)
	}
	return nil
}

func generateCapabilityToken() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func (s *Server) configureBoundPortLocked(bindHost string, port int) {
	s.port = port
	if strings.Contains(bindHost, ":") && !strings.HasPrefix(bindHost, "[") {
		bindHost = "[" + bindHost + "]"
	}
	if bindHost == "" {
		bindHost = "127.0.0.1"
	}
	s.origin = fmt.Sprintf("http://%s:%d", bindHost, port)
	s.ownOrigins = map[string]struct{}{
		fmt.Sprintf("http://127.0.0.1:%d", port): {},
		fmt.Sprintf("http://localhost:%d", port): {},
		s.origin:                                 {},
	}
	s.allowedHosts = map[string]struct{}{
		fmt.Sprintf("127.0.0.1:%d", port): {},
		fmt.Sprintf("localhost:%d", port): {},
		fmt.Sprintf("%s:%d", bindHost, port): {},
	}
}

// Handler returns the HTTP handler enforcing all security and API contracts.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

// Token returns the server's per-instance random capability token.
func (s *Server) Token() string {
	return s.token
}

// Port returns the bound TCP port (or test port), or 0 if not yet configured.
func (s *Server) Port() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.port
}

// Running reports whether the HTTP server is currently running.
func (s *Server) Running() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running
}

// WatcherRunning reports whether the background filesystem poller is active.
func (s *Server) WatcherRunning() bool {
	return s.watcher.Running()
}

// ConnectedClients returns the number of active SSE subscribers.
func (s *Server) ConnectedClients() int {
	s.clientsMu.Lock()
	defer s.clientsMu.Unlock()
	return len(s.clients)
}

// URL returns the capability-tokenized canvas URL for slug (or base URL when empty).
func (s *Server) URL(slug string) string {
	s.mu.RLock()
	origin := s.origin
	s.mu.RUnlock()
	if origin == "" {
		return ""
	}
	if slug == "" {
		return origin + s.base
	}
	return origin + s.base + "d/" + url.PathEscape(slug) + "/"
}

// Start binds the loopback TCP listener and begins serving HTTP + SSE requests.
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return errors.New("server already running")
	}
	if s.closing {
		s.mu.Unlock()
		return errors.New("server already closed")
	}
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() {
		_ = ln.Close()
		s.mu.Unlock()
		return errors.New("design canvas server is not bound to a loopback address")
	}

	s.configureBoundPortLocked(tcpAddr.IP.String(), tcpAddr.Port)
	closeCh := make(chan struct{})
	s.closeCh = closeCh
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    16 * 1024,
		IdleTimeout:       5 * time.Second,
	}
	s.httpServer = srv
	s.running = true
	s.wg.Add(1)
	s.stopCtx = context.AfterFunc(ctx, func() { _ = s.Close() })
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			// Best-effort state update on unexpected accept error.
			s.mu.Lock()
			s.running = false
			s.mu.Unlock()
		}
	}()

	return nil
}

// Close shuts down the HTTP server, closes all SSE streams, and stops the watcher.
func (s *Server) Close() error {
	s.mu.Lock()
	closeDone := s.closeDone
	if s.closing {
		s.mu.Unlock()
		if closeDone != nil {
			<-closeDone
		}
		return nil
	}
	s.closing = true
	s.running = false
	closeCh := s.closeCh
	srv := s.httpServer
	stopCtx := s.stopCtx
	s.stopCtx = nil
	s.mu.Unlock()

	if closeDone != nil {
		defer close(closeDone)
	}
	if stopCtx != nil {
		stopCtx()
	}
	if closeCh != nil {
		close(closeCh)
	}

	s.watchMu.Lock()
	s.watcher.Stop()
	s.watchMu.Unlock()

	var shutdownErr error
	if srv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		shutdownErr = srv.Shutdown(shutCtx)
		cancel()
		if shutdownErr != nil {
			_ = srv.Close()
		}
	}

	s.wg.Wait()
	return shutdownErr
}

// Show broadcasts an SSE `show` event to all connected canvas pages.
// An empty slug targets the system-only view (`{"slug":null}`).
func (s *Server) Show(slug string) int {
	if slug != "" && !ValidSlug(slug) {
		return 0
	}
	s.mu.RLock()
	closing := s.closing
	s.mu.RUnlock()
	if closing {
		return 0
	}

	var slugPtr *string
	if slug != "" {
		cp := slug
		slugPtr = &cp
	}
	payload, err := json.Marshal(struct {
		Slug *string `json:"slug"`
	}{Slug: slugPtr})
	if err != nil {
		return 0
	}
	return s.broadcast(fmt.Sprintf("event: show\ndata: %s\n\n", payload))
}

func (s *Server) broadcast(chunk string) int {
	s.clientsMu.Lock()
	defer s.clientsMu.Unlock()
	for client := range s.clients {
		select {
		case client.ch <- chunk:
		default:
		}
	}
	return len(s.clients)
}

func (s *Server) exclusive(slug string, fn func() error) error {
	s.slugLocksMu.Lock()
	pl, ok := s.slugLocks[slug]
	if !ok {
		pl = &pathLock{}
		s.slugLocks[slug] = pl
	}
	pl.refs++
	s.slugLocksMu.Unlock()

	defer func() {
		s.slugLocksMu.Lock()
		pl.refs--
		if pl.refs == 0 && s.slugLocks[slug] == pl {
			delete(s.slugLocks, slug)
		}
		s.slugLocksMu.Unlock()
	}()

	pl.mu.Lock()
	defer pl.mu.Unlock()
	return fn()
}

func setBaseHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func writeJSON(w http.ResponseWriter, status int, body any, extra map[string]string) {
	payload, err := json.Marshal(body)
	if err != nil {
		status = http.StatusInternalServerError
		payload = []byte(`{"error":"internal"}`)
	}
	h := w.Header()
	setBaseHeaders(h)
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Type", "application/json; charset=utf-8")
	for k, v := range extra {
		h.Set(k, v)
	}
	h.Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

func writeBytesSameOrigin(w http.ResponseWriter, status int, contentType string, payload []byte, extra map[string]string) {
	h := w.Header()
	setBaseHeaders(h)
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Type", contentType)
	for k, v := range extra {
		h.Set(k, v)
	}
	h.Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

// writeRawArtboard sends 200 without Cross-Origin-Resource-Policy so opaque-origin
// sandboxed artboards can load their own subresources.
func writeRawArtboard(w http.ResponseWriter, contentType string, payload []byte, extra map[string]string) {
	h := w.Header()
	setBaseHeaders(h)
	h.Set("Content-Type", contentType)
	for k, v := range extra {
		h.Set(k, v)
	}
	h.Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func (s *Server) writeHTTPError(w http.ResponseWriter, err error) {
	var herr *httpErr
	if errors.As(err, &herr) {
		body := herr.body
		if body == nil {
			if herr.status == http.StatusUnprocessableEntity {
				body = map[string]any{"error": "invalid-manifest", "reason": herr.reason}
			} else {
				body = map[string]any{"error": herr.reason}
			}
		}
		var extra map[string]string
		if herr.status == http.StatusRequestEntityTooLarge {
			extra = map[string]string{"Connection": "close"}
		}
		writeJSON(w, herr.status, body, extra)
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal"}, nil)
}

func sameToken(expected, candidate string) bool {
	if len(expected) != len(candidate) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

func rawRequestPath(r *http.Request) string {
	if r.RequestURI != "" {
		raw := r.RequestURI
		if idx := strings.IndexByte(raw, '?'); idx >= 0 {
			raw = raw[:idx]
		}
		if idx := strings.IndexByte(raw, '#'); idx >= 0 {
			raw = raw[:idx]
		}
		return raw
	}
	if r.URL != nil {
		return r.URL.EscapedPath()
	}
	return ""
}

func decodeSegment(raw string) (string, bool, error) {
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return "", false, &httpErr{status: http.StatusBadRequest, reason: "malformed-url"}
	}
	if !SafeSegment(decoded) {
		return "", false, nil
	}
	return decoded, true, nil
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	port := s.port
	allowedHosts := s.allowedHosts
	ownOrigins := s.ownOrigins
	s.mu.RUnlock()

	if _, ok := allowedHosts[r.Host]; !ok || port == 0 {
		writeJSON(w, http.StatusMisdirectedRequest, map[string]any{"error": "misdirected"}, nil)
		return
	}

	rawPath := rawRequestPath(r)
	if !strings.HasPrefix(rawPath, "/") {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not-found"}, nil)
		return
	}
	parts := strings.Split(rawPath, "/")
	if len(parts) < 3 || !sameToken(s.token, parts[1]) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not-found"}, nil)
		return
	}
	rest := parts[2:]

	postHandler, err := s.matchPostRoute(rest)
	if err != nil {
		s.writeHTTPError(w, err)
		return
	}
	getHandler, err := s.matchGetRoute(rest)
	if err != nil {
		s.writeHTTPError(w, err)
		return
	}

	if postHandler == nil && getHandler == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not-found"}, nil)
		return
	}

	method := r.Method
	if method == "" {
		method = http.MethodGet
	}

	isPOST := method == http.MethodPost && postHandler != nil
	isGET := method == http.MethodGet && getHandler != nil
	if !isPOST && !isGET {
		var allow []string
		if getHandler != nil {
			allow = append(allow, http.MethodGet)
		}
		if postHandler != nil {
			allow = append(allow, http.MethodPost)
		}
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method-not-allowed"}, map[string]string{
			"Allow": strings.Join(allow, ", "),
		})
		return
	}

	if isPOST {
		origins := r.Header["Origin"]
		if len(origins) != 1 {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"}, nil)
			return
		}
		if _, ok := ownOrigins[origins[0]]; !ok {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"}, nil)
			return
		}
		if len(r.Header["Content-Type"]) != 1 || mediaTypeOf(r) != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "unsupported-media-type"}, nil)
			return
		}
		if err := postHandler(w, r); err != nil {
			s.writeHTTPError(w, err)
		}
		return
	}

	originVals, hasOrigin := r.Header["Origin"]
	artboardSubresource := rest[0] == "files" ||
		(len(rest) == 1 && rest[0] == systemBoardFile) ||
		(len(rest) == 2 && rest[0] == "assets" && rest[1] == "inspector.js")
	trusted := !hasOrigin
	if !trusted && len(originVals) == 1 {
		reqOrigin := originVals[0]
		if _, ok := ownOrigins[reqOrigin]; ok {
			trusted = true
		} else if reqOrigin == "null" && artboardSubresource {
			trusted = true
		}
	}
	if !trusted {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"}, nil)
		return
	}

	if err := getHandler(w, r); err != nil {
		s.writeHTTPError(w, err)
	}
}

type routeHandler func(w http.ResponseWriter, r *http.Request) error

func (s *Server) matchPostRoute(rest []string) (routeHandler, error) {
	if len(rest) == 2 && rest[0] == "api" && rest[1] == "comments" {
		return s.handleReceiveComment, nil
	}
	if len(rest) == 4 && rest[0] == "api" && rest[1] == "designs" {
		slug, ok, err := decodeSegment(rest[2])
		if err != nil {
			return nil, err
		}
		if !ok || !ValidSlug(slug) {
			return nil, nil
		}
		switch rest[3] {
		case "implement":
			return func(w http.ResponseWriter, r *http.Request) error { return s.handleImplement(w, r, slug) }, nil
		case "variant":
			return func(w http.ResponseWriter, r *http.Request) error { return s.handleVariant(w, r, slug) }, nil
		case "implement-part":
			return func(w http.ResponseWriter, r *http.Request) error { return s.handleImplementPart(w, r, slug) }, nil
		case "layout":
			return func(w http.ResponseWriter, r *http.Request) error { return s.handleSaveLayout(w, r, slug) }, nil
		}
	}
	if len(rest) == 5 && rest[0] == "api" && rest[1] == "designs" && rest[3] == "parts" && rest[4] == "remove" {
		slug, ok, err := decodeSegment(rest[2])
		if err != nil {
			return nil, err
		}
		if !ok || !ValidSlug(slug) {
			return nil, nil
		}
		return func(w http.ResponseWriter, r *http.Request) error { return s.handleRemovePart(w, r, slug) }, nil
	}
	if len(rest) >= 5 && rest[0] == "api" && rest[1] == "designs" && rest[3] == "comments" {
		slug, ok, err := decodeSegment(rest[2])
		if err != nil {
			return nil, err
		}
		if !ok || !ValidSlug(slug) {
			return nil, nil
		}
		if len(rest) == 5 && rest[4] == "send-all" {
			return func(w http.ResponseWriter, r *http.Request) error { return s.handleSendAll(w, r, slug) }, nil
		}
		if len(rest) == 6 && (rest[5] == "status" || rest[5] == "text") {
			id, ok, err := decodeSegment(rest[4])
			if err != nil {
				return nil, err
			}
			if !ok || !ValidCommentID(id) {
				return nil, nil
			}
			if rest[5] == "status" {
				return func(w http.ResponseWriter, r *http.Request) error { return s.handleChangeCommentStatus(w, r, slug, id) }, nil
			}
			return func(w http.ResponseWriter, r *http.Request) error { return s.handleChangeCommentText(w, r, slug, id) }, nil
		}
	}
	return nil, nil
}

func (s *Server) matchGetRoute(rest []string) (routeHandler, error) {
	head := rest[0]
	tail := rest[1:]

	if len(rest) == 1 && head == "" {
		return func(w http.ResponseWriter, r *http.Request) error { return s.handleCanvasPage(w, nil) }, nil
	}
	if head == "d" && len(tail) == 2 && tail[1] == "" {
		slug, ok, err := decodeSegment(tail[0])
		if err != nil {
			return nil, err
		}
		if !ok || !ValidSlug(slug) {
			return nil, nil
		}
		return func(w http.ResponseWriter, r *http.Request) error { return s.handleCanvasPage(w, &slug) }, nil
	}
	if head == "assets" && len(tail) == 1 {
		name, ok, err := decodeSegment(tail[0])
		if err != nil {
			return nil, err
		}
		if !ok {
			return func(w http.ResponseWriter, r *http.Request) error {
				return &httpErr{status: http.StatusNotFound, reason: "not-found"}
			}, nil
		}
		return func(w http.ResponseWriter, r *http.Request) error { return s.handleServeAsset(w, name) }, nil
	}
	if head == "events" && len(tail) == 0 {
		return s.handleEvents, nil
	}
	if head == systemBoardFile && len(tail) == 0 {
		return s.handleServeSystem, nil
	}
	if head == "api" && len(tail) == 1 && tail[0] == "system" {
		return func(w http.ResponseWriter, r *http.Request) error {
			_, exists := resolveSystemBoard(s.designRoot)
			writeJSON(w, http.StatusOK, map[string]any{
				"exists": exists,
				"file":   systemBoardFile,
				"width":  systemBoardWidth,
				"height": systemBoardHeight,
			}, nil)
			return nil
		}, nil
	}
	if head == "api" && len(tail) == 2 && tail[0] == "system" && tail[1] == "tokens" {
		return func(w http.ResponseWriter, r *http.Request) error {
			res, err := ParseSystemTokens(s.designRoot)
			if err != nil {
				return err
			}
			writeJSON(w, http.StatusOK, res, nil)
			return nil
		}, nil
	}
	if head == "api" && len(tail) >= 1 && tail[0] == "designs" {
		if len(tail) == 1 {
			return func(w http.ResponseWriter, r *http.Request) error {
				list, err := ListDesigns(s.designRoot)
				if err != nil {
					return err
				}
				writeJSON(w, http.StatusOK, map[string]any{"designs": list}, nil)
				return nil
			}, nil
		}
		slug, ok, err := decodeSegment(tail[1])
		if err != nil {
			return nil, err
		}
		if !ok || !ValidSlug(slug) {
			return nil, nil
		}
		if len(tail) == 2 {
			return func(w http.ResponseWriter, r *http.Request) error {
				m, err := ReadDesignManifest(s.designRoot, slug)
				if err != nil {
					return mapDesignError(err, "invalid-manifest")
				}
				writeJSON(w, http.StatusOK, m, nil)
				return nil
			}, nil
		}
		if len(tail) == 3 {
			switch tail[2] {
			case "comments":
				return func(w http.ResponseWriter, r *http.Request) error {
					doc, err := s.comments.Read(slug)
					if err != nil {
						return mapCommentError(err)
					}
					writeJSON(w, http.StatusOK, doc, nil)
					return nil
				}, nil
			case "handoffs":
				return func(w http.ResponseWriter, r *http.Request) error {
					doc, err := s.handoffs.Read(slug)
					if err != nil {
						return mapHandoffError(err)
					}
					writeJSON(w, http.StatusOK, doc, nil)
					return nil
				}, nil
			case "parts":
				return func(w http.ResponseWriter, r *http.Request) error {
					doc, err := s.parts.Read(slug)
					if err != nil {
						return mapPartError(err)
					}
					writeJSON(w, http.StatusOK, doc, nil)
					return nil
				}, nil
			case "layout":
				return func(w http.ResponseWriter, r *http.Request) error {
					layout, err := s.layouts.Read(slug)
					if err != nil {
						return mapLayoutError(err)
					}
					writeJSON(w, http.StatusOK, map[string]any{"layout": layout}, nil)
					return nil
				}, nil
			}
		}
		if len(tail) == 5 && tail[2] == "comments" && tail[4] == "screenshot" {
			id, ok, err := decodeSegment(tail[3])
			if err != nil {
				return nil, err
			}
			if !ok || !ValidCommentID(id) {
				return nil, nil
			}
			return func(w http.ResponseWriter, r *http.Request) error {
				return s.handleServeScreenshot(w, slug, id)
			}, nil
		}
	}
	if head == "files" && len(tail) >= 2 {
		slug, ok, err := decodeSegment(tail[0])
		if err != nil {
			return nil, err
		}
		if !ok || !ValidSlug(slug) {
			return nil, nil
		}
		segments := make([]string, 0, len(tail)-1)
		for _, rawSeg := range tail[1:] {
			seg, ok, err := decodeSegment(rawSeg)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, nil
			}
			segments = append(segments, seg)
		}
		return func(w http.ResponseWriter, r *http.Request) error {
			return s.handleServeFile(w, r, slug, segments)
		}, nil
	}
	return nil, nil
}

func mediaTypeOf(r *http.Request) string {
	cts := r.Header["Content-Type"]
	if len(cts) != 1 {
		return ""
	}
	ct := cts[0]
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = ct[:idx]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func readBodyLimited(r *http.Request, limit int64) ([]byte, error) {
	if r.ContentLength > limit {
		return nil, &httpErr{status: http.StatusRequestEntityTooLarge, reason: "body-too-large"}
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, &httpErr{status: http.StatusBadRequest, reason: "invalid-body"}
	}
	if int64(len(data)) > limit {
		return nil, &httpErr{status: http.StatusRequestEntityTooLarge, reason: "body-too-large"}
	}
	return data, nil
}

func readJSONObjectBody(r *http.Request, allowEmpty bool, limit int64) (map[string]any, []byte, error) {
	raw, err := readBodyLimited(r, limit)
	if err != nil {
		return nil, nil, err
	}
	if allowEmpty && len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, raw, nil
	}
	var syntaxCheck any
	if err := json.Unmarshal(raw, &syntaxCheck); err != nil {
		return nil, nil, &httpErr{status: http.StatusBadRequest, reason: "invalid-json"}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, nil, &httpErr{status: http.StatusBadRequest, reason: "invalid-json"}
	}
	obj, ok := val.(map[string]any)
	if !ok || obj == nil {
		return nil, nil, &httpErr{status: http.StatusBadRequest, reason: "invalid-body"}
	}
	return obj, raw, nil
}

func escapeHTMLAttr(v string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&#39;",
	)
	return r.Replace(v)
}

func scriptJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	s := string(b)
	s = strings.ReplaceAll(s, "\u2028", `\u2028`)
	s = strings.ReplaceAll(s, "\u2029", `\u2029`)
	return s, nil
}

func inspectorTag(base string) string {
	return `<script src="` + escapeHTMLAttr(base) + `assets/inspector.js"></script>`
}

func asciiLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func lastIndexASCIIFold(s, target string) int {
	n := len(target)
	if n == 0 {
		return len(s)
	}
	if len(s) < n {
		return -1
	}
	for i := len(s) - n; i >= 0; i-- {
		match := true
		for j := 0; j < n; j++ {
			if asciiLower(s[i+j]) != asciiLower(target[j]) {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// InjectInspector inserts the inspector script tag immediately before the last
// </body> (ASCII case-insensitive, byte-preserving) or appends it when absent.
func InjectInspector(html, base string) string {
	tag := inspectorTag(base)
	idx := lastIndexASCIIFold(html, "</body>")
	if idx == -1 {
		return html + tag
	}
	return html[:idx] + tag + html[idx:]
}

func (s *Server) artboardCSP(host string) string {
	s.mu.RLock()
	port := s.port
	s.mu.RUnlock()
	return fmt.Sprintf(
		"sandbox allow-scripts; default-src 'self' http://%s 'unsafe-inline' data: blob:; connect-src 'none'; frame-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors http://127.0.0.1:%d http://localhost:%d",
		host, port, port,
	)
}

func (s *Server) deliveryConfig() map[string]bool {
	enabled := s.onDeliver != nil
	return map[string]bool{
		"comment":   true,
		"batch":     enabled,
		"implement": enabled,
		"variant":   enabled,
		"part":      enabled,
	}
}

func (s *Server) handleCanvasPage(w http.ResponseWriter, slug *string) error {
	cfg := map[string]any{
		"base":     s.base,
		"slug":     slug,
		"delivery": s.deliveryConfig(),
	}
	cfgJSON, err := scriptJSON(cfg)
	if err != nil {
		return err
	}
	html := strings.ReplaceAll(s.template, "{{BASE}}", escapeHTMLAttr(s.base))
	html = strings.Replace(html, "{{CONFIG}}", cfgJSON, 1)
	writeBytesSameOrigin(w, http.StatusOK, "text/html; charset=utf-8", []byte(html), map[string]string{
		"Content-Security-Policy": canvasCSP,
	})
	return nil
}

func (s *Server) handleServeAsset(w http.ResponseWriter, name string) error {
	data, contentType, err := ReadCanvasAsset(name)
	if err != nil {
		var derr *Error
		if errors.As(err, &derr) && derr.Code == "not-found" {
			return &httpErr{status: http.StatusNotFound, reason: "not-found"}
		}
		return err
	}
	if name == "inspector.js" {
		writeRawArtboard(w, contentType, data, nil)
		return nil
	}
	writeBytesSameOrigin(w, http.StatusOK, contentType, data, nil)
	return nil
}

func resolveSystemBoard(designRoot string) (string, bool) {
	absRoot, err := filepath.Abs(designRoot)
	if err != nil {
		return "", false
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", false
	}
	target, err := filepath.EvalSymlinks(filepath.Join(realRoot, systemBoardFile))
	if err != nil || !Within(realRoot, target) || target == realRoot {
		return "", false
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	if strings.ToLower(filepath.Ext(target)) != ".html" {
		return "", false
	}
	return target, true
}

func (s *Server) handleServeFile(w http.ResponseWriter, r *http.Request, slug string, segments []string) error {
	last := segments[len(segments)-1]
	contentType, ok := allowedFileTypes[strings.ToLower(filepath.Ext(last))]
	if !ok {
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	}
	target, err := ResolveInsideDesign(s.designRoot, slug, segments...)
	if err != nil {
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	}
	resolvedType, ok := allowedFileTypes[strings.ToLower(filepath.Ext(target))]
	if !ok || resolvedType != contentType {
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	}
	return s.serveResolvedFile(w, r, target, contentType)
}

func (s *Server) handleServeSystem(w http.ResponseWriter, r *http.Request) error {
	target, ok := resolveSystemBoard(s.designRoot)
	if !ok {
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	}
	return s.serveResolvedFile(w, r, target, allowedFileTypes[".html"])
}

func (s *Server) serveResolvedFile(w http.ResponseWriter, r *http.Request, target, contentType string) error {
	linfo, err := os.Lstat(target)
	if err != nil {
		if isMissingErr(err) {
			return &httpErr{status: http.StatusNotFound, reason: "not-found"}
		}
		return err
	}
	if !linfo.Mode().IsRegular() {
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	}

	f, err := os.Open(target)
	if err != nil {
		if isMissingErr(err) {
			return &httpErr{status: http.StatusNotFound, reason: "not-found"}
		}
		return err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	}
	if info.Size() > maxServedFileBytes {
		return &httpErr{status: http.StatusRequestEntityTooLarge, reason: "file-too-large"}
	}
	content, err := io.ReadAll(io.LimitReader(f, maxServedFileBytes+1))
	if err != nil {
		return err
	}
	if int64(len(content)) > maxServedFileBytes {
		return &httpErr{status: http.StatusRequestEntityTooLarge, reason: "file-too-large"}
	}
	if strings.HasPrefix(contentType, "text/html") {
		content = []byte(InjectInspector(string(content), s.base))
	}
	writeRawArtboard(w, contentType, content, map[string]string{
		"Content-Security-Policy": s.artboardCSP(r.Host),
	})
	return nil
}

func (s *Server) handleServeScreenshot(w http.ResponseWriter, slug, id string) error {
	shot, err := s.comments.ReadScreenshot(slug, id)
	if err != nil {
		return mapCommentError(err)
	}
	if shot == nil {
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	}
	writeBytesSameOrigin(w, http.StatusOK, shot.MIMEType, shot.Data, nil)
	return nil
}

func (s *Server) handleReceiveComment(w http.ResponseWriter, r *http.Request) error {
	body, raw, err := readJSONObjectBody(r, false, commentBodyLimit)
	if err != nil {
		return err
	}

	var shotChars int
	if rawShot, has := body["screenshot"]; has && rawShot != nil {
		if shotObj, ok := rawShot.(map[string]any); ok {
			if dataStr, ok := shotObj["data"].(string); ok {
				shotChars = len(dataStr)
			}
		}
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-json"}
	}
	if compact.Len()-shotChars > defaultBodyLimit {
		return &httpErr{status: http.StatusRequestEntityTooLarge, reason: "body-too-large"}
	}

	mode := "send"
	if rawMode, has := body["mode"]; has {
		m, ok := rawMode.(string)
		if !ok || (m != "send" && m != "collect") {
			return &httpErr{status: http.StatusBadRequest, reason: "invalid-mode"}
		}
		mode = m
	}

	slug, ok := body["slug"].(string)
	if !ok || !ValidSlug(slug) {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-slug"}
	}

	fileRaw, ok := body["file"].(string)
	if !ok {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-file"}
	}
	segs, ok := RelativeSegments(fileRaw)
	if !ok || strings.ToLower(filepath.Ext(segs[len(segs)-1])) != ".html" {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-file"}
	}

	commentRaw, ok := body["comment"].(string)
	if !ok {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-comment"}
	}
	commentText := normalizeNewlinesTrim(commentRaw)
	if l := utf16Len(commentText); l < 1 || l > MaxCommentLength {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-comment"}
	}

	selectorRaw, ok := body["selector"].(string)
	if !ok {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-selector"}
	}
	selector := collapseWhitespace(selectorRaw)
	if l := utf16Len(selector); l < 1 || l > MaxSelectorLength {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-selector"}
	}

	var excerpt string
	if rawExc, has := body["excerpt"]; has {
		sExc, ok := rawExc.(string)
		if !ok {
			return &httpErr{status: http.StatusBadRequest, reason: "invalid-excerpt"}
		}
		excerpt = strings.TrimSpace(truncateUTF16(collapseWhitespace(sExc), MaxExcerptLength))
	}

	target, err := ResolveInsideDesign(s.designRoot, slug, segs...)
	if err != nil {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-file"}
	}
	tInfo, err := os.Stat(target)
	if err != nil || !tInfo.Mode().IsRegular() || strings.ToLower(filepath.Ext(target)) != ".html" {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-file"}
	}

	shotInput, err := parseScreenshotInput(body)
	if err != nil {
		return err
	}
	vpInput, err := parseViewportInput(body)
	if err != nil {
		return err
	}

	input := CommentInput{
		File:       strings.Join(segs, "/"),
		Selector:   selector,
		Excerpt:    excerpt,
		Comment:    commentText,
		Screenshot: shotInput,
		Viewport:   vpInput,
	}

	addComment := func() (*Comment, error) {
		created, err := s.comments.Add(slug, input)
		if err != nil {
			var derr *Error
			if shotInput != nil && errors.As(err, &derr) && derr.Code == "invalid-input" {
				return nil, &httpErr{
					status: http.StatusBadRequest,
					reason: "invalid-screenshot",
					body:   map[string]any{"error": "invalid-screenshot", "reason": derr.Message},
				}
			}
			return nil, mapCommentError(err)
		}
		return created, nil
	}

	if mode == "collect" || s.onDeliver == nil {
		created, err := addComment()
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"ok":   true,
			"id":   created.ID,
			"sent": false,
		}, nil)
		return nil
	}

	return s.exclusive(slug, func() error {
		created, err := addComment()
		if err != nil {
			return err
		}
		msg := DeliveryMessage{
			Kind:    DeliveryComment,
			Slug:    slug,
			File:    created.File,
			Comment: created,
			Text:    formatSingleCommentPrompt(slug, *created, ""),
		}
		if _, err := s.onDeliver(msg); err != nil {
			return &httpErr{
				status: http.StatusInternalServerError,
				reason: "delivery-failed",
				body: map[string]any{
					"error": "delivery-failed",
					"id":    created.ID,
					"saved": true,
					"sent":  false,
				},
			}
		}
		if _, err := s.comments.MarkSent(slug, []string{created.ID}); err != nil {
			return mapCommentError(err)
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"ok":   true,
			"id":   created.ID,
			"sent": true,
		}, nil)
		return nil
	})
}

func parseScreenshotInput(body map[string]any) (*ScreenshotInput, error) {
	raw, has := body["screenshot"]
	if !has {
		return nil, nil
	}
	invalid := func(reason string) error {
		return &httpErr{
			status: http.StatusBadRequest,
			reason: "invalid-screenshot",
			body:   map[string]any{"error": "invalid-screenshot", "reason": reason},
		}
	}
	obj, ok := raw.(map[string]any)
	if !ok || obj == nil {
		return nil, invalid("screenshot must be an object with mimeType and data")
	}
	mimeType, _ := obj["mimeType"].(string)
	if _, ok := screenshotTypes[mimeType]; !ok {
		return nil, invalid("screenshot must be a PNG, JPEG, WebP or GIF image")
	}
	dataStr, ok := obj["data"].(string)
	if !ok || len(dataStr) == 0 || len(dataStr)%4 != 0 || !base64ShapeRegex.MatchString(dataStr) {
		return nil, invalid("screenshot data must be base64")
	}
	decoded, err := base64.StdEncoding.DecodeString(dataStr)
	if err != nil {
		return nil, invalid("screenshot data must be base64")
	}
	if len(decoded) > MaxScreenshotBytes {
		return nil, invalid(fmt.Sprintf("screenshot must be at most %d bytes", MaxScreenshotBytes))
	}
	return &ScreenshotInput{MIMEType: mimeType, Data: decoded}, nil
}

func parseViewportInput(body map[string]any) (*Viewport, error) {
	raw, has := body["viewport"]
	if !has {
		return nil, nil
	}
	invalid := func(reason string) error {
		return &httpErr{
			status: http.StatusBadRequest,
			reason: "invalid-viewport",
			body:   map[string]any{"error": "invalid-viewport", "reason": reason},
		}
	}
	obj, ok := raw.(map[string]any)
	if !ok || obj == nil {
		return nil, invalid("viewport must be an object with width and height")
	}
	w, okW := strictJSONInt(obj["width"])
	h, okH := strictJSONInt(obj["height"])
	if !okW || !okH {
		return nil, invalid("viewport width and height must be integers")
	}
	vp := Viewport{Width: w, Height: h}
	if err := ValidateViewport(vp); err != nil {
		return nil, invalid(err.Error())
	}
	return &vp, nil
}

func (s *Server) handleSendAll(w http.ResponseWriter, r *http.Request, slug string) error {
	if _, _, err := readJSONObjectBody(r, true, defaultBodyLimit); err != nil {
		return err
	}
	return s.exclusive(slug, func() error {
		open, err := s.comments.ListOpen(slug, "")
		if err != nil {
			return mapCommentError(err)
		}
		var unsent []Comment
		var ids []string
		for _, c := range open {
			if c.SentAt == nil {
				unsent = append(unsent, c)
				ids = append(ids, c.ID)
			}
		}
		if len(unsent) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":   true,
				"sent": 0,
				"ids":  []string{},
			}, nil)
			return nil
		}
		if s.onDeliver == nil {
			return &httpErr{status: http.StatusNotImplemented, reason: "batch-delivery-unavailable"}
		}
		msg := DeliveryMessage{
			Kind:     DeliveryCommentsBatch,
			Slug:     slug,
			Comments: unsent,
			Text:     formatBatchCommentsPrompt(slug, unsent),
		}
		if _, err := s.onDeliver(msg); err != nil {
			return &httpErr{
				status: http.StatusInternalServerError,
				reason: "delivery-failed",
				body: map[string]any{
					"error": "delivery-failed",
					"ids":   ids,
					"saved": true,
					"sent":  false,
				},
			}
		}
		if _, err := s.comments.MarkSent(slug, ids); err != nil {
			return mapCommentError(err)
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"ok":   true,
			"sent": len(ids),
			"ids":  ids,
		}, nil)
		return nil
	})
}

func (s *Server) handleChangeCommentStatus(w http.ResponseWriter, r *http.Request, slug, id string) error {
	body, _, err := readJSONObjectBody(r, false, defaultBodyLimit)
	if err != nil {
		return err
	}
	status, _ := body["status"].(string)
	if status != "open" && status != "resolved" {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-status"}
	}
	updated, err := s.comments.SetStatus(slug, id, status)
	if err != nil {
		return mapCommentError(err)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"comment": updated,
	}, nil)
	return nil
}

func (s *Server) handleChangeCommentText(w http.ResponseWriter, r *http.Request, slug, id string) error {
	body, _, err := readJSONObjectBody(r, false, defaultBodyLimit)
	if err != nil {
		return err
	}
	rawText, ok := body["comment"].(string)
	if !ok {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-comment"}
	}
	text := normalizeNewlinesTrim(rawText)
	if l := utf16Len(text); l < 1 || l > MaxCommentLength {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-comment"}
	}
	return s.exclusive(slug, func() error {
		updated, prev, err := s.comments.SetText(slug, id, text)
		if err != nil {
			return mapCommentError(err)
		}
		if updated.SentAt == nil || prev == updated.Comment || s.onDeliver == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"comment": updated,
				"sent":    false,
			}, nil)
			return nil
		}
		msg := DeliveryMessage{
			Kind:     DeliveryCommentEdit,
			Slug:     slug,
			File:     updated.File,
			Comment:  updated,
			Previous: prev,
			Text:     formatSingleCommentPrompt(slug, *updated, prev),
		}
		if _, err := s.onDeliver(msg); err != nil {
			return &httpErr{
				status: http.StatusInternalServerError,
				reason: "edit-not-delivered",
				body: map[string]any{
					"error": "edit-not-delivered",
					"id":    id,
					"saved": true,
					"sent":  false,
				},
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"comment": updated,
			"sent":    true,
		}, nil)
		return nil
	})
}

func manifestHasArtboard(m *DesignManifest, file string) bool {
	for _, ab := range m.Artboards {
		if ab.File == file {
			return true
		}
	}
	return false
}

func (s *Server) handleImplement(w http.ResponseWriter, r *http.Request, slug string) error {
	body, _, err := readJSONObjectBody(r, false, defaultBodyLimit)
	if err != nil {
		return err
	}
	fileRaw, _ := body["file"].(string)
	segs, ok := RelativeSegments(fileRaw)
	if !ok {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-file"}
	}
	file := strings.Join(segs, "/")
	manifest, err := ReadDesignManifest(s.designRoot, slug)
	if err != nil {
		return mapDesignError(err, "invalid-manifest")
	}
	if !manifestHasArtboard(manifest, file) {
		return &httpErr{
			status: http.StatusBadRequest,
			reason: "invalid-file",
			body:   map[string]any{"error": "invalid-file", "reason": fmt.Sprintf("%s is not an artboard of design/%s", file, slug)},
		}
	}

	sent, err := s.handoffs.MarkSent(slug, file, false, manifest.Feature)
	if err != nil {
		return mapHandoffError(err)
	}
	if s.onDeliver == nil {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"ok":     true,
			"slug":   slug,
			"file":   file,
			"queued": false,
		}, nil)
		return nil
	}

	queued, err := s.onDeliver(DeliveryMessage{
		Kind: DeliveryImplement,
		Slug: slug,
		File: file,
	})
	if err != nil {
		_, _ = s.handoffs.RevertSent(slug, sent)
		return &httpErr{
			status: http.StatusInternalServerError,
			reason: "delivery-failed",
			body: map[string]any{
				"error":  "delivery-failed",
				"slug":   slug,
				"file":   file,
				"reason": err.Error(),
			},
		}
	}
	if queued {
		_, _ = s.handoffs.MarkQueued(slug, sent)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":     true,
		"slug":   slug,
		"file":   file,
		"queued": queued,
	}, nil)
	return nil
}

func (s *Server) handleVariant(w http.ResponseWriter, r *http.Request, slug string) error {
	body, _, err := readJSONObjectBody(r, false, defaultBodyLimit)
	if err != nil {
		return err
	}
	if s.onDeliver == nil {
		return &httpErr{status: http.StatusNotImplemented, reason: "variant-unavailable"}
	}
	fileRaw, _ := body["file"].(string)
	segs, ok := RelativeSegments(fileRaw)
	if !ok {
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-file"}
	}
	file := strings.Join(segs, "/")
	manifest, err := ReadDesignManifest(s.designRoot, slug)
	if err != nil {
		return mapDesignError(err, "invalid-manifest")
	}
	if !manifestHasArtboard(manifest, file) {
		return &httpErr{
			status: http.StatusBadRequest,
			reason: "invalid-file",
			body:   map[string]any{"error": "invalid-file", "reason": fmt.Sprintf("%s is not an artboard of design/%s", file, slug)},
		}
	}
	rawInstr, _ := body["instruction"].(string)
	instruction := normalizeNewlinesTrim(rawInstr)
	if l := utf16Len(instruction); l < 1 || l > variantInstructionMax {
		return &httpErr{
			status: http.StatusBadRequest,
			reason: "invalid-instruction",
			body:   map[string]any{"error": "invalid-instruction", "reason": fmt.Sprintf("instruction must have 1 to %d characters", variantInstructionMax)},
		}
	}
	queued, err := s.onDeliver(DeliveryMessage{
		Kind:        DeliveryVariant,
		Slug:        slug,
		File:        file,
		Instruction: instruction,
	})
	if err != nil {
		return &httpErr{
			status: http.StatusInternalServerError,
			reason: "delivery-failed",
			body: map[string]any{
				"error":  "delivery-failed",
				"slug":   slug,
				"file":   file,
				"reason": err.Error(),
			},
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":     true,
		"slug":   slug,
		"file":   file,
		"queued": queued,
	}, nil)
	return nil
}

func (s *Server) handleImplementPart(w http.ResponseWriter, r *http.Request, slug string) error {
	body, _, err := readJSONObjectBody(r, false, defaultBodyLimit)
	if err != nil {
		return err
	}
	manifest, err := ReadDesignManifest(s.designRoot, slug)
	if err != nil {
		return mapDesignError(err, "invalid-manifest")
	}
	fileRaw, _ := body["file"].(string)
	segs, ok := RelativeSegments(fileRaw)
	file := ""
	if ok {
		file = strings.Join(segs, "/")
	}
	if !ok || !manifestHasArtboard(manifest, file) {
		label := file
		if label == "" {
			label = fmt.Sprint(body["file"])
		}
		return &httpErr{
			status: http.StatusBadRequest,
			reason: "invalid-file",
			body:   map[string]any{"error": "invalid-file", "reason": fmt.Sprintf("%s is not an artboard of design/%s", label, slug)},
		}
	}

	selRaw, _ := body["selector"].(string)
	selector := collapseWhitespace(selRaw)
	if l := utf16Len(selector); l < 1 || l > MaxPartSelectorLength {
		return &httpErr{
			status: http.StatusBadRequest,
			reason: "invalid-selector",
			body:   map[string]any{"error": "invalid-selector", "reason": fmt.Sprintf("selector must have 1 to %d characters", MaxPartSelectorLength)},
		}
	}
	var excerpt string
	if rawExc, has := body["excerpt"]; has {
		sExc, ok := rawExc.(string)
		if !ok {
			return &httpErr{
				status: http.StatusBadRequest,
				reason: "invalid-excerpt",
				body:   map[string]any{"error": "invalid-excerpt", "reason": "excerpt must be text"},
			}
		}
		excerpt = sExc
	}
	var note string
	if rawNote, has := body["note"]; has {
		sNote, ok := rawNote.(string)
		if !ok {
			return &httpErr{
				status: http.StatusBadRequest,
				reason: "invalid-note",
				body:   map[string]any{"error": "invalid-note", "reason": "note must be text"},
			}
		}
		note = normalizeNewlinesTrim(sNote)
		if utf16Len(note) > MaxPartInstructionLength {
			return &httpErr{
				status: http.StatusBadRequest,
				reason: "invalid-note",
				body:   map[string]any{"error": "invalid-note", "reason": fmt.Sprintf("note must have at most %d characters", MaxPartInstructionLength)},
			}
		}
	}

	return s.exclusive(slug, func() error {
		part, err := s.parts.Add(slug, PartInput{
			File:        file,
			Selector:    selector,
			Excerpt:     excerpt,
			Instruction: note,
		})
		if err != nil {
			return mapPartError(err)
		}
		if s.onDeliver == nil {
			writeJSON(w, http.StatusAccepted, map[string]any{
				"ok":     true,
				"id":     part.ID,
				"queued": false,
			}, nil)
			return nil
		}
		queued, err := s.onDeliver(DeliveryMessage{
			Kind: DeliveryImplementPart,
			Slug: slug,
			File: file,
			Part: part,
		})
		if err != nil {
			_, _ = s.parts.Remove(slug, part.ID)
			return &httpErr{
				status: http.StatusInternalServerError,
				reason: "delivery-failed",
				body: map[string]any{
					"error":  "delivery-failed",
					"slug":   slug,
					"file":   file,
					"reason": err.Error(),
				},
			}
		}
		if queued {
			_, _ = s.parts.MarkQueued(slug, part.ID)
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"ok":     true,
			"id":     part.ID,
			"queued": queued,
		}, nil)
		return nil
	})
}

func (s *Server) handleRemovePart(w http.ResponseWriter, r *http.Request, slug string) error {
	body, _, err := readJSONObjectBody(r, false, defaultBodyLimit)
	if err != nil {
		return err
	}
	id, _ := body["id"].(string)
	return s.exclusive(slug, func() error {
		removed, err := s.parts.RemoveSent(slug, id)
		if err != nil {
			return mapPartError(err)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true,
			"id": removed.ID,
		}, nil)
		return nil
	})
}

func (s *Server) handleSaveLayout(w http.ResponseWriter, r *http.Request, slug string) error {
	raw, err := readBodyLimited(r, layoutBodyLimit)
	if err != nil {
		return err
	}
	if _, _, err := readJSONObjectBodyFromBytes(raw); err != nil {
		return err
	}
	layout, err := ParseLayout(raw)
	if err != nil {
		return mapLayoutError(err)
	}
	if err := s.layouts.Save(slug, layout); err != nil {
		return mapLayoutError(err)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"layout": layout,
	}, nil)
	return nil
}

func readJSONObjectBodyFromBytes(raw []byte) (map[string]any, []byte, error) {
	var syntaxCheck any
	if err := json.Unmarshal(raw, &syntaxCheck); err != nil {
		return nil, nil, &httpErr{status: http.StatusBadRequest, reason: "invalid-json"}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, nil, &httpErr{status: http.StatusBadRequest, reason: "invalid-json"}
	}
	obj, ok := val.(map[string]any)
	if !ok || obj == nil {
		return nil, nil, &httpErr{status: http.StatusBadRequest, reason: "invalid-body"}
	}
	return obj, raw, nil
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) error {
	s.mu.RLock()
	closing := s.closing
	closeCh := s.closeCh
	s.mu.RUnlock()
	if closing {
		return &httpErr{status: http.StatusServiceUnavailable, reason: "closing"}
	}

	client := &sseClient{ch: make(chan string, sseClientBuffer)}

	s.clientsMu.Lock()
	if len(s.clients) >= maxSSEClients {
		s.clientsMu.Unlock()
		return &httpErr{status: http.StatusServiceUnavailable, reason: "too-many-streams"}
	}
	s.clients[client] = struct{}{}
	firstClient := len(s.clients) == 1
	s.clientsMu.Unlock()

	if firstClient {
		s.watchMu.Lock()
		s.mu.RLock()
		stillClosing := s.closing
		s.mu.RUnlock()
		if !stillClosing && s.ConnectedClients() > 0 {
			s.watcher.Start()
		}
		s.watchMu.Unlock()
	}

	defer func() {
		s.clientsMu.Lock()
		delete(s.clients, client)
		noClients := len(s.clients) == 0
		s.clientsMu.Unlock()

		if noClients {
			s.watchMu.Lock()
			if s.ConnectedClients() == 0 {
				s.watcher.Stop()
			}
			s.watchMu.Unlock()
		}
	}()

	h := w.Header()
	setBaseHeaders(h)
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	_, _ = io.WriteString(w, "retry: 2000\n\n: connected\n\n")
	_ = rc.Flush()

	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()

	ctxDone := r.Context().Done()
	for {
		select {
		case <-ctxDone:
			return nil
		case <-closeCh:
			return nil
		case msg := <-client.ch:
			if _, err := io.WriteString(w, msg); err != nil {
				return nil
			}
			_ = rc.Flush()
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return nil
			}
			_ = rc.Flush()
		}
	}
}

func mapDesignError(err error, invalidFileCode string) error {
	var derr *Error
	if !errors.As(err, &derr) {
		return err
	}
	switch derr.Code {
	case "not-found":
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	case "invalid-file":
		return &httpErr{
			status: http.StatusUnprocessableEntity,
			reason: invalidFileCode,
			body:   map[string]any{"error": invalidFileCode, "reason": derr.Message},
		}
	default:
		return err
	}
}

func mapCommentError(err error) error {
	var derr *Error
	if !errors.As(err, &derr) {
		return err
	}
	switch derr.Code {
	case "not-found":
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	case "invalid-file":
		return &httpErr{status: http.StatusUnprocessableEntity, reason: "invalid-comments", body: map[string]any{"error": "invalid-comments", "reason": derr.Message}}
	case "limit":
		return &httpErr{status: http.StatusConflict, reason: "too-many-comments", body: map[string]any{"error": "too-many-comments", "reason": derr.Message}}
	case "invalid-input":
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-comment", body: map[string]any{"error": "invalid-comment", "reason": derr.Message}}
	case "locked":
		return &httpErr{status: http.StatusConflict, reason: "comment-resolved", body: map[string]any{"error": "comment-resolved", "reason": derr.Message}}
	default:
		return &httpErr{status: http.StatusInternalServerError, reason: "internal"}
	}
}

func mapHandoffError(err error) error {
	var derr *Error
	if !errors.As(err, &derr) {
		return err
	}
	switch derr.Code {
	case "not-found":
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	case "invalid-file":
		return &httpErr{status: http.StatusUnprocessableEntity, reason: "invalid-handoffs", body: map[string]any{"error": "invalid-handoffs", "reason": derr.Message}}
	case "limit":
		return &httpErr{status: http.StatusConflict, reason: "too-many-handoffs", body: map[string]any{"error": "too-many-handoffs", "reason": derr.Message}}
	default:
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-handoff", body: map[string]any{"error": "invalid-handoff", "reason": derr.Message}}
	}
}

func mapPartError(err error) error {
	var derr *Error
	if !errors.As(err, &derr) {
		return err
	}
	switch derr.Code {
	case "not-found":
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	case "invalid-file":
		return &httpErr{status: http.StatusUnprocessableEntity, reason: "invalid-parts", body: map[string]any{"error": "invalid-parts", "reason": derr.Message}}
	case "limit":
		return &httpErr{status: http.StatusConflict, reason: "too-many-parts", body: map[string]any{"error": "too-many-parts", "reason": derr.Message}}
	case "not-sent":
		return &httpErr{status: http.StatusConflict, reason: "part-not-sent", body: map[string]any{"error": "part-not-sent", "reason": derr.Message}}
	case "too-large":
		return &httpErr{status: http.StatusConflict, reason: "parts-too-large", body: map[string]any{"error": "parts-too-large", "reason": derr.Message}}
	default:
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-part", body: map[string]any{"error": "invalid-part", "reason": derr.Message}}
	}
}

func mapLayoutError(err error) error {
	var derr *Error
	if !errors.As(err, &derr) {
		return err
	}
	switch derr.Code {
	case "not-found":
		return &httpErr{status: http.StatusNotFound, reason: "not-found"}
	case "invalid-file":
		return &httpErr{status: http.StatusUnprocessableEntity, reason: "unreadable-layout", body: map[string]any{"error": "unreadable-layout", "reason": derr.Message}}
	default:
		return &httpErr{status: http.StatusBadRequest, reason: "invalid-layout", body: map[string]any{"error": "invalid-layout", "reason": derr.Message}}
	}
}

func formatSingleCommentPrompt(slug string, c Comment, previous string) string {
	artboard := fmt.Sprintf("design/%s/%s", slug, c.File)
	excerpt := "(none)"
	if c.Excerpt != "" {
		b, _ := json.Marshal(c.Excerpt)
		excerpt = string(b)
	}
	var lines []string
	if previous != "" {
		lines = append(lines, fmt.Sprintf("Design comment edited for %s", artboard))
	} else {
		lines = append(lines, fmt.Sprintf("Design comment for %s", artboard))
	}
	lines = append(lines, "",
		fmt.Sprintf("Design: %s", slug),
		fmt.Sprintf("Artboard: %s", artboard),
		fmt.Sprintf("Comment id: %s", c.ID),
		fmt.Sprintf("Element: %s", c.Selector),
		fmt.Sprintf("Excerpt: %s", excerpt),
	)
	if c.Viewport != nil {
		lines = append(lines, fmt.Sprintf("Viewport: %s (the comment was made at this size; make the change hold at this width)", DescribeViewport(*c.Viewport)))
	}
	if c.Screenshot != "" {
		lines = append(lines, fmt.Sprintf("Screenshot: design/%s/%s (open it with the read tool)", slug, c.Screenshot))
	}
	lines = append(lines, "")
	if previous != "" {
		lines = append(lines, "Comment (edited; it replaces the text you received earlier for this id):")
	} else {
		lines = append(lines, "Comment:")
	}
	lines = append(lines, c.Comment)
	if previous != "" {
		lines = append(lines, "", "Previous text:", previous)
	}
	lines = append(lines, "",
		fmt.Sprintf("Edit only the artboard %s, following the gentle-design skill.", artboard),
		fmt.Sprintf(`When it is applied, mark it resolved with the gentle_design_comments tool (action "resolve", slug %q, ids [%q], note "<one line on what you changed>").`, slug, c.ID),
	)
	return strings.Join(lines, "\n")
}

func formatBatchCommentsPrompt(slug string, batch []Comment) string {
	lines := []string{fmt.Sprintf("Design comments for design/%s (%d)", slug, len(batch)), ""}
	ids := make([]string, 0, len(batch))
	for i, c := range batch {
		ids = append(ids, fmt.Sprintf("%q", c.ID))
		excerpt := "(none)"
		if c.Excerpt != "" {
			b, _ := json.Marshal(c.Excerpt)
			excerpt = string(b)
		}
		lines = append(lines,
			fmt.Sprintf("%d. Comment id: %s", i+1, c.ID),
			fmt.Sprintf("   Artboard: design/%s/%s", slug, c.File),
			fmt.Sprintf("   Element: %s", c.Selector),
			fmt.Sprintf("   Excerpt: %s", excerpt),
		)
		if c.Viewport != nil {
			lines = append(lines, fmt.Sprintf("   Viewport: %s (the comment was made at this size; make the change hold at this width)", DescribeViewport(*c.Viewport)))
		}
		if c.Screenshot != "" {
			lines = append(lines, fmt.Sprintf("   Screenshot: design/%s/%s (open it with the read tool)", slug, c.Screenshot))
		}
		lines = append(lines, "   Comment:")
		for _, ln := range strings.Split(c.Comment, "\n") {
			lines = append(lines, "   "+ln)
		}
		lines = append(lines, "")
	}
	lines = append(lines,
		"Apply each comment following the gentle-design skill, editing only the artboard it names.",
		fmt.Sprintf(`When a comment is applied, mark it resolved with the gentle_design_comments tool (action "resolve", slug %q, ids [%s], note "<one line on what you changed>").`, slug, strings.Join(ids, ", ")),
	)
	return strings.Join(lines, "\n")
}
