package sidebar

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/telemetry"
)

const (
	defaultRefreshMS = 1000
	minRefreshMS     = 100
	slowProbeTTL     = 2500 * time.Millisecond
)

// RunCLI executes `gentle-odd sidebar [--cwd <dir>] [--width <N>] [--view <session|project>] [--lang <en|es>] [--session <id>] [--scope <id>] [--snapshot] [--json] [--no-color] [--refresh <ms>]`
// or `gentle-odd sidebar lang [status|set <en|es>] [--json]`.
func RunCLI(args []string) error {
	if len(args) > 0 && args[0] == "lang" {
		return runLangCLI(args[1:])
	}
	fs := flag.NewFlagSet("sidebar", flag.ContinueOnError)
	cwd := fs.String("cwd", "", "workspace directory")
	widthFlag := fs.Int("width", 0, "sidebar width in columns (38-64)")
	viewFlag := fs.String("view", ViewSession, "sidebar view mode (session|project)")
	langFlag := fs.String("lang", "", "UI language (en|es)")
	sessionFlag := fs.String("session", "", "pin sidebar to a specific session/conversation ID")
	scopeFlag := fs.String("scope", "", "follow a gentle-odd start session scope ID")
	snapshotFlag := fs.Bool("snapshot", false, "print a single static snapshot and exit")
	jsonFlag := fs.Bool("json", false, "print collected snapshot as JSON and exit")
	noColor := fs.Bool("no-color", false, "disable ANSI colors")
	refreshMS := fs.Int("refresh", defaultRefreshMS, "watch refresh interval in milliseconds")
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "Usage: gentle-odd sidebar [--cwd <dir>] [--width <38-64>] [--view <session|project>] [--lang <en|es>] [--session <id>] [--scope <id>] [--snapshot] [--json] [--no-color] [--refresh <ms>]\n")
		fmt.Fprintf(out, "       gentle-odd sidebar lang [status|set <en|es>] [--json]\n\n")
		fmt.Fprintf(out, "Flags:\n")
		fs.PrintDefaults()
		fmt.Fprintf(out, "\nInteractive watch hotkeys:\n")
		fmt.Fprintf(out, "  1-6              Fold/unfold sections (Tasks, Jobs, Agents, Changes, Models, Quota)\n")
		fmt.Fprintf(out, "  v                Toggle session/project view\n")
		fmt.Fprintf(out, "  s                Cycle repository sessions/chats\n")
		fmt.Fprintf(out, "  l                Toggle UI language (en/es) and persist preference\n")
		fmt.Fprintf(out, "  t                Toggle response style (normal/plain) and persist\n")
		fmt.Fprintf(out, "  j/k, up/down     Scroll down/up one line\n")
		fmt.Fprintf(out, "  g/G              Jump to top/bottom\n")
		fmt.Fprintf(out, "  r                Force refresh (slow probes + quota)\n")
		fmt.Fprintf(out, "  q, Ctrl+C        Quit watch mode\n")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if raw := strings.TrimSpace(*langFlag); raw != "" && telemetry.NormalizeUILang(raw) == "" {
		return fmt.Errorf("invalid --lang %q: expected \"en\" or \"es\"", raw)
	}
	lang, _ := ResolveLang(*langFlag)

	viewMode, err := parseSidebarViewMode(*viewFlag)
	if err != nil {
		return err
	}
	collectOpts := CollectOptions{
		ViewMode:  viewMode,
		ScopeID:   strings.TrimSpace(*scopeFlag),
		SessionID: strings.TrimSpace(*sessionFlag),
	}

	dir := strings.TrimSpace(*cwd)
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			dir = "."
		}
	}

	if *jsonFlag {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		snap := CollectSnapshot(ctx, dir, collectOpts)
		snap.Lang = lang
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(snap)
	}

	color := !*noColor && cliout.ColorEnabled(os.Stdout)

	if *snapshotFlag || !cliout.IsTerminal(os.Stdin) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		snap := CollectSnapshot(ctx, dir, collectOpts)
		snap.Lang = lang
		w := ClampWidth(*widthFlag)
		fmt.Print(Render(snap, ViewState{
			Width:     w,
			Lang:      lang,
			ViewMode:  viewMode,
			ScopeID:   collectOpts.ScopeID,
			SessionID: collectOpts.SessionID,
		}, color))
		return nil
	}

	interval := time.Duration(*refreshMS) * time.Millisecond
	if *refreshMS < minRefreshMS {
		interval = minRefreshMS * time.Millisecond
	}
	return runWatch(dir, *widthFlag, lang, collectOpts, color, interval)
}

func runLangCLI(args []string) error {
	sub := "status"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
	}

	switch sub {
	case "status":
		fs := flag.NewFlagSet("sidebar lang status", flag.ContinueOnError)
		jsonFlag := fs.Bool("json", false, "print language status as JSON")
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("unexpected extra arguments %q: usage: gentle-odd sidebar lang [status] [--json]", strings.Join(fs.Args(), " "))
		}
		lang, src := ResolveLang("")
		if *jsonFlag {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(struct {
				Lang   string `json:"lang"`
				Source string `json:"source"`
			}{Lang: lang, Source: src})
		}
		fmt.Fprintf(os.Stdout, "%s (%s)\n", lang, src)
		return nil

	case "set":
		fs := flag.NewFlagSet("sidebar lang set", flag.ContinueOnError)
		jsonFlag := fs.Bool("json", false, "print updated language as JSON")
		var target string
		var flagArgs []string
		for _, a := range rest {
			if strings.HasPrefix(a, "-") {
				flagArgs = append(flagArgs, a)
			} else if target == "" {
				target = a
			} else {
				flagArgs = append(flagArgs, a)
			}
		}
		if err := fs.Parse(flagArgs); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if target == "" && fs.NArg() > 0 {
			target = fs.Arg(0)
			if fs.NArg() > 1 {
				return fmt.Errorf("unexpected extra arguments %q: usage: gentle-odd sidebar lang set <en|es> [--json]", strings.Join(fs.Args()[1:], " "))
			}
		} else if fs.NArg() > 0 {
			return fmt.Errorf("unexpected extra arguments %q: usage: gentle-odd sidebar lang set <en|es> [--json]", strings.Join(fs.Args(), " "))
		}
		if strings.TrimSpace(target) == "" {
			return fmt.Errorf("usage: gentle-odd sidebar lang set <en|es> [--json]")
		}
		norm := telemetry.NormalizeUILang(target)
		if norm == "" {
			return fmt.Errorf("unsupported UI language %q: expected \"en\" or \"es\"", target)
		}
		if err := telemetry.SaveUILang(norm); err != nil {
			return err
		}
		if *jsonFlag {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(struct {
				Lang   string `json:"lang"`
				Source string `json:"source"`
			}{Lang: norm, Source: "saved"})
		}
		fmt.Fprintf(os.Stdout, "%s\n", norm)
		return nil

	default:
		return fmt.Errorf("unknown lang subcommand %q: expected \"status\" or \"set <en|es>\"", sub)
	}
}

func parseSidebarViewMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ViewSession:
		return ViewSession, nil
	case ViewProject:
		return ViewProject, nil
	default:
		return "", fmt.Errorf("invalid --view %q: expected %q or %q", raw, ViewSession, ViewProject)
	}
}

func runWatch(cwd string, widthOverride int, initialLang string, initialOpts CollectOptions, color bool, interval time.Duration) error {
	savedState, err := saveTerminalState()
	if err != nil {
		// Fall back cleanly to one-shot snapshot if stty is unavailable.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		snap := CollectSnapshot(ctx, cwd, initialOpts)
		snap.Lang = initialLang
		fmt.Print(Render(snap, ViewState{
			Width:     ClampWidth(widthOverride),
			Lang:      initialLang,
			ViewMode:  initialOpts.ViewMode,
			ScopeID:   initialOpts.ScopeID,
			SessionID: initialOpts.SessionID,
		}, color))
		return nil
	}

	termCols, termRows := queryTerminalSize()
	viewMode := initialOpts.ViewMode
	if viewMode == "" {
		viewMode = ViewSession
	}
	view := ViewState{
		Width:     resolveWatchWidth(widthOverride, termCols),
		Height:    termRows,
		Lang:      effectiveLang(initialLang),
		ViewMode:  viewMode,
		ScopeID:   strings.TrimSpace(initialOpts.ScopeID),
		SessionID: strings.TrimSpace(initialOpts.SessionID),
	}

	var restoreOnce sync.Once
	restore := func() {
		restoreOnce.Do(func() {
			fmt.Print("\x1b[?25h\x1b[?1049l")
			_ = setTerminalMode(savedState)
		})
	}
	defer restore()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	winchCh := make(chan os.Signal, 2)
	signal.Notify(winchCh, syscall.SIGWINCH)
	defer signal.Stop(winchCh)

	if err := setTerminalMode("raw"); err != nil {
		return err
	}
	_ = setTerminalMode("-echo")
	fmt.Print("\x1b[?1049h\x1b[?25l")

	repoRoot := resolveRepoRoot(ctx, cwd)
	view.RepoRoot = repoRoot

	var (
		slowMu         sync.RWMutex
		styleToggleGen uint64
	)
	slowSnap := SlowSnapshot{
		Mode:                "organic",
		ResponseStyle:       profiles.StyleNormal,
		ResponseStyleSource: "default",
		Git:                 GitSummary{RepoName: "workspace"},
		RDDMode:             "on",
		RDDBackend:          "native",
		RDDStatus:           "loading",
	}

	probeDoneCh := make(chan struct{}, 4)
	slowTrigger := newRefreshTrigger()
	quotaTrigger := newRefreshTrigger()

	notifyRender := func() {
		select {
		case probeDoneCh <- struct{}{}:
		default:
		}
	}

	// Background slow-probe worker (git, profiles, RDD, Engram).
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-slowTrigger.ch:
			}
			for {
				if ctx.Err() != nil {
					return
				}
				ok, _ := slowTrigger.TakePending()
				if !ok {
					break
				}
				now := time.Now().UTC()
				slowMu.RLock()
				probeGen := styleToggleGen
				slowMu.RUnlock()
				res := CollectSlowSnapshot(ctx, repoRoot, now)
				slowMu.Lock()
				mergeSlowProbeResult(&slowSnap, res, styleToggleGen, probeGen)
				slowMu.Unlock()
				notifyRender()
			}
		}
	}()

	// Background quota refresh worker (60s TTL, non-blocking for 1s loop).
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-quotaTrigger.ch:
			}
			for {
				if ctx.Err() != nil {
					return
				}
				ok, force := quotaTrigger.TakePending()
				if !ok {
					break
				}
				ttl := quotaCacheTTL
				if force {
					ttl = 0
				}
				_, _ = telemetry.RefreshQuota(ctx, "", ttl)
				notifyRender()
			}
		}
	}()

	// Trigger initial async probes immediately.
	slowTrigger.Signal(false)
	quotaTrigger.Signal(false)

	keyCh := make(chan string, 16)
	go func() {
		buf := make([]byte, 16)
		for {
			n, rErr := os.Stdin.Read(buf)
			if rErr != nil || n == 0 {
				return
			}
			if k := parseWatchKey(buf[:n]); k != "" {
				select {
				case keyCh <- k:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	tick := time.NewTicker(interval)
	defer tick.Stop()

	slowTick := time.NewTicker(slowProbeTTL)
	defer slowTick.Stop()

	quotaTick := time.NewTicker(quotaCacheTTL)
	defer quotaTick.Stop()

	var lastDigest uint64
	hasRendered := false
	lastMaxScroll := 0

	renderNow := func() {
		now := time.Now().UTC()
		slowMu.RLock()
		slow := slowSnap
		slowMu.RUnlock()

		snap := &Snapshot{
			CollectedAt:          now,
			RepoRoot:             repoRoot,
			Mode:                 slow.Mode,
			Profile:              slow.Profile,
			ProfileSource:        slow.ProfileSource,
			ResponseStyle:        slow.ResponseStyle,
			ResponseStyleSource:  slow.ResponseStyleSource,
			ResponseStyleProfile: slow.ResponseStyleProfile,
			Lang:                 view.Lang,
			Git:                  slow.Git,
			RDDMode:              slow.RDDMode,
			RDDBackend:           slow.RDDBackend,
			RDDBackendVersion:    slow.RDDBackendVersion,
			RDDStatus:            slow.RDDStatus,
			RDDLineage:           slow.RDDLineage,
			RDDReviewDue:         slow.RDDReviewDue,
			RDDTier:              slow.RDDTier,
			EngramOK:             slow.EngramOK,
			EngramVersion:        slow.EngramVersion,
			EngramMode:           slow.EngramMode,
		}
		MergeFastState(ctx, snap, repoRoot, CollectOptions{
			CacheOnlyQuota: true,
			ViewMode:       view.ViewMode,
			ScopeID:        view.ScopeID,
			SessionID:      view.SessionID,
		}, now)
		reconcilePinnedSession(&view, snap)

		frame, maxScroll := RenderFrame(snap, view, color)
		lastMaxScroll = maxScroll
		if view.ScrollOffset > maxScroll {
			view.ScrollOffset = maxScroll
			frame, maxScroll = RenderFrame(snap, view, color)
			lastMaxScroll = maxScroll
		}

		digest := frameDigest(frame)
		if !hasRendered || digest != lastDigest {
			lastDigest = digest
			hasRendered = true
			fmt.Print("\x1b[H\x1b[2J" + formatWatchFrame(frame))
		}
	}

	renderNow()

	for {
		select {
		case <-sigCh:
			cancel()
			restore()
			return nil

		case <-winchCh:
			cols, rows := queryTerminalSize()
			view.Width = resolveWatchWidth(widthOverride, cols)
			view.Height = rows
			renderNow()

		case <-tick.C:
			renderNow()

		case <-slowTick.C:
			slowTrigger.Signal(false)

		case <-quotaTick.C:
			quotaTrigger.Signal(false)

		case <-probeDoneCh:
			renderNow()

		case k := <-keyCh:
			quit, refresh, toggledStyle := applyWatchKeyWithStyle(&view, k, lastMaxScroll)
			if quit {
				cancel()
				restore()
				return nil
			}
			if refresh {
				if toggledStyle != nil {
					slowMu.Lock()
					styleToggleGen++
					slowSnap.ResponseStyle = toggledStyle.Style
					slowSnap.ResponseStyleSource = toggledStyle.Source
					slowSnap.ResponseStyleProfile = toggledStyle.Profile
					slowMu.Unlock()
				}
				slowTrigger.Signal(false)
				if k == "r" || k == "R" {
					quotaTrigger.Signal(true)
				}
			}
			renderNow()
		}
	}
}

type refreshTrigger struct {
	mu      sync.Mutex
	pending bool
	force   bool
	ch      chan struct{}
}

func newRefreshTrigger() *refreshTrigger {
	return &refreshTrigger{ch: make(chan struct{}, 1)}
}

func (t *refreshTrigger) Signal(force bool) {
	t.mu.Lock()
	t.pending = true
	if force {
		t.force = true
	}
	t.mu.Unlock()
	select {
	case t.ch <- struct{}{}:
	default:
	}
}

func (t *refreshTrigger) TakePending() (ok bool, force bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.pending {
		return false, false
	}
	force = t.force
	t.pending = false
	t.force = false
	return true, force
}

func reconcilePinnedSession(view *ViewState, snap *Snapshot) {
	if view == nil || snap == nil {
		return
	}
	view.Sessions = snap.Sessions
	view.ActiveSessionID = snap.SessionID
	pinned := strings.TrimSpace(view.SessionID)
	if !strings.EqualFold(strings.TrimSpace(view.ViewMode), ViewProject) && pinned != "" &&
		len(snap.Sessions) > 0 && !sessionListContains(snap.Sessions, pinned) {
		view.SessionID = ""
	}
}

func resolveWatchWidth(override, termCols int) int {
	if override > 0 {
		return ClampWidth(override)
	}
	if termCols <= 0 {
		return DefaultWidth
	}
	return ClampWidth(termCols)
}

func formatWatchFrame(frame string) string {
	return strings.ReplaceAll(strings.TrimSuffix(frame, "\n"), "\n", "\r\n")
}

func frameDigest(frame string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(frame))
	return h.Sum64()
}

func mergeSlowProbeResult(dst *SlowSnapshot, res SlowSnapshot, curGen, probeGen uint64) {
	if curGen != probeGen {
		res.ResponseStyle = dst.ResponseStyle
		res.ResponseStyleSource = dst.ResponseStyleSource
		res.ResponseStyleProfile = dst.ResponseStyleProfile
	}
	*dst = res
}

func applyWatchKey(view *ViewState, key string, maxScroll int) (quit bool, refresh bool) {
	quit, refresh, _ = applyWatchKeyWithStyle(view, key, maxScroll)
	return quit, refresh
}

func applyWatchKeyWithStyle(view *ViewState, key string, maxScroll int) (quit bool, refresh bool, toggledStyle *profiles.ResolvedStyle) {
	switch key {
	case "q", "Q", "ctrl+c":
		return true, false, nil
	case "r", "R":
		return false, true, nil
	case "v", "V":
		if strings.EqualFold(strings.TrimSpace(view.ViewMode), ViewProject) {
			view.ViewMode = ViewSession
			view.SessionID = ""
		} else {
			view.ViewMode = ViewProject
		}
		view.ScrollOffset = 0
		return false, true, nil
	case "s", "S":
		cycleWatchSession(view)
		view.ScrollOffset = 0
		return false, true, nil
	case "l", "L":
		view.Lang = ToggleLang(view.Lang)
		_ = telemetry.SaveUILang(view.Lang)
		return false, false, nil
	case "t", "T":
		updated, ok := toggleResponseStyle(view.RepoRoot)
		if !ok {
			return false, false, nil
		}
		return false, true, &updated
	case "1", "2", "3", "4", "5", "6":
		idx := int(key[0] - '1')
		view.Folded[idx] = !view.Folded[idx]
		view.ScrollOffset = 0
	case "j", "down":
		if view.ScrollOffset < maxScroll {
			view.ScrollOffset++
		}
	case "k", "up":
		if view.ScrollOffset > 0 {
			view.ScrollOffset--
		}
	case "g":
		view.ScrollOffset = 0
	case "G":
		view.ScrollOffset = maxScroll
	}
	return false, false, nil
}

func toggleResponseStyle(repoRoot string) (profiles.ResolvedStyle, bool) {
	resolved, err := resolveNormalizedResponseStyle(repoRoot)
	if err != nil {
		return resolved, false
	}

	next := profiles.StylePlain
	if resolved.Style == profiles.StylePlain {
		next = profiles.StyleNormal
	}

	if resolved.Source == "repo" {
		if strings.TrimSpace(repoRoot) == "" {
			return resolved, false
		}
		if err := profiles.SetRepoStyle(repoRoot, next); err != nil {
			return resolved, false
		}
		resolved.Style = next
		return resolved, true
	}

	profileName := resolved.Profile
	if profileName == "" {
		if pName, _, _, pErr := profiles.ResolveEffectiveProfile(repoRoot); pErr == nil && pName != "" {
			profileName = pName
		} else if pf, _, lErr := profiles.LoadProfiles(); lErr == nil && pf != nil && pf.Active != "" {
			profileName = pf.Active
		} else {
			profileName = "default"
		}
	}
	if err := profiles.SetProfileStyle(profileName, next); err != nil {
		return resolved, false
	}
	resolved.Style = next
	resolved.Source = "profile:" + profileName
	resolved.Profile = profileName
	return resolved, true
}

func cycleWatchSession(view *ViewState) {
	if view == nil {
		return
	}
	if strings.EqualFold(strings.TrimSpace(view.ViewMode), ViewProject) {
		view.ViewMode = ViewSession
		if len(view.Sessions) > 0 {
			view.SessionID = view.Sessions[0].ConversationID
		} else {
			view.SessionID = ""
		}
		return
	}
	view.ViewMode = ViewSession
	if len(view.Sessions) == 0 {
		view.SessionID = ""
		return
	}
	manualPin := strings.TrimSpace(view.SessionID) != ""
	current := strings.TrimSpace(view.SessionID)
	if current == "" {
		current = strings.TrimSpace(view.ActiveSessionID)
	}
	curIdx := -1
	for i, sess := range view.Sessions {
		if sess.ConversationID == current {
			curIdx = i
			break
		}
	}
	if curIdx < 0 {
		view.SessionID = view.Sessions[0].ConversationID
		return
	}
	nextIdx := curIdx + 1
	if nextIdx >= len(view.Sessions) {
		if strings.TrimSpace(view.ScopeID) != "" && manualPin {
			view.SessionID = ""
		} else {
			view.SessionID = view.Sessions[0].ConversationID
		}
		return
	}
	view.SessionID = view.Sessions[nextIdx].ConversationID
}

func parseWatchKey(buf []byte) string {
	if len(buf) == 0 {
		return ""
	}
	switch buf[0] {
	case 3:
		return "ctrl+c"
	case 27:
		if len(buf) >= 3 && (buf[1] == '[' || buf[1] == 'O') {
			switch buf[2] {
			case 'A':
				return "up"
			case 'B':
				return "down"
			}
		}
		return ""
	default:
		return string(buf[0])
	}
}

func setTerminalMode(mode string) error {
	cmd := exec.Command("stty", mode)
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func saveTerminalState() (string, error) {
	cmd := exec.Command("stty", "-g")
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func queryTerminalSize() (int, int) {
	cmd := exec.Command("stty", "size")
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	if err != nil {
		return DefaultWidth, 40
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) != 2 {
		return DefaultWidth, 40
	}
	rows, errR := strconv.Atoi(fields[0])
	cols, errC := strconv.Atoi(fields[1])
	if errR != nil || errC != nil || cols <= 0 || rows <= 0 {
		return DefaultWidth, 40
	}
	return cols, rows
}
