package tui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gentle-odd/internal/gitutil"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/rdd"
)

// Key represents a parsed terminal keypress.
type Key string

const (
	KeyUp        Key = "up"
	KeyDown      Key = "down"
	KeyLeft      Key = "left"
	KeyRight     Key = "right"
	KeyEnter     Key = "enter"
	KeySpace     Key = "space"
	KeyTab       Key = "tab"
	KeyEsc       Key = "esc"
	KeyBackspace Key = "backspace"
	KeyCtrlC     Key = "ctrl+c"
)

const (
	TabModes = 0
	TabRoles = 1
	TabRDD   = 2
)

// Overlay identifies an active modal dialog so users never need hidden hotkeys.
type Overlay int

const (
	OverlayNone Overlay = iota
	OverlayProfilePicker
	OverlayNewProfile
	OverlayRoleEditor
	OverlayModelPicker
	OverlayRenameProfile
	OverlayConfirmDeleteProfile
)

var effortOrder = []string{"", "low", "medium", "high", "xhigh", "max"}

// App holds the complete pure interactive state for `gentle-odd`.
type App struct {
	Cwd            string
	Width          int
	Height         int
	IsGitRepo      bool
	Tab            int
	Cursor         [3]int
	Overlay        Overlay
	Profiles       *profiles.ProfilesFile
	ProfileNames   []string
	ActiveProfile  string
	ProfileSource  string
	RepoPinned     string
	RepoMode       string
	EffectiveMode  profiles.ResolvedMode
	RepoStyle      string
	RepoStyleSet   bool
	EffectiveStyle profiles.ResolvedStyle
	RDDState       rdd.RDDModeState
	EngramStatus   string
	Models         []string
	ModelsLive     bool
	Assessment     *rdd.Assessment
	AssessErr      string
	ActiveTasks    []string
	CommitSlice    string
	StatusToast    string
	ToastIsError   bool
	Quit           bool

	// Overlay state
	PickerCursor     int
	PickerQuery      string
	PickerForFallbck bool
	RoleEditorRole   string
	RoleEditorCursor int // 0=Model, 1=Effort, 2=Fallbacks
	FallbackSel      int // selected fallback index in role editor; -1 = none
	NewProfileInput  string
	NewProfileMode   string
	RenameInput      string
	DeleteTarget     string
}

// NewApp initializes the TUI state from live disk/git/engram state.
func NewApp(cwd string, models []string, liveModels bool) *App {
	if strings.TrimSpace(cwd) == "" {
		cwd, _ = os.Getwd()
	}
	if len(models) == 0 {
		models = append([]string(nil), DefaultModelCatalog...)
	}
	a := &App{
		Cwd:            cwd,
		Width:          92,
		Height:         28,
		Models:         models,
		ModelsLive:     liveModels,
		NewProfileMode: profiles.ModeOrganic,
		FallbackSel:    -1,
	}
	a.Refresh()
	return a
}

// SetSize updates the terminal viewport dimensions safely.
func (a *App) SetSize(width, height int) {
	if width >= 54 {
		a.Width = width
	}
	if height >= 16 {
		a.Height = height
	}
}

// Refresh reloads profile, RDD, Engram, tasks, and git assessment state.
func (a *App) Refresh() {
	defer a.clampFallbackSelection()
	_, gitErr := rdd.RepoGitDir(a.Cwd)
	a.IsGitRepo = gitErr == nil

	name, src, pf, err := profiles.ResolveEffectiveProfile(a.Cwd)
	if err != nil || pf == nil {
		pf = profiles.DefaultProfiles()
		name = pf.Active
		src = "default"
	}
	a.Profiles = pf
	a.ActiveProfile = name
	a.ProfileSource = src
	names := make([]string, 0, len(pf.Profiles))
	for k := range pf.Profiles {
		names = append(names, k)
	}
	sort.Strings(names)
	a.ProfileNames = names

	a.RepoPinned = profiles.ReadRepoPin(a.Cwd)
	a.RepoMode = profiles.ReadRepoMode(a.Cwd)
	a.EffectiveMode = profiles.ResolveEffectiveMode(a.Cwd)
	var repoStyleErr error
	if repoStyle, repoStyleSet, err := profiles.ReadRepoStyle(a.Cwd); err != nil {
		repoStyleErr = err
		a.RepoStyle = ""
		a.RepoStyleSet = false
	} else {
		a.RepoStyle = repoStyle
		a.RepoStyleSet = repoStyleSet
	}
	effStyle, _ := profiles.ResolveEffectiveStyle(a.Cwd)
	if effStyle.Style == "" {
		effStyle = profiles.ResolvedStyle{Style: profiles.StyleNormal, Source: "default", Profile: a.ActiveProfile}
	}
	a.EffectiveStyle = effStyle
	if repoStyleErr != nil && !a.ToastIsError {
		a.setToast(fmt.Sprintf("Warning: ignoring repo response-style override (%v)", repoStyleErr), false)
	}
	a.RDDState = rdd.ResolveMode(a.Cwd)
	a.EngramStatus = pingEngram()
	a.ActiveTasks = scanODDTasks(a.Cwd)
	if a.IsGitRepo {
		a.CommitSlice = gitutil.CommitSliceReport(a.Cwd)
		ass, aErr := rdd.Assess(rdd.AssessOptions{Cwd: a.Cwd, CommittedOnly: false})
		if aErr != nil {
			a.Assessment = nil
			a.AssessErr = aErr.Error()
		} else {
			a.Assessment = ass
			a.AssessErr = ""
		}
	} else {
		a.Assessment = nil
		a.AssessErr = "Not inside a git repository"
		a.CommitSlice = ""
	}
}

func pingEngram() string {
	url := strings.TrimSpace(os.Getenv("GENTLE_ODD_ENGRAM_HEALTH_URL"))
	if url == "" {
		url = "http://127.0.0.1:7437/health"
	}
	client := &http.Client{Timeout: 400 * time.Millisecond}
	resp, err := client.Get(url)
	if err != nil {
		return "offline"
	}
	defer resp.Body.Close()
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2048)).Decode(&body); err == nil && body.Version != "" {
		return "ok v" + body.Version
	}
	return "ok"
}

func scanODDTasks(cwd string) []string {
	entries, err := os.ReadDir(filepath.Join(cwd, "odd", "tasks"))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			out = append(out, "odd/tasks/"+e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func (a *App) setToast(msg string, isErr bool) {
	a.StatusToast = msg
	a.ToastIsError = isErr
}

// clampFallbackSelection keeps FallbackSel valid across Refresh/remove/clear:
// -1 when the role has no fallbacks, otherwise clamped into [0, len-1].
func (a *App) clampFallbackSelection() {
	if a.Profiles == nil || a.RoleEditorRole == "" || a.ActiveProfile == "" {
		return
	}
	n := len(a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole].Fallbacks)
	if n == 0 {
		a.FallbackSel = -1
		return
	}
	if a.FallbackSel < 0 {
		a.FallbackSel = 0
	}
	if a.FallbackSel >= n {
		a.FallbackSel = n - 1
	}
}

// FallbackCursor returns the selected fallback index in the role editor, or
// -1 when the role has no fallbacks / none is selected.
func (a *App) FallbackCursor() int {
	cur := a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole]
	if len(cur.Fallbacks) == 0 || a.FallbackSel < 0 {
		return -1
	}
	if a.FallbackSel >= len(cur.Fallbacks) {
		return len(cur.Fallbacks) - 1
	}
	return a.FallbackSel
}

func (a *App) maxRows() int {
	switch a.Tab {
	case TabModes:
		return 9 // 7 settings + Pin/Unpin + Create Profile (+ duplicate/rename/delete keys)
	case TabRoles:
		return len(profiles.ValidRoles)
	default:
		return 1
	}
}

// FilteredModels returns the list of selectable models matching PickerQuery (always includes "(inherit / none)").
func (a *App) FilteredModels() []string {
	q := strings.ToLower(strings.TrimSpace(a.PickerQuery))
	var out []string
	if q == "" || strings.Contains("inherit none default", q) {
		out = append(out, "")
	}
	for _, m := range a.Models {
		if q == "" || strings.Contains(strings.ToLower(m), q) {
			out = append(out, m)
		}
	}
	return out
}

// HandleKey routes a keypress to either the active modal overlay or the main view.
func (a *App) HandleKey(k Key) {
	if k == KeyCtrlC {
		a.Quit = true
		return
	}
	if a.Overlay != OverlayNone {
		a.handleOverlayKey(k)
		return
	}

	a.StatusToast = ""
	a.ToastIsError = false

	switch k {
	case "q", KeyEsc:
		a.Quit = true
		return
	case KeyTab:
		a.Tab = (a.Tab + 1) % 3
		return
	case "1":
		a.Tab = TabModes
		return
	case "2":
		a.Tab = TabRoles
		return
	case "3":
		a.Tab = TabRDD
		return
	case "r":
		if a.Tab == TabModes {
			// Modes tab: 'r' opens rename instead of refresh.
			if a.handleModesProfileKey(k) {
				return
			}
		}
		a.Refresh()
		a.setToast("Refreshed live status", false)
		return
	case KeyUp, "k":
		if a.Cursor[a.Tab] > 0 {
			a.Cursor[a.Tab]--
		}
		return
	case KeyDown, "j":
		if a.Cursor[a.Tab] < a.maxRows()-1 {
			a.Cursor[a.Tab]++
		}
		return
	}

	// Profile management keys on the Modes tab (before row actions so 'r' does
	// not shadow refresh and 'x'/Backspace stay delete affordances).
	if a.Tab == TabModes {
		if a.handleModesProfileKey(k) {
			return
		}
	}

	switch a.Tab {
	case TabModes:
		a.handleModesKey(k)
	case TabRoles:
		if k == KeyEnter || k == KeySpace || k == KeyRight {
			a.RoleEditorRole = profiles.ValidRoles[a.Cursor[TabRoles]]
			a.RoleEditorCursor = 0
			// Preselect the first pre-existing fallback so K/J/x work
			// immediately; -1 when the role has none.
			if cur := a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole]; len(cur.Fallbacks) > 0 {
				a.FallbackSel = 0
			} else {
				a.FallbackSel = -1
			}
			a.Overlay = OverlayRoleEditor
		}
	case TabRDD:
		if k == KeyEnter || k == KeySpace {
			a.Refresh()
			a.setToast("Re-ran RDD assess on workspace", false)
		}
	}
}

// handleModesProfileKey implements duplicate (c/d), rename (r), and delete
// (x/Backspace with confirmation) on the Modes tab. Returns true when handled.
// NOTE: 'r' here replaces the generic refresh shortcut on this tab only.
func (a *App) handleModesProfileKey(k Key) bool {
	if a.Profiles == nil {
		return false
	}
	switch k {
	case "c", "d":
		to := a.suggestDuplicateName(a.ActiveProfile)
		if err := profiles.DuplicateProfile(a.Profiles, a.ActiveProfile, to); err != nil {
			a.setToast(err.Error(), true)
			return true
		}
		if err := profiles.SaveProfiles(a.Profiles); err != nil {
			a.Refresh()
			a.setToast(err.Error(), true)
			return true
		}
		a.setToast(fmt.Sprintf("Duplicated profile %q -> %q", a.ActiveProfile, to), false)
		a.Refresh()
		return true
	case "r":
		a.RenameInput = a.ActiveProfile
		a.Overlay = OverlayRenameProfile
		return true
	case "x", KeyBackspace:
		if len(a.ProfileNames) <= 1 {
			a.setToast(fmt.Sprintf("Cannot delete the last remaining profile %q", a.ActiveProfile), true)
			return true
		}
		a.DeleteTarget = a.ActiveProfile
		a.Overlay = OverlayConfirmDeleteProfile
		return true
	}
	return false
}

func (a *App) suggestDuplicateName(base string) string {
	candidate := func(suffix string) string {
		if len(base)+len(suffix) <= 64 {
			return base + suffix
		}
		return base[:64-len(suffix)] + suffix
	}
	cand := candidate("-copy")
	if _, ok := a.Profiles.Profiles[cand]; !ok {
		return cand
	}
	for i := 2; ; i++ {
		cand = candidate(fmt.Sprintf("-copy-%d", i))
		if _, ok := a.Profiles.Profiles[cand]; !ok {
			return cand
		}
	}
}

func (a *App) handleModesKey(k Key) {
	delta := 0
	if k == KeyRight || k == KeyEnter || k == KeySpace {
		delta = 1
	} else if k == KeyLeft {
		delta = -1
	}
	if delta == 0 {
		return
	}

	switch a.Cursor[TabModes] {
	case 0: // Active Profile -> opens Profile Picker when Enter/Space, or cycles with Left/Right
		if k == KeyEnter || k == KeySpace {
			a.PickerCursor = max(0, indexOf(a.ProfileNames, a.ActiveProfile))
			a.Overlay = OverlayProfilePicker
			return
		}
		if len(a.ProfileNames) <= 1 {
			a.setToast("Only 1 profile exists — select '+ Create new profile' below", false)
			return
		}
		idx := indexOf(a.ProfileNames, a.ActiveProfile)
		next := a.ProfileNames[(idx+delta+len(a.ProfileNames))%len(a.ProfileNames)]
		a.Profiles.Active = next
		if err := profiles.SaveProfiles(a.Profiles); err != nil {
			a.Refresh()
			a.setToast(err.Error(), true)
			return
		}
		a.setToast("Active profile switched to "+next, false)
		a.Refresh()

	case 1: // Orchestrator Mode (Profile)
		if a.Profiles.Workflow == nil {
			a.Profiles.Workflow = map[string]profiles.ProfileWorkflow{}
		}
		wf := a.Profiles.Workflow[a.ActiveProfile]
		next := profiles.ModeFullDelegation
		if wf.OrchestratorMode == profiles.ModeFullDelegation {
			next = profiles.ModeOrganic
		}
		wf.OrchestratorMode = next
		a.Profiles.Workflow[a.ActiveProfile] = wf
		if err := profiles.SaveProfiles(a.Profiles); err != nil {
			a.Refresh()
			a.setToast(err.Error(), true)
			return
		}
		a.setToast(fmt.Sprintf("Profile %q mode -> %s", a.ActiveProfile, next), false)
		a.Refresh()

	case 2: // Orchestrator Mode (This Repo)
		if !a.IsGitRepo {
			a.setToast("Repo override requires a git repository", true)
			return
		}
		opts := []string{"", profiles.ModeOrganic, profiles.ModeFullDelegation}
		idx := max(0, indexOf(opts, a.RepoMode))
		next := opts[(idx+delta+len(opts))%len(opts)]
		if err := profiles.SetRepoMode(a.Cwd, next); err != nil {
			a.setToast(err.Error(), true)
			return
		}
		lbl := next
		if lbl == "" {
			lbl = "inherit"
		}
		a.setToast("This repo orchestrator mode -> "+lbl, false)
		a.Refresh()

	case 3: // Response Style (Profile)
		cur := profiles.EffectiveProfileStyle(*a.Profiles, a.ActiveProfile)
		next := profiles.StylePlain
		if cur == profiles.StylePlain {
			next = profiles.StyleNormal
		}
		if err := profiles.SetProfileStyle(a.ActiveProfile, next); err != nil {
			a.Refresh()
			a.setToast(err.Error(), true)
			return
		}
		a.Refresh()
		a.setToast(fmt.Sprintf("Profile %q style -> %s", a.ActiveProfile, next), false)

	case 4: // Response Style (This Repo)
		if !a.IsGitRepo {
			a.setToast("Repo override requires a git repository", true)
			return
		}
		opts := []string{"", profiles.StyleNormal, profiles.StylePlain}
		cur := ""
		if a.RepoStyleSet {
			cur = a.RepoStyle
		}
		idx := max(0, indexOf(opts, cur))
		next := opts[(idx+delta+len(opts))%len(opts)]
		var err error
		if next == "" {
			err = profiles.ClearRepoStyle(a.Cwd)
		} else {
			err = profiles.SetRepoStyle(a.Cwd, next)
		}
		if err != nil {
			a.setToast(err.Error(), true)
			return
		}
		lbl := next
		if lbl == "" {
			lbl = "inherit"
		}
		a.setToast("This repo response style -> "+lbl, false)
		a.Refresh()

	case 5: // RDD Switch (This Repo)
		if !a.IsGitRepo {
			a.setToast("Repo RDD switch requires a git repository", true)
			return
		}
		next := "off"
		if a.RDDState.Mode == "off" && a.RDDState.Source == "repo" {
			next = "on"
		}
		st, err := rdd.SetMode(a.Cwd, "repo", next)
		if err != nil {
			a.setToast(err.Error(), true)
			return
		}
		a.setToast(fmt.Sprintf("Repo RDD -> %s (effective: %s via %s)", next, st.Mode, st.Source), false)
		a.Refresh()

	case 6: // RDD Switch (Global)
		next := "off"
		if a.RDDState.Mode == "off" && a.RDDState.Source == "global" {
			next = "on"
		}
		st, err := rdd.SetMode(a.Cwd, "global", next)
		if err != nil {
			a.setToast(err.Error(), true)
			return
		}
		a.setToast(fmt.Sprintf("Global RDD -> %s (effective: %s via %s)", next, st.Mode, st.Source), false)
		a.Refresh()

	case 7: // Pin / Unpin active profile to this repo (visible action row)
		if !a.IsGitRepo {
			a.setToast("Pinning requires a git repository", true)
			return
		}
		if a.RepoPinned == a.ActiveProfile {
			if err := profiles.SetRepoPin(a.Cwd, ""); err != nil {
				a.setToast(err.Error(), true)
				return
			}
			a.setToast("Unpinned profile from this repo", false)
		} else {
			_ = profiles.SaveProfiles(a.Profiles)
			if err := profiles.SetRepoPin(a.Cwd, a.ActiveProfile); err != nil {
				a.setToast(err.Error(), true)
				return
			}
			a.setToast("Pinned profile "+a.ActiveProfile+" to this repo", false)
		}
		a.Refresh()

	case 8: // Create new profile (visible action row -> opens clean modal)
		a.NewProfileInput = ""
		a.NewProfileMode = profiles.ModeFullDelegation
		a.Overlay = OverlayNewProfile
	}
}

func (a *App) handleOverlayKey(k Key) {
	switch a.Overlay {
	case OverlayProfilePicker:
		switch k {
		case KeyEsc, "q":
			a.Overlay = OverlayNone
		case KeyUp, "k":
			if a.PickerCursor > 0 {
				a.PickerCursor--
			}
		case KeyDown, "j":
			if a.PickerCursor < len(a.ProfileNames)-1 {
				a.PickerCursor++
			}
		case KeyEnter, KeySpace:
			if a.PickerCursor >= 0 && a.PickerCursor < len(a.ProfileNames) {
				chosen := a.ProfileNames[a.PickerCursor]
				a.Profiles.Active = chosen
				if err := profiles.SaveProfiles(a.Profiles); err != nil {
					a.Refresh()
					a.setToast(err.Error(), true)
				} else {
					a.setToast("Active profile -> "+chosen, false)
					a.Refresh()
				}
			}
			a.Overlay = OverlayNone
		}

	case OverlayNewProfile:
		switch k {
		case KeyEsc:
			a.Overlay = OverlayNone
		case KeyTab, KeyLeft, KeyRight:
			if a.NewProfileMode == profiles.ModeOrganic {
				a.NewProfileMode = profiles.ModeFullDelegation
			} else {
				a.NewProfileMode = profiles.ModeOrganic
			}
		case KeyBackspace:
			if len(a.NewProfileInput) > 0 {
				a.NewProfileInput = a.NewProfileInput[:len(a.NewProfileInput)-1]
			}
		case KeyEnter:
			name := strings.TrimSpace(a.NewProfileInput)
			if name == "" {
				name = a.suggestProfileName()
			}
			if err := profiles.ValidateProfileName(name); err != nil {
				a.setToast(err.Error(), true)
				a.Overlay = OverlayNone
				return
			}
			if _, exists := a.Profiles.Profiles[name]; exists {
				a.setToast(fmt.Sprintf("Profile %q already exists", name), true)
				a.Overlay = OverlayNone
				return
			}
			cloned := map[string]profiles.RoleRouting{}
			for role, cfg := range a.Profiles.Profiles[a.ActiveProfile] {
				cloned[role] = profiles.RoleRouting{
					Model:     cfg.Model,
					Effort:    cfg.Effort,
					Fallbacks: append([]string(nil), cfg.Fallbacks...),
				}
			}
			a.Profiles.Profiles[name] = cloned
			if a.Profiles.Workflow == nil {
				a.Profiles.Workflow = map[string]profiles.ProfileWorkflow{}
			}
			mode := a.NewProfileMode
			if mode != profiles.ModeOrganic && mode != profiles.ModeFullDelegation {
				mode = profiles.ModeOrganic
			}
			wf := a.Profiles.Workflow[a.ActiveProfile]
			wf.OrchestratorMode = mode
			a.Profiles.Workflow[name] = wf
			a.Profiles.Active = name
			if err := profiles.SaveProfiles(a.Profiles); err != nil {
				a.Refresh()
				a.setToast(err.Error(), true)
			} else {
				a.setToast(fmt.Sprintf("Created & activated %q (%s)", name, mode), false)
				a.Refresh()
			}
			a.Overlay = OverlayNone
		default:
			if isAllowedProfileChar(k) && len(a.NewProfileInput) < 32 {
				a.NewProfileInput += string(k)
			}
		}

	case OverlayRenameProfile:
		switch k {
		case KeyEsc:
			a.Overlay = OverlayNone
		case KeyBackspace:
			if len(a.RenameInput) > 0 {
				a.RenameInput = a.RenameInput[:len(a.RenameInput)-1]
			}
		case KeyEnter:
			to := strings.TrimSpace(a.RenameInput)
			if to == a.ActiveProfile {
				a.Overlay = OverlayNone
				return
			}
			oldName := a.ActiveProfile
			if err := profiles.RenameProfile(a.Profiles, oldName, to); err != nil {
				a.setToast(err.Error(), true)
				a.Overlay = OverlayNone
				return
			}
			if err := profiles.SaveProfiles(a.Profiles); err != nil {
				a.Refresh()
				a.setToast(err.Error(), true)
				a.Overlay = OverlayNone
				return
			}
			profiles.SyncRepoPinOnRename(a.Cwd, oldName, to)
			a.setToast(fmt.Sprintf("Renamed profile -> %s", to), false)
			a.Refresh()
			a.Overlay = OverlayNone
		default:
			if isAllowedProfileChar(k) && len(a.RenameInput) < 64 {
				a.RenameInput += string(k)
			}
		}

	case OverlayConfirmDeleteProfile:
		switch k {
		case KeyEsc:
			a.Overlay = OverlayNone
		case KeyEnter, KeySpace:
			target := a.DeleteTarget
			if err := profiles.DeleteProfile(a.Profiles, target); err != nil {
				a.setToast(err.Error(), true)
				a.Overlay = OverlayNone
				return
			}
			if err := profiles.SaveProfiles(a.Profiles); err != nil {
				a.Refresh()
				a.setToast(err.Error(), true)
				a.Overlay = OverlayNone
				return
			}
			profiles.SyncRepoPinOnDelete(a.Cwd, target)
			a.setToast(fmt.Sprintf("Deleted profile %q", target), false)
			a.Refresh()
			a.Overlay = OverlayNone
		}

	case OverlayRoleEditor:
		cur := a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole]
		switch k {
		case KeyEsc, "q":
			a.Overlay = OverlayNone
		case KeyUp, "k", "K":
			if k == "K" && a.RoleEditorCursor == 2 {
				a.moveFallback(-1)
				return
			}
			if a.RoleEditorCursor > 0 {
				a.RoleEditorCursor--
			}
		case KeyDown, "j", "J":
			if k == "J" && a.RoleEditorCursor == 2 {
				a.moveFallback(1)
				return
			}
			if a.RoleEditorCursor < 2 {
				a.RoleEditorCursor++
			}
		case "[", "h":
			if a.RoleEditorCursor == 2 {
				a.selectFallback(-1)
			}
		case "]", "l":
			if a.RoleEditorCursor == 2 {
				a.selectFallback(1)
			}
		case "x":
			if a.RoleEditorCursor == 2 {
				a.removeFallback()
			}
		case "X":
			if a.RoleEditorCursor == 2 {
				a.clearFallbacks()
			}
		case KeyLeft, KeyRight:
			if a.RoleEditorCursor == 1 {
				delta := 1
				if k == KeyLeft {
					delta = -1
				}
				idx := max(0, indexOf(effortOrder, cur.Effort))
				cur.Effort = effortOrder[(idx+delta+len(effortOrder))%len(effortOrder)]
				a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole] = cur
				if err := profiles.SaveProfiles(a.Profiles); err != nil {
					a.Refresh()
					a.setToast(err.Error(), true)
				} else {
					lbl := cur.Effort
					if lbl == "" {
						lbl = "default"
					}
					a.setToast(fmt.Sprintf("%s effort -> %s", a.RoleEditorRole, lbl), false)
					a.Refresh()
				}
			}
		case KeyEnter, KeySpace:
			switch a.RoleEditorCursor {
			case 0: // Open searchable Model Picker for Primary Model
				a.PickerForFallbck = false
				a.PickerQuery = ""
				a.PickerCursor = max(0, indexOf(a.FilteredModels(), cur.Model))
				a.Overlay = OverlayModelPicker
			case 1: // Cycle Effort
				idx := max(0, indexOf(effortOrder, cur.Effort))
				cur.Effort = effortOrder[(idx+1)%len(effortOrder)]
				a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole] = cur
				if err := profiles.SaveProfiles(a.Profiles); err != nil {
					a.Refresh()
					a.setToast(err.Error(), true)
				} else {
					lbl := cur.Effort
					if lbl == "" {
						lbl = "default"
					}
					a.setToast(fmt.Sprintf("%s effort -> %s", a.RoleEditorRole, lbl), false)
					a.Refresh()
				}
			case 2: // Open searchable Model Picker to ADD a fallback
				a.PickerForFallbck = true
				a.PickerQuery = ""
				a.PickerCursor = 0
				a.Overlay = OverlayModelPicker
			}
		}

	case OverlayModelPicker:
		items := a.FilteredModels()
		switch k {
		case KeyEsc:
			a.Overlay = OverlayRoleEditor
		case KeyUp:
			if a.PickerCursor > 0 {
				a.PickerCursor--
			}
		case KeyDown:
			if a.PickerCursor < len(items)-1 {
				a.PickerCursor++
			}
		case KeyBackspace:
			if len(a.PickerQuery) > 0 {
				a.PickerQuery = a.PickerQuery[:len(a.PickerQuery)-1]
				a.PickerCursor = 0
			}
		case KeyEnter:
			if len(items) == 0 {
				return
			}
			if a.PickerCursor >= len(items) {
				a.PickerCursor = len(items) - 1
			}
			chosen := items[a.PickerCursor]
			cur := a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole]
			if a.PickerForFallbck {
				if chosen == "" {
					cur.Fallbacks = nil
					a.FallbackSel = -1
				} else {
					cur.Fallbacks = append(append([]string(nil), cur.Fallbacks...), chosen)
					a.FallbackSel = len(cur.Fallbacks) - 1
				}
			} else {
				cur.Model = chosen
			}
			a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole] = cur
			if err := profiles.SaveProfiles(a.Profiles); err != nil {
				a.Refresh()
				a.setToast(err.Error(), true)
			} else {
				lbl := chosen
				if lbl == "" {
					lbl = "(none / inherit)"
				}
				field := "model"
				if a.PickerForFallbck {
					field = "fallback"
				}
				a.setToast(fmt.Sprintf("%s %s -> %s", a.RoleEditorRole, field, lbl), false)
				a.Refresh()
			}
			a.Overlay = OverlayRoleEditor
		default:
			if isSearchChar(k) && len(a.PickerQuery) < 32 {
				a.PickerQuery += string(k)
				a.PickerCursor = 0
			}
		}
	}
}

// selectFallback moves the fallback selection by delta, clamped to the chain.
func (a *App) selectFallback(delta int) {
	sel := a.FallbackCursor()
	if sel < 0 {
		return
	}
	next := sel + delta
	if next < 0 {
		next = 0
	}
	if n := len(a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole].Fallbacks); next >= n {
		next = n - 1
	}
	a.FallbackSel = next
}

func (a *App) saveRoleFallbacks(cur profiles.RoleRouting, msg string) {
	a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole] = cur
	if err := profiles.SaveProfiles(a.Profiles); err != nil {
		a.Refresh()
		a.setToast(err.Error(), true)
	} else {
		a.setToast(msg, false)
		a.Refresh()
	}
}

func (a *App) moveFallback(delta int) {
	cur := a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole]
	sel := a.FallbackCursor()
	if sel < 0 {
		return
	}
	next := sel + delta
	if next < 0 || next >= len(cur.Fallbacks) {
		return
	}
	cur.Fallbacks[sel], cur.Fallbacks[next] = cur.Fallbacks[next], cur.Fallbacks[sel]
	a.FallbackSel = next
	a.saveRoleFallbacks(cur, fmt.Sprintf("%s fallback %d -> position %d", a.RoleEditorRole, sel+1, next+1))
}

func (a *App) removeFallback() {
	cur := a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole]
	sel := a.FallbackCursor()
	if sel < 0 {
		return
	}
	removed := cur.Fallbacks[sel]
	cur.Fallbacks = append(append([]string(nil), cur.Fallbacks[:sel]...), cur.Fallbacks[sel+1:]...)
	if len(cur.Fallbacks) == 0 {
		a.FallbackSel = -1
	} else if a.FallbackSel >= len(cur.Fallbacks) {
		a.FallbackSel = len(cur.Fallbacks) - 1
	}
	a.saveRoleFallbacks(cur, fmt.Sprintf("%s fallback removed: %s", a.RoleEditorRole, removed))
}

func (a *App) clearFallbacks() {
	cur := a.Profiles.Profiles[a.ActiveProfile][a.RoleEditorRole]
	if len(cur.Fallbacks) == 0 {
		return
	}
	cur.Fallbacks = nil
	a.FallbackSel = -1
	a.saveRoleFallbacks(cur, fmt.Sprintf("%s fallbacks cleared", a.RoleEditorRole))
}

func (a *App) suggestProfileName() string {
	base := a.NewProfileMode
	if _, ok := a.Profiles.Profiles[base]; !ok {
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s-%d", base, i)
		if _, ok := a.Profiles.Profiles[cand]; !ok {
			return cand
		}
	}
}

func isAllowedProfileChar(k Key) bool {
	if len(k) != 1 {
		return false
	}
	c := k[0]
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
}

func isSearchChar(k Key) bool {
	return isAllowedProfileChar(k)
}

func indexOf(items []string, target string) int {
	for i, it := range items {
		if it == target {
			return i
		}
	}
	return -1
}
