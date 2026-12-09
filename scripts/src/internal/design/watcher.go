package design

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultWatchPollInterval = 300 * time.Millisecond
	defaultWatchDebounce     = 150 * time.Millisecond
	watchMaxDepth            = 8
	watchMaxEntries          = 5000
)

// ChangeEvent describes a debounced filesystem change under designRoot.
// Slug is nil for root-level system.html / system.md changes.
type ChangeEvent struct {
	Slug *string `json:"slug"`
	File string  `json:"file"`
}

// WatcherOption configures a Watcher (primarily for deterministic tests).
type WatcherOption func(*Watcher)

// WithWatcherIntervals overrides poll and debounce durations when > 0.
func WithWatcherIntervals(poll, debounce time.Duration) WatcherOption {
	return func(w *Watcher) {
		if poll > 0 {
			w.pollInterval = poll
		}
		if debounce > 0 {
			w.debounce = debounce
		}
	}
}

type fileFingerprint struct {
	slug    *string
	file    string
	modNano int64
	size    int64
}

type pendingChange struct {
	slug   *string
	file   string
	fireAt time.Time
}

// Watcher is a pure-Go CGO_ENABLED=0 recursive directory poller over designRoot.
// It runs only while started and stops cleanly with zero goroutine leaks.
type Watcher struct {
	designRoot   string
	onChange     func(ChangeEvent)
	pollInterval time.Duration
	debounce     time.Duration

	mu      sync.Mutex
	running bool
	stopCh  chan struct{}
	doneCh  chan struct{}
}

// NewWatcher creates a stopped Watcher rooted at designRoot.
func NewWatcher(designRoot string, onChange func(ChangeEvent), opts ...WatcherOption) *Watcher {
	w := &Watcher{
		designRoot:   designRoot,
		onChange:     onChange,
		pollInterval: defaultWatchPollInterval,
		debounce:     defaultWatchDebounce,
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// Running reports whether the polling goroutine is currently active.
func (w *Watcher) Running() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.running
}

// Start begins polling designRoot if not already running.
func (w *Watcher) Start() {
	w.mu.Lock()
	if w.running {
		w.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	w.stopCh = stopCh
	w.doneCh = doneCh
	w.running = true
	w.mu.Unlock()

	baseline := w.snapshot()
	go w.loop(baseline, stopCh, doneCh)
}

// Stop halts polling and waits until the polling goroutine exits.
func (w *Watcher) Stop() {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return
	}
	stopCh := w.stopCh
	doneCh := w.doneCh
	w.running = false
	w.stopCh = nil
	w.doneCh = nil
	w.mu.Unlock()

	close(stopCh)
	<-doneCh
}

func (w *Watcher) loop(prev map[string]fileFingerprint, stopCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)

	pollTicker := time.NewTicker(w.pollInterval)
	defer pollTicker.Stop()

	pending := make(map[string]pendingChange)
	var debounceTimer *time.Timer
	var debounceC <-chan time.Time

	stopDebounceTimer := func() {
		if debounceTimer != nil {
			if !debounceTimer.Stop() {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
		}
		debounceC = nil
	}
	defer stopDebounceTimer()

	resetDebounceTimer := func(now time.Time) {
		if len(pending) == 0 {
			stopDebounceTimer()
			return
		}
		var earliest time.Time
		first := true
		for _, item := range pending {
			if first || item.fireAt.Before(earliest) {
				earliest = item.fireAt
				first = false
			}
		}
		wait := earliest.Sub(now)
		if wait < 0 {
			wait = 0
		}
		if debounceTimer == nil {
			debounceTimer = time.NewTimer(wait)
		} else {
			if !debounceTimer.Stop() {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
			debounceTimer.Reset(wait)
		}
		debounceC = debounceTimer.C
	}

	for {
		select {
		case <-stopCh:
			return

		case <-pollTicker.C:
			next := w.snapshot()
			now := time.Now()
			changed := false

			for key, cur := range next {
				old, existed := prev[key]
				if !existed || old.modNano != cur.modNano || old.size != cur.size {
					pending[key] = pendingChange{
						slug:   cur.slug,
						file:   cur.file,
						fireAt: now.Add(w.debounce),
					}
					changed = true
				}
			}
			for key, old := range prev {
				if _, exists := next[key]; !exists {
					pending[key] = pendingChange{
						slug:   old.slug,
						file:   old.file,
						fireAt: now.Add(w.debounce),
					}
					changed = true
				}
			}
			prev = next
			if changed {
				resetDebounceTimer(now)
			}

		case <-debounceC:
			now := time.Now()
			var ready []ChangeEvent
			for key, item := range pending {
				if !item.fireAt.After(now) {
					ready = append(ready, ChangeEvent{
						Slug: item.slug,
						File: item.file,
					})
					delete(pending, key)
				}
			}
			resetDebounceTimer(now)
			sort.Slice(ready, func(i, j int) bool {
				si, sj := "", ""
				if ready[i].Slug != nil {
					si = *ready[i].Slug
				}
				if ready[j].Slug != nil {
					sj = *ready[j].Slug
				}
				if si != sj {
					return si < sj
				}
				return ready[i].File < ready[j].File
			})
			for _, ev := range ready {
				select {
				case <-stopCh:
					return
				default:
				}
				if w.onChange != nil {
					w.onChange(ev)
				}
			}
		}
	}
}

func (w *Watcher) snapshot() map[string]fileFingerprint {
	out := make(map[string]fileFingerprint)

	absRoot, err := filepath.Abs(w.designRoot)
	if err != nil {
		return out
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return out
	}
	rootInfo, err := os.Stat(realRoot)
	if err != nil || !rootInfo.IsDir() {
		return out
	}

	entries, err := os.ReadDir(realRoot)
	if err != nil {
		return out
	}

	count := 0
	for _, entry := range entries {
		if count >= watchMaxEntries {
			break
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}

		// Root-level system files.
		if name == "system.html" || name == "system.md" {
			target, err := filepath.EvalSymlinks(filepath.Join(realRoot, name))
			if err != nil || !Within(realRoot, target) || target == realRoot {
				continue
			}
			info, err := os.Stat(target)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			count++
			out[name] = fileFingerprint{
				slug:    nil,
				file:    name,
				modNano: info.ModTime().UnixNano(),
				size:    info.Size(),
			}
			continue
		}

		if !ValidSlug(name) {
			continue
		}
		if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		designDir, err := filepath.EvalSymlinks(filepath.Join(realRoot, name))
		if err != nil || !Within(realRoot, designDir) || designDir == realRoot {
			continue
		}
		dInfo, err := os.Stat(designDir)
		if err != nil || !dInfo.IsDir() {
			continue
		}

		slugCopy := name
		visited := map[string]struct{}{designDir: {}}
		walkDesignTree(designDir, designDir, &slugCopy, "", 1, &count, visited, out)
	}

	return out
}

func walkDesignTree(
	designRoot string,
	dir string,
	slug *string,
	relPrefix string,
	depth int,
	count *int,
	visited map[string]struct{},
	out map[string]fileFingerprint,
) {
	if depth > watchMaxDepth || *count >= watchMaxEntries {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if *count >= watchMaxEntries {
			return
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		rel := name
		if relPrefix != "" {
			rel = relPrefix + "/" + name
		}
		joined := filepath.Join(dir, name)

		isSymlink := entry.Type()&os.ModeSymlink != 0
		if isSymlink {
			resolved, err := filepath.EvalSymlinks(joined)
			if err != nil || !Within(designRoot, resolved) || resolved == designRoot {
				continue
			}
			info, err := os.Stat(resolved)
			if err != nil {
				continue
			}
			if info.IsDir() {
				if _, seen := visited[resolved]; seen {
					continue
				}
				visited[resolved] = struct{}{}
				walkDesignTree(designRoot, resolved, slug, rel, depth+1, count, visited, out)
				continue
			}
			if info.Mode().IsRegular() {
				if !isWatchedDesignFile(name) {
					continue
				}
				*count++
				out[*slug+"/"+rel] = fileFingerprint{
					slug:    slug,
					file:    rel,
					modNano: info.ModTime().UnixNano(),
					size:    info.Size(),
				}
			}
			continue
		}

		if entry.IsDir() {
			if _, seen := visited[joined]; seen {
				continue
			}
			visited[joined] = struct{}{}
			walkDesignTree(designRoot, joined, slug, rel, depth+1, count, visited, out)
			continue
		}

		if entry.Type().IsRegular() {
			if !isWatchedDesignFile(name) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			*count++
			out[*slug+"/"+rel] = fileFingerprint{
				slug:    slug,
				file:    rel,
				modNano: info.ModTime().UnixNano(),
				size:    info.Size(),
			}
		}
	}
}

func isWatchedDesignFile(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	_, ok := allowedFileTypes[ext]
	return ok
}
