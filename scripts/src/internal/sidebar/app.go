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
	"gentle-odd/internal/telemetry"
)

const (
	defaultRefreshMS = 1000
	minRefreshMS     = 100
	slowProbeTTL     = 2500 * time.Millisecond
)

// RunCLI executes `gentle-odd sidebar [--cwd <dir>] [--width <N>] [--snapshot] [--json] [--no-color] [--refresh <ms>]`.
func RunCLI(args []string) error {
	fs := flag.NewFlagSet("sidebar", flag.ContinueOnError)
	cwd := fs.String("cwd", "", "workspace directory")
	widthFlag := fs.Int("width", 0, "sidebar width in columns (38-64)")
	snapshotFlag := fs.Bool("snapshot", false, "print a single static snapshot and exit")
	jsonFlag := fs.Bool("json", false, "print collected snapshot as JSON and exit")
	noColor := fs.Bool("no-color", false, "disable ANSI colors")
	refreshMS := fs.Int("refresh", defaultRefreshMS, "watch refresh interval in milliseconds")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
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
		snap := CollectSnapshot(ctx, dir, CollectOptions{})
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(snap)
	}

	color := !*noColor && cliout.ColorEnabled(os.Stdout)

	if *snapshotFlag || !cliout.IsTerminal(os.Stdin) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		snap := CollectSnapshot(ctx, dir, CollectOptions{})
		w := ClampWidth(*widthFlag)
		fmt.Print(Render(snap, ViewState{Width: w}, color))
		return nil
	}

	interval := time.Duration(*refreshMS) * time.Millisecond
	if *refreshMS < minRefreshMS {
		interval = minRefreshMS * time.Millisecond
	}
	return runWatch(dir, *widthFlag, color, interval)
}

func runWatch(cwd string, widthOverride int, color bool, interval time.Duration) error {
	savedState, err := saveTerminalState()
	if err != nil {
		// Fall back cleanly to one-shot snapshot if stty is unavailable.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		snap := CollectSnapshot(ctx, cwd, CollectOptions{})
		fmt.Print(Render(snap, ViewState{Width: ClampWidth(widthOverride)}, color))
		return nil
	}

	termCols, termRows := queryTerminalSize()
	view := ViewState{
		Width:  resolveWatchWidth(widthOverride, termCols),
		Height: termRows,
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

	var slowMu sync.RWMutex
	slowSnap := SlowSnapshot{
		Mode:       "organic",
		Git:        GitSummary{RepoName: "workspace"},
		RDDMode:    "on",
		RDDBackend: "native",
		RDDStatus:  "loading",
	}

	probeDoneCh := make(chan struct{}, 4)
	slowTriggerCh := make(chan struct{}, 1)
	quotaTriggerCh := make(chan bool, 1) // bool = forceRefresh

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
			case <-slowTriggerCh:
			}
			now := time.Now().UTC()
			res := CollectSlowSnapshot(ctx, repoRoot, now)
			slowMu.Lock()
			slowSnap = res
			slowMu.Unlock()
			notifyRender()
		}
	}()

	// Background quota refresh worker (60s TTL, non-blocking for 1s loop).
	go func() {
		for {
			var force bool
			select {
			case <-ctx.Done():
				return
			case force = <-quotaTriggerCh:
			}
			ttl := quotaCacheTTL
			if force {
				ttl = 0
			}
			_, _ = telemetry.RefreshQuota(ctx, "", ttl)
			notifyRender()
		}
	}()

	// Trigger initial async probes immediately.
	select {
	case slowTriggerCh <- struct{}{}:
	default:
	}
	select {
	case quotaTriggerCh <- false:
	default:
	}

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
			CollectedAt:       now,
			RepoRoot:          repoRoot,
			Mode:              slow.Mode,
			Profile:           slow.Profile,
			ProfileSource:     slow.ProfileSource,
			Git:               slow.Git,
			RDDMode:           slow.RDDMode,
			RDDBackend:        slow.RDDBackend,
			RDDBackendVersion: slow.RDDBackendVersion,
			RDDStatus:         slow.RDDStatus,
			RDDLineage:        slow.RDDLineage,
			RDDReviewDue:      slow.RDDReviewDue,
			RDDTier:           slow.RDDTier,
			EngramOK:          slow.EngramOK,
			EngramVersion:     slow.EngramVersion,
		}
		MergeFastState(ctx, snap, repoRoot, CollectOptions{CacheOnlyQuota: true}, now)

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
			select {
			case slowTriggerCh <- struct{}{}:
			default:
			}

		case <-quotaTick.C:
			select {
			case quotaTriggerCh <- false:
			default:
			}

		case <-probeDoneCh:
			renderNow()

		case k := <-keyCh:
			quit, refresh := applyWatchKey(&view, k, lastMaxScroll)
			if quit {
				cancel()
				restore()
				return nil
			}
			if refresh {
				select {
				case slowTriggerCh <- struct{}{}:
				default:
				}
				select {
				case quotaTriggerCh <- true:
				default:
				}
			}
			renderNow()
		}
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

func applyWatchKey(view *ViewState, key string, maxScroll int) (quit bool, refresh bool) {
	switch key {
	case "q", "Q", "ctrl+c":
		return true, false
	case "r", "R":
		return false, true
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
	return false, false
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
