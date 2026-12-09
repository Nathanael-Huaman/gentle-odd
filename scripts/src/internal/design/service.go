package design

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// DesignToolName is the MCP tool name for driving the design canvas.
	DesignToolName = "gentle_design"
	// DesignCommentsToolName is the MCP tool name for listing and resolving canvas comments.
	DesignCommentsToolName = "gentle_design_comments"

	listedDesignSources = 20
	listedTargetsLimit  = 30
)

// CanvasStatus describes the current state of the managed Design Canvas server.
type CanvasStatus struct {
	Running          bool    `json:"running"`
	DesignRoot       string  `json:"designRoot,omitempty"`
	URL              string  `json:"url,omitempty"`
	Slug             *string `json:"slug"`
	ConnectedClients int     `json:"connectedClients"`
}

// DesignToolParams holds parameters for the gentle_design tool.
type DesignToolParams struct {
	Action     string `json:"action"`
	Cwd        string `json:"cwd,omitempty"`
	Slug       string `json:"slug,omitempty"`
	Target     string `json:"target,omitempty"`
	Status     string `json:"status,omitempty"`
	Note       string `json:"note,omitempty"`
	PreviewURL string `json:"previewUrl,omitempty"`
	Part       string `json:"part,omitempty"`
}

// CommentsToolParams holds parameters for the gentle_design_comments tool.
type CommentsToolParams struct {
	Action string   `json:"action"`
	Cwd    string   `json:"cwd,omitempty"`
	Slug   string   `json:"slug,omitempty"`
	File   string   `json:"file,omitempty"`
	Ids    []string `json:"ids,omitempty"`
	Note   string   `json:"note,omitempty"`
}

// ToolResult represents the text content and structured details returned by design tools.
type ToolResult struct {
	Texts   []string
	Details map[string]any
}

// ServiceOptions configures a Service created via NewServiceWithOptions.
type ServiceOptions struct {
	PinnedCwd    string
	PinWorkspace bool
	OnDeliver    func(DeliveryMessage) (bool, error)
	OpenBrowser  func(string) (bool, error)
	Getenv       func(string) string
}

// ServiceOption configures a Service instance.
type ServiceOption func(*Service)

// WithServicePinnedCwd pins the workspace root so tool calls cannot escape it via cwd overrides.
func WithServicePinnedCwd(cwd string) ServiceOption {
	return func(s *Service) {
		s.pinnedCwd = cwd
		s.pinWorkspace = true
	}
}

// WithServiceDeliver sets a delivery callback passed to newly started canvas servers.
func WithServiceDeliver(fn func(DeliveryMessage) (bool, error)) ServiceOption {
	return func(s *Service) { s.onDeliver = fn }
}

// WithServiceBrowserOpener overrides browser launching (useful in tests).
func WithServiceBrowserOpener(fn func(string) (bool, error)) ServiceOption {
	return func(s *Service) { s.openBrowser = fn }
}

// WithServiceGetenv overrides environment variable lookup (useful in tests).
func WithServiceGetenv(fn func(string) string) ServiceOption {
	return func(s *Service) { s.getenv = fn }
}

// Service manages a single per-workspace loopback Design Canvas Server lifecycle
// and executes gentle_design / gentle_design_comments operations.
type Service struct {
	lifecycleMu sync.Mutex
	mu          sync.Mutex
	server      *Server
	designRoot  string
	url         string
	slug        *string

	pinnedCwd    string
	pinWorkspace bool
	onDeliver    func(DeliveryMessage) (bool, error)
	openBrowser  func(string) (bool, error)
	getenv       func(string) string
}

// NewService creates a configured Service. A zero-value &Service{} is also ready to use.
func NewService(opts ...ServiceOption) *Service {
	s := &Service{}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// NewServiceWithOptions creates a Service configured with explicit ServiceOptions.
func NewServiceWithOptions(opts ServiceOptions) *Service {
	return &Service{
		pinnedCwd:    opts.PinnedCwd,
		pinWorkspace: opts.PinWorkspace || strings.TrimSpace(opts.PinnedCwd) != "",
		onDeliver:    opts.OnDeliver,
		openBrowser:  opts.OpenBrowser,
		getenv:       opts.Getenv,
	}
}

func (s *Service) launchBrowser(rawURL string) (bool, error) {
	if s.openBrowser != nil {
		return s.openBrowser(rawURL)
	}
	return OpenBrowser(rawURL)
}

func (s *Service) getEnv(key string) string {
	if s.getenv != nil {
		return s.getenv(key)
	}
	return os.Getenv(key)
}

// Stop closes the active Design Canvas server if one is running.
// Returns true if a server was stopped, false otherwise.
func (s *Service) Stop() bool {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.mu.Lock()
	srv := s.server
	s.server = nil
	s.designRoot = ""
	s.url = ""
	s.slug = nil
	s.mu.Unlock()

	if srv == nil {
		return false
	}
	_ = srv.Close()
	return true
}

// Status returns a snapshot of the currently managed Design Canvas server.
func (s *Service) Status() CanvasStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.server == nil || !s.server.Running() {
		return CanvasStatus{Running: false}
	}
	var slugCopy *string
	if s.slug != nil {
		v := *s.slug
		slugCopy = &v
	}
	return CanvasStatus{
		Running:          true,
		DesignRoot:       s.designRoot,
		URL:              s.url,
		Slug:             slugCopy,
		ConnectedClients: s.server.ConnectedClients(),
	}
}

func (s *Service) canvasForRoot(designRoot string) (running bool, url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.server == nil || !s.server.Running() || s.designRoot != designRoot {
		return false, ""
	}
	return true, s.url
}

func resolveWorkspaceCwd(override, defaultCwd string) (string, error) {
	cwd := strings.TrimSpace(override)
	if cwd == "" {
		cwd = strings.TrimSpace(defaultCwd)
	}
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		cwd = wd
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", fmt.Errorf("resolve workspace path %q: %w", cwd, err)
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("workspace directory %q is not accessible: %w", abs, err)
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return "", fmt.Errorf("workspace directory %q is not accessible: %w", realPath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workspace path %q is not a directory", realPath)
	}
	return realPath, nil
}

func (s *Service) resolveWorkspaceCwd(override, defaultCwd string) (string, error) {
	if !s.pinWorkspace && strings.TrimSpace(s.pinnedCwd) == "" {
		return resolveWorkspaceCwd(override, defaultCwd)
	}
	pinTarget := strings.TrimSpace(s.pinnedCwd)
	if pinTarget == "" {
		pinTarget = strings.TrimSpace(defaultCwd)
	}
	pinnedRoot, err := resolveWorkspaceCwd("", pinTarget)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(override) == "" {
		return pinnedRoot, nil
	}
	resolvedCwd, err := resolveWorkspaceCwd(override, pinnedRoot)
	if err != nil {
		return "", err
	}
	if !Within(pinnedRoot, resolvedCwd) {
		return "", fmt.Errorf("workspace directory %q escapes pinned workspace root %q", resolvedCwd, pinnedRoot)
	}
	return resolvedCwd, nil
}

// RunDesignTool executes one gentle_design tool action (list, open, stop, implement, handoff).
func (s *Service) RunDesignTool(ctx context.Context, defaultCwd string, params DesignToolParams) (*ToolResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	if params.Action == "stop" {
		stopped := s.Stop()
		msg := "No design canvas is running."
		if stopped {
			msg = "Design canvas stopped."
		}
		return &ToolResult{
			Texts:   []string{msg},
			Details: map[string]any{"stopped": stopped},
		}, nil
	}

	cwd, err := s.resolveWorkspaceCwd(params.Cwd, defaultCwd)
	if err != nil {
		return nil, err
	}

	switch params.Action {
	case "list":
		return s.listDesigns(cwd)
	case "open":
		return s.openCanvas(cwd, params.Slug)
	case "implement":
		return s.implementArtboard(cwd, params.Target)
	case "handoff":
		return s.handoffArtboard(cwd, params)
	default:
		return nil, fmt.Errorf("unknown design action %q (expected list, open, stop, implement, or handoff)", params.Action)
	}
}

// RunCommentsTool executes one gentle_design_comments tool action (list or resolve).
func (s *Service) RunCommentsTool(defaultCwd string, params CommentsToolParams) (*ToolResult, error) {
	cwd, err := s.resolveWorkspaceCwd(params.Cwd, defaultCwd)
	if err != nil {
		return nil, err
	}
	designRoot := filepath.Join(cwd, "design")
	store := NewCommentStore(designRoot)

	switch params.Action {
	case "resolve":
		return s.resolveComments(store, params)
	case "list":
		return s.listComments(store, designRoot, params)
	default:
		return nil, fmt.Errorf("unknown comments action %q (expected \"list\" or \"resolve\")", params.Action)
	}
}

type listedArtboard struct {
	File  string `json:"file"`
	Title string `json:"title"`
}

type listedDesign struct {
	Slug          string                  `json:"slug"`
	Title         string                  `json:"title"`
	Artboards     []listedArtboard        `json:"artboards"`
	Error         string                  `json:"error,omitempty"`
	Chosen        *string                 `json:"chosen,omitempty"`
	Handoffs      map[string]HandoffEntry `json:"handoffs,omitempty"`
	HandoffsError string                  `json:"handoffsError,omitempty"`
	Parts         []Part                  `json:"parts,omitempty"`
	PartsError    string                  `json:"partsError,omitempty"`
}

func formatHandoffState(entry HandoffEntry) string {
	status := entry.Status
	if status == "in_progress" {
		status = "in progress"
	}
	state := "handoff " + status
	if entry.Status == "sent" && entry.Queued {
		state += ", queued"
	}
	if entry.PreviewURL != "" {
		return state + "; preview " + entry.PreviewURL
	}
	return state
}

func formatPartState(p Part) string {
	status := p.Status
	if status == "in_progress" {
		status = "in progress"
	}
	queued := ""
	if p.Status == "sent" && p.Queued {
		queued = ", queued"
	}
	return fmt.Sprintf("%s %s %s (%s%s)", p.ID, p.File, p.Selector, status, queued)
}

func cappedPaths(paths []string) string {
	if len(paths) <= listedDesignSources {
		return strings.Join(paths, ", ")
	}
	shown := make([]string, 0, listedDesignSources+1)
	shown = append(shown, paths[:listedDesignSources]...)
	shown = append(shown, fmt.Sprintf("… %d more", len(paths)-listedDesignSources))
	return strings.Join(shown, ", ")
}

func (s *Service) listDesigns(cwd string) (*ToolResult, error) {
	designRoot := filepath.Join(cwd, "design")
	summaries, err := ListDesigns(designRoot)
	if err != nil {
		return nil, err
	}

	handoffStore := NewHandoffStore(designRoot)
	partStore := NewPartsStore(designRoot)

	designs := make([]listedDesign, 0, len(summaries))
	for _, sum := range summaries {
		entry := listedDesign{
			Slug:      sum.Slug,
			Title:     sum.Title,
			Artboards: []listedArtboard{},
		}
		if manifest, merr := ReadDesignManifest(designRoot, sum.Slug); merr != nil {
			entry.Error = merr.Error()
		} else {
			for _, ab := range manifest.Artboards {
				entry.Artboards = append(entry.Artboards, listedArtboard{
					File:  ab.File,
					Title: ab.Title,
				})
			}
		}
		if hdoc, herr := handoffStore.Read(sum.Slug); herr != nil {
			entry.HandoffsError = herr.Error()
		} else if hdoc.Chosen != nil || len(hdoc.Handoffs) > 0 {
			entry.Chosen = hdoc.Chosen
			entry.Handoffs = hdoc.Handoffs
		}
		if pdoc, perr := partStore.Read(sum.Slug); perr != nil {
			entry.PartsError = perr.Error()
		} else if len(pdoc.Parts) > 0 {
			entry.Parts = pdoc.Parts
		}
		designs = append(designs, entry)
	}

	_, systemBoard := resolveSystemBoard(designRoot)
	sourcesRes, err := DetectDesignSources(cwd, designRoot)
	if err != nil {
		return nil, err
	}
	canvasRunning, canvasURL := s.canvasForRoot(designRoot)

	var lines []string
	if len(designs) == 0 {
		lines = append(lines, "No designs in design/ yet.")
	} else {
		lines = append(lines, fmt.Sprintf("Designs in design/ (%d):", len(designs)))
	}
	for _, d := range designs {
		head := fmt.Sprintf("- %s: %s", d.Slug, d.Title)
		if d.Error != "" {
			head += fmt.Sprintf(" (design.json cannot be read: %s)", d.Error)
		}
		lines = append(lines, head)
		if d.Chosen != nil && *d.Chosen != "" {
			lines = append(lines, fmt.Sprintf("  Chosen: %s (the other artboards are alternatives)", *d.Chosen))
		}
		if d.HandoffsError != "" {
			lines = append(lines, fmt.Sprintf("  handoffs.json cannot be read: %s", d.HandoffsError))
		}
		for _, ab := range d.Artboards {
			line := fmt.Sprintf("  - %s: %s", ab.File, ab.Title)
			if h, ok := d.Handoffs[ab.File]; ok {
				line += fmt.Sprintf(" (%s)", formatHandoffState(h))
			}
			lines = append(lines, line)
		}
		if len(d.Parts) > 0 {
			partSummaries := make([]string, len(d.Parts))
			for i, p := range d.Parts {
				partSummaries[i] = formatPartState(p)
			}
			lines = append(lines, fmt.Sprintf("  Parts handed off on their own (%d): %s", len(d.Parts), strings.Join(partSummaries, "; ")))
		}
		if d.PartsError != "" {
			lines = append(lines, fmt.Sprintf("  parts.json cannot be read: %s", d.PartsError))
		}
	}

	if systemBoard {
		lines = append(lines, "System board: design/system.html (shown first on the canvas).")
	} else {
		lines = append(lines, "No system board (design/system.html).")
	}

	if len(sourcesRes.Sources) == 0 {
		lines = append(lines, "Design sources: none detected.")
	} else {
		lines = append(lines, fmt.Sprintf("Design sources (%d): %s", len(sourcesRes.Sources), cappedPaths(sourcesRes.Sources)))
	}

	if !sourcesRes.SystemExists {
		msg := "Design system: no design/system.md."
		if len(sourcesRes.Sources) > 0 {
			msg += " Run the skill's Design system sync before designing."
		}
		lines = append(lines, msg)
	} else if len(sourcesRes.StaleSources) == 0 {
		lines = append(lines, "Design system: design/system.md is up to date.")
	} else {
		count := len(sourcesRes.StaleSources)
		noun := "sources"
		if count == 1 {
			noun = "source"
		}
		lines = append(lines, fmt.Sprintf("Design system: design/system.md is older than %d %s changed after it: %s. Say its tokens may be outdated and offer to sync again before designing.", count, noun, cappedPaths(sourcesRes.StaleSources)))
	}

	if canvasRunning {
		lines = append(lines, fmt.Sprintf("Canvas: running at %s", canvasURL))
	} else {
		lines = append(lines, "Canvas: not running.")
	}

	shownSources := sourcesRes.Sources
	if len(shownSources) > listedDesignSources {
		shownSources = shownSources[:listedDesignSources]
	}
	if shownSources == nil {
		shownSources = []string{}
	}
	staleSources := sourcesRes.StaleSources
	if staleSources == nil {
		staleSources = []string{}
	}
	canvasDetail := map[string]any{"running": false}
	if canvasRunning {
		canvasDetail = map[string]any{"running": true, "url": canvasURL}
	}

	details := map[string]any{
		"designs":     designs,
		"systemBoard": systemBoard,
		"designSources": map[string]any{
			"paths": shownSources,
			"total": len(sourcesRes.Sources),
		},
		"system": map[string]any{
			"exists":       sourcesRes.SystemExists,
			"file":         "design/system.md",
			"staleSources": staleSources,
		},
		"canvas": canvasDetail,
	}
	return &ToolResult{Texts: []string{strings.Join(lines, "\n")}, Details: details}, nil
}

func resolveOpenSlug(designRoot, requested string) (string, error) {
	designs, err := ListDesigns(designRoot)
	if err != nil {
		return "", err
	}
	requested = strings.TrimSpace(requested)
	if requested != "" {
		for _, d := range designs {
			if d.Slug == requested {
				return requested, nil
			}
		}
		if len(designs) == 0 {
			return "", fmt.Errorf("No design %q in design/. No designs in design/ yet.", requested)
		}
		avail := make([]string, len(designs))
		for i, d := range designs {
			avail[i] = d.Slug
		}
		return "", fmt.Errorf("No design %q in design/. Available: %s.", requested, strings.Join(avail, ", "))
	}

	for _, d := range designs {
		if d.Valid {
			return d.Slug, nil
		}
	}
	if _, hasSys := resolveSystemBoard(designRoot); hasSys {
		return "", nil
	}
	if len(designs) == 0 {
		return "", errors.New("No designs in design/ yet. Write a design under design/<slug>/ or create design/system.html first.")
	}
	return "", errors.New("No valid designs in design/ yet. Fix design/<slug>/design.json or create design/system.html.")
}

func (s *Service) openCanvas(cwd, requestedSlug string) (*ToolResult, error) {
	designRoot := filepath.Join(cwd, "design")
	slug, err := resolveOpenSlug(designRoot, requestedSlug)
	if err != nil {
		return nil, err
	}

	s.lifecycleMu.Lock()

	s.mu.Lock()
	reused := s.server != nil && s.server.Running() && s.designRoot == designRoot
	var oldSrv *Server
	if !reused && s.server != nil {
		oldSrv = s.server
		s.server = nil
		s.designRoot = ""
		s.url = ""
		s.slug = nil
	}
	srv := s.server
	s.mu.Unlock()

	if oldSrv != nil {
		_ = oldSrv.Close()
	}

	if !reused {
		created, err := NewServer(ServerOptions{
			DesignRoot:  designRoot,
			InitialSlug: slug,
			OnDeliver:   s.onDeliver,
		})
		if err != nil {
			s.lifecycleMu.Unlock()
			return nil, fmt.Errorf("the design canvas could not start: %w", err)
		}
		if err := created.Start(context.Background()); err != nil {
			s.lifecycleMu.Unlock()
			return nil, fmt.Errorf("the design canvas could not start: %w", err)
		}
		srv = created
	}

	canvasURL := srv.URL(slug)
	var slugPtr *string
	if slug != "" {
		cp := slug
		slugPtr = &cp
	}

	s.mu.Lock()
	if reused && (s.server != srv || !srv.Running()) {
		s.mu.Unlock()
		s.lifecycleMu.Unlock()
		return nil, errors.New("design canvas state changed concurrently; retry open")
	}
	if !reused && s.server != nil && s.server != srv {
		// Another concurrent open replaced the server; close ours and fail cleanly.
		s.mu.Unlock()
		_ = srv.Close()
		s.lifecycleMu.Unlock()
		return nil, errors.New("design canvas state changed concurrently; retry open")
	}
	s.server = srv
	s.designRoot = designRoot
	s.url = canvasURL
	s.slug = slugPtr
	s.mu.Unlock()

	refreshed := reused && srv.ConnectedClients() > 0 && srv.Show(slug) > 0
	s.lifecycleMu.Unlock()

	if refreshed {
		return &ToolResult{
			Texts: []string{fmt.Sprintf("Design canvas refreshed: %s", canvasURL)},
			Details: map[string]any{
				"url":       canvasURL,
				"opened":    true,
				"refreshed": true,
			},
		}, nil
	}

	if s.getEnv("GENTLE_DESIGN_OPEN_BROWSER") == "0" {
		return &ToolResult{
			Texts: []string{fmt.Sprintf("Design canvas: %s\nThe system browser was not opened (GENTLE_DESIGN_OPEN_BROWSER=0).", canvasURL)},
			Details: map[string]any{
				"url":             canvasURL,
				"opened":          false,
				"browserDisabled": true,
			},
		}, nil
	}

	opened, berr := s.launchBrowser(canvasURL)
	if opened {
		return &ToolResult{
			Texts: []string{fmt.Sprintf("Design canvas: %s", canvasURL)},
			Details: map[string]any{
				"url":    canvasURL,
				"opened": true,
			},
		}, nil
	}
	reason := ""
	if berr != nil {
		reason = fmt.Sprintf(" (%s)", berr.Error())
	}
	return &ToolResult{
		Texts: []string{fmt.Sprintf("Design canvas: %s\nThe browser could not be opened%s. Open the URL manually.", canvasURL, reason)},
		Details: map[string]any{
			"url":    canvasURL,
			"opened": false,
		},
	}, nil
}

func listImplementTargets(designRoot string) []string {
	designs, err := ListDesigns(designRoot)
	if err != nil {
		return nil
	}
	var targets []string
	for _, d := range designs {
		m, err := ReadDesignManifest(designRoot, d.Slug)
		if err != nil {
			continue
		}
		for _, ab := range m.Artboards {
			targets = append(targets, d.Slug+"/"+ab.File)
		}
	}
	return targets
}

func unknownTargetError(designRoot, reason string) error {
	targets := listImplementTargets(designRoot)
	if len(targets) == 0 {
		return fmt.Errorf("%s\nNo designs in design/ yet.", reason)
	}
	shown := targets
	if len(targets) > listedTargetsLimit {
		shown = append(append([]string{}, targets[:listedTargetsLimit]...), fmt.Sprintf("… %d more", len(targets)-listedTargetsLimit))
	}
	return fmt.Errorf("%s\nAvailable: %s.", reason, strings.Join(shown, ", "))
}

type resolvedTarget struct {
	slug     string
	manifest *DesignManifest
	artboard Artboard
	warnings []string
}

func resolveDesignTarget(designRoot, rawTarget, what string) (*resolvedTarget, error) {
	trimmed := strings.TrimSpace(rawTarget)
	slug, file, ok := strings.Cut(trimmed, "/")
	if !ok || slug == "" || file == "" {
		return nil, unknownTargetError(designRoot, fmt.Sprintf("Name the artboard to %s as <slug>/<artboard>.", what))
	}
	designs, err := ListDesigns(designRoot)
	if err != nil {
		return nil, err
	}
	foundSlug := false
	for _, d := range designs {
		if d.Slug == slug {
			foundSlug = true
			break
		}
	}
	if !foundSlug {
		return nil, unknownTargetError(designRoot, fmt.Sprintf("No design %q in design/.", slug))
	}
	manifest, err := ReadDesignManifest(designRoot, slug)
	if err != nil {
		return nil, err
	}
	for _, ab := range manifest.Artboards {
		if ab.File == file {
			warnings := make([]string, 0, len(manifest.Warnings))
			for _, w := range manifest.Warnings {
				warnings = append(warnings, fmt.Sprintf("design/%s/design.json: %s", slug, w))
			}
			return &resolvedTarget{
				slug:     slug,
				manifest: manifest,
				artboard: ab,
				warnings: warnings,
			}, nil
		}
	}
	return nil, unknownTargetError(designRoot, fmt.Sprintf("No artboard %q in design/%s/design.json.", file, slug))
}

func hasSystemTokensFile(designRoot string) bool {
	res, err := ParseSystemTokens(designRoot)
	return err == nil && res != nil && res.Exists
}

func unreadableCommentsErr(slug string, err error) error {
	var derr *Error
	if errors.As(err, &derr) && derr.Code == "invalid-file" {
		return fmt.Errorf("design/%s/comments.json cannot be read: %s. Fix the file by hand; it is never overwritten.", slug, derr.Message)
	}
	return err
}

func unreadableHandoffsErr(slug string, err error) error {
	var derr *Error
	if errors.As(err, &derr) && derr.Code == "invalid-file" {
		return fmt.Errorf("design/%s/handoffs.json cannot be read: %s. Fix the file by hand; it is never overwritten.", slug, derr.Message)
	}
	return err
}

func unreadablePartsErr(slug string, err error) error {
	var derr *Error
	if errors.As(err, &derr) && derr.Code == "invalid-file" {
		return fmt.Errorf("design/%s/parts.json cannot be read: %s. Fix the file by hand; it is never overwritten.", slug, derr.Message)
	}
	return err
}

func formatExcerptJSON(excerpt string) string {
	if excerpt == "" {
		return "(none)"
	}
	b, _ := json.Marshal(excerpt)
	return string(b)
}

func (s *Service) implementArtboard(cwd, rawTarget string) (*ToolResult, error) {
	designRoot := filepath.Join(cwd, "design")
	target, err := resolveDesignTarget(designRoot, rawTarget, "implement")
	if err != nil {
		return nil, err
	}

	comments, err := NewCommentStore(designRoot).ListOpen(target.slug, target.artboard.File)
	if err != nil {
		return nil, unreadableCommentsErr(target.slug, err)
	}

	if _, err := NewHandoffStore(designRoot).MarkSent(target.slug, target.artboard.File, false, target.manifest.Feature); err != nil {
		return nil, unreadableHandoffsErr(target.slug, err)
	}

	artPath := fmt.Sprintf("design/%s/%s", target.slug, target.artboard.File)
	lines := []string{
		fmt.Sprintf("Implement the design artboard %s", artPath),
		"",
		fmt.Sprintf("Artboard: %s", artPath),
		fmt.Sprintf("Title: %s", target.artboard.Title),
	}
	if target.artboard.Tradeoff != "" {
		lines = append(lines, fmt.Sprintf("Tradeoff: %s", target.artboard.Tradeoff))
	}
	lines = append(lines,
		"",
		"Implement it in the project's real stack. Use the artboard as the visual spec: map its parts to the project's existing components and styles, and do not copy the artboard HTML verbatim.",
	)
	if hasSystemTokensFile(designRoot) {
		lines = append(lines, "Take colors, typography, spacing, radius and shadows from design/system.md, the project's token source.")
	}
	if len(comments) > 0 {
		lines = append(lines, "", fmt.Sprintf("Open comments on this artboard (%d); apply each one in the implementation:", len(comments)))
		ids := make([]string, 0, len(comments))
		for i, c := range comments {
			ids = append(ids, fmt.Sprintf("%q", c.ID))
			lines = append(lines,
				fmt.Sprintf("%d. Comment id: %s", i+1, c.ID),
				fmt.Sprintf("   Element: %s", c.Selector),
				fmt.Sprintf("   Excerpt: %s", formatExcerptJSON(c.Excerpt)),
			)
			if c.Viewport != nil {
				lines = append(lines, fmt.Sprintf("   Viewport: %s (edit for this width)", DescribeViewport(*c.Viewport)))
			}
			lines = append(lines, "   Comment:")
			for _, ln := range strings.Split(c.Comment, "\n") {
				lines = append(lines, "   "+ln)
			}
		}
		lines = append(lines, fmt.Sprintf(`When they are applied, resolve them with the %s tool (action "resolve", slug %q, ids [%s], note "<one line on what you changed>").`, DesignCommentsToolName, target.slug, strings.Join(ids, ", ")))
	}

	lines = append(lines,
		"",
		fmt.Sprintf(`Report progress with the %s tool: action "handoff", target "%s/%s", status "in_progress" when you start; status "implemented" when it is done, with previewUrl set to the running app's loopback URL (localhost, 127.0.0.1 or [::1]) when one is running, so the canvas can compare it with the artboard.`, DesignToolName, target.slug, target.artboard.File),
	)
	if target.manifest.Feature != "" {
		lines = append(lines, fmt.Sprintf("This design belongs to an ODD feature: track this implementation in %s (add or reopen its task there and log this handoff).", target.manifest.Feature))
	} else {
		lines = append(lines, "This design is not linked to an ODD feature document: size it under the project's ODD rules as usual.")
	}
	lines = append(lines, "This handoff itself commits nothing.")

	texts := []string{strings.Join(lines, "\n")}
	for _, w := range target.warnings {
		texts = append(texts, "Warning: "+w)
	}
	return &ToolResult{
		Texts: texts,
		Details: map[string]any{
			"target":   strings.TrimSpace(rawTarget),
			"warnings": target.warnings,
		},
	}, nil
}

func (s *Service) handoffArtboard(cwd string, params DesignToolParams) (*ToolResult, error) {
	if params.Status != "in_progress" && params.Status != "implemented" {
		return nil, errors.New(`handoff needs status "in_progress" or "implemented".`)
	}
	designRoot := filepath.Join(cwd, "design")
	target, err := resolveDesignTarget(designRoot, params.Target, "report on")
	if err != nil {
		return nil, err
	}

	statusLabel := params.Status
	if statusLabel == "in_progress" {
		statusLabel = "in progress"
	}
	targetID := target.slug + "/" + target.artboard.File

	if params.Part != "" {
		part, err := NewPartsStore(designRoot).SetStatusForFile(target.slug, target.artboard.File, params.Part, params.Status, params.Note)
		if err != nil {
			return nil, unreadablePartsErr(target.slug, err)
		}
		text := fmt.Sprintf("Part %s of design/%s/%s (%s): %s. No direction is chosen by it.", part.ID, target.slug, target.artboard.File, part.Selector, statusLabel)
		return &ToolResult{
			Texts: []string{text},
			Details: map[string]any{
				"target": targetID,
				"part":   part,
			},
		}, nil
	}

	store := NewHandoffStore(designRoot)
	entry, err := store.SetStatus(target.slug, target.artboard.File, params.Status, params.Note, params.PreviewURL)
	if err != nil {
		return nil, unreadableHandoffsErr(target.slug, err)
	}
	doc, err := store.Read(target.slug)
	if err != nil {
		return nil, unreadableHandoffsErr(target.slug, err)
	}

	chosenSuffix := ""
	if doc.Chosen != nil && *doc.Chosen == target.artboard.File {
		chosenSuffix = fmt.Sprintf(" It is the chosen artboard of design/%s.", target.slug)
	}
	lines := []string{fmt.Sprintf("Handoff of design/%s/%s: %s.%s", target.slug, target.artboard.File, statusLabel, chosenSuffix)}
	if entry.PreviewURL != "" {
		compareHint := ""
		if params.Status == "implemented" {
			compareHint = " (the canvas offers Compare)"
		}
		lines = append(lines, fmt.Sprintf("Preview: %s%s.", entry.PreviewURL, compareHint))
	}

	return &ToolResult{
		Texts: []string{strings.Join(lines, "\n")},
		Details: map[string]any{
			"target":  targetID,
			"chosen":  doc.Chosen,
			"handoff": entry,
		},
	}, nil
}

func formatCommentListing(c CommentWithSlug) []string {
	lines := []string{
		fmt.Sprintf("- [%s] design/%s/%s", c.ID, c.Slug, c.File),
		fmt.Sprintf("  Element: %s", c.Selector),
		fmt.Sprintf("  Excerpt: %s", formatExcerptJSON(c.Excerpt)),
	}
	if c.Viewport != nil {
		lines = append(lines, fmt.Sprintf("  Viewport: %s (edit for this width)", DescribeViewport(*c.Viewport)))
	}
	commentLines := strings.Split(c.Comment.Comment, "\n")
	lines = append(lines, "  Comment: "+commentLines[0])
	for _, ln := range commentLines[1:] {
		lines = append(lines, "           "+ln)
	}
	if c.Screenshot != "" {
		lines = append(lines, fmt.Sprintf("  Screenshot: design/%s/%s (open it with the read tool)", c.Slug, c.Screenshot))
	}
	return lines
}

func (s *Service) listComments(store *CommentStore, designRoot string, params CommentsToolParams) (*ToolResult, error) {
	found := make([]CommentWithSlug, 0)
	var problems []string

	if params.Slug != "" {
		comments, err := store.ListOpen(params.Slug, params.File)
		if err != nil {
			return nil, unreadableCommentsErr(params.Slug, err)
		}
		for _, c := range comments {
			found = append(found, CommentWithSlug{Slug: params.Slug, Comment: c})
		}
	} else {
		all, probs, err := store.ListAllOpenReport()
		if err != nil {
			return nil, err
		}
		problems = probs
		for _, c := range all {
			if params.File == "" || c.File == params.File {
				found = append(found, c)
			}
		}
	}

	scope := "design/"
	if params.Slug != "" {
		scope = "design/" + params.Slug
		if params.File != "" {
			scope += "/" + params.File
		}
	}

	var lines []string
	if len(found) == 0 {
		lines = []string{fmt.Sprintf("No open comments in %s.", scope)}
	} else {
		lines = []string{fmt.Sprintf("Open design comments in %s (%d):", scope, len(found))}
		for _, c := range found {
			lines = append(lines, formatCommentListing(c)...)
		}
		lines = append(lines, "", fmt.Sprintf(`After applying a comment, resolve it with %s (action "resolve", slug, ids, note); the note is one line on what you changed, shown next to the comment.`, DesignCommentsToolName))
	}
	if len(problems) > 0 {
		lines = append(lines, "", "Unreadable comment files:")
		for _, p := range problems {
			lines = append(lines, "- "+p)
		}
	}

	return &ToolResult{
		Texts:   []string{strings.Join(lines, "\n")},
		Details: map[string]any{"comments": found},
	}, nil
}

func (s *Service) resolveComments(store *CommentStore, params CommentsToolParams) (*ToolResult, error) {
	if params.Slug == "" {
		return nil, errors.New("resolve needs the design slug.")
	}
	if len(params.Ids) == 0 {
		return nil, errors.New("resolve needs at least one comment id in ids.")
	}
	res, err := store.Resolve(params.Slug, params.Ids, params.Note)
	if err != nil {
		return nil, unreadableCommentsErr(params.Slug, err)
	}
	noun := "comments"
	if len(res.Resolved) == 1 {
		noun = "comment"
	}
	summary := fmt.Sprintf("Resolved %d %s in design/%s", len(res.Resolved), noun, params.Slug)
	if len(res.Resolved) > 0 {
		summary += ": " + strings.Join(res.Resolved, ", ")
	}
	summary += "."
	lines := []string{summary}
	if len(res.Unknown) > 0 {
		lines = append(lines, fmt.Sprintf("Unknown ids: %s.", strings.Join(res.Unknown, ", ")))
	}
	return &ToolResult{
		Texts: []string{strings.Join(lines, "\n")},
		Details: map[string]any{
			"slug":     params.Slug,
			"resolved": res.Resolved,
			"unknown":  res.Unknown,
		},
	}, nil
}
