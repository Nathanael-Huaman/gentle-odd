package profiles

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/gitutil"
)

// Ported from Gentleman-Programming/gentle-shell lib/agent-profiles.ts & lib/agent-profile-pin.ts.

const (
	ProfilesKind         = "gentle-odd.agent_model_profiles"
	ProfilesVersion      = 1
	ProfileExportKind    = "gentle-odd.agent_model_profile"
	ProfileExportVersion = 1

	ModeOrganic        = "organic"
	ModeFullDelegation = "full-delegation"

	StyleNormal = "normal"
	StylePlain  = "plain"
)

var (
	ValidRoles = []string{
		"gentle-ai-explore",
		"gentle-ai-worker",
		"gentle-ai-verify",
		"review-risk",
		"review-readability",
		"review-reliability",
		"review-resilience",
		"jd-judge-a",
		"jd-judge-b",
		"jd-fix-agent",
	}

	validRoleSet  = toSet(ValidRoles)
	validEfforts  = map[string]bool{"": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}
	profileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	reservedNames = map[string]bool{"__proto__": true, "constructor": true, "prototype": true}
)

func toSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, s := range items {
		m[s] = true
	}
	return m
}

// RoleRouting defines model, reasoning effort, and fallback chain for one agent role.
type RoleRouting struct {
	Model     string   `json:"model,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Fallbacks []string `json:"fallbacks,omitempty"`
}

// ProfileWorkflow holds per-profile orchestrator mode and response style settings.
type ProfileWorkflow struct {
	OrchestratorMode string `json:"orchestratorMode"`
	ResponseStyle    string `json:"response_style,omitempty"`
}

// ProfilesFile is persisted to global state as profiles.json.
type ProfilesFile struct {
	Kind     string                            `json:"kind"`
	Version  int                               `json:"version"`
	Active   string                            `json:"active"`
	Profiles map[string]map[string]RoleRouting `json:"profiles"`
	Workflow map[string]ProfileWorkflow        `json:"workflow,omitempty"`
}

type repoPinFile struct {
	Profile string `json:"profile"`
}

type repoModeFile struct {
	Mode string `json:"mode"`
}

type repoStyleFile struct {
	Style string `json:"style"`
}

// ResolvedMode reports the effective orchestrator mode and its deciding source.
type ResolvedMode struct {
	Mode    string `json:"mode"`
	Source  string `json:"source"`
	Profile string `json:"profile"`
}

// ResolvedStyle reports the effective response style and its deciding source.
type ResolvedStyle struct {
	Style   string `json:"style"`
	Source  string `json:"source"`
	Profile string `json:"profile,omitempty"`
}

// ResolvedRole reports the resolved model, effort, and fallbacks for a role.
type ResolvedRole struct {
	Role      string   `json:"role"`
	Model     string   `json:"model,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Fallbacks []string `json:"fallbacks,omitempty"`
	Profile   string   `json:"profile"`
	Source    string   `json:"source"`
}

// GlobalStateDir returns the persistent state directory for gentle-odd.
// Always resolves to ~/.gemini/config/plugins/gentle-odd/.state (unless
// GENTLE_ODD_STATE_DIR is set for tests) so hooks, CLI, and TUI share state
// even when Antigravity injects PLUGIN_DATA into hook processes.
func GlobalStateDir() string {
	if v := strings.TrimSpace(os.Getenv("GENTLE_ODD_STATE_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "gentle-odd-state")
	}
	return filepath.Join(home, ".gemini", "config", "plugins", "gentle-odd", ".state")
}

func profilesPath() string {
	return filepath.Join(GlobalStateDir(), "profiles.json")
}

// DefaultProfiles returns the built-in default profile structure without writing to disk.
func DefaultProfiles() *ProfilesFile {
	return &ProfilesFile{
		Kind:    ProfilesKind,
		Version: ProfilesVersion,
		Active:  "default",
		Profiles: map[string]map[string]RoleRouting{
			"default": {
				"gentle-ai-explore":  {Model: "gemini-4-carbon-low", Effort: "low", Fallbacks: []string{"gemini-4-hydrogen-low"}},
				"gentle-ai-worker":   {Model: "gemini-4-neon-high", Effort: "high", Fallbacks: []string{"claude-sonnet-5-5-high"}},
				"gentle-ai-verify":   {Model: "claude-sonnet-5-5-high", Effort: "high", Fallbacks: []string{"gemini-4-neon-high"}},
				"review-risk":        {Model: "claude-opus-5-5-medium", Effort: "medium", Fallbacks: []string{"gemini-4-neon-high"}},
				"review-readability": {Model: "gemini-4-carbon-medium", Effort: "medium"},
				"review-reliability": {Model: "gemini-4-neon-high", Effort: "high"},
				"review-resilience":  {Model: "claude-sonnet-5-5-high", Effort: "high"},
				"jd-judge-a":         {Model: "gemini-4-neon-high", Effort: "high"},
				"jd-judge-b":         {Model: "claude-opus-5-5-high", Effort: "high"},
				"jd-fix-agent":       {Model: "claude-sonnet-5-5-high", Effort: "high"},
			},
		},
		Workflow: map[string]ProfileWorkflow{
			"default": {OrchestratorMode: ModeOrganic},
		},
	}
}

// LoadProfiles reads profiles.json read-only, falling back to DefaultProfiles if absent.
func LoadProfiles() (*ProfilesFile, bool, error) {
	data, err := os.ReadFile(profilesPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultProfiles(), false, nil
		}
		return nil, false, err
	}
	var pf ProfilesFile
	if err := json.Unmarshal(data, &pf); err != nil {
		return nil, true, fmt.Errorf("parse profiles.json: %w", err)
	}
	if pf.Profiles == nil {
		pf.Profiles = map[string]map[string]RoleRouting{}
	}
	if pf.Workflow == nil {
		pf.Workflow = map[string]ProfileWorkflow{}
	}
	if pf.Active == "" {
		pf.Active = "default"
	}
	if _, ok := pf.Profiles[pf.Active]; !ok {
		pf.Profiles[pf.Active] = map[string]RoleRouting{}
	}
	return &pf, true, nil
}

// SaveProfiles writes profiles.json atomically with 0600 permissions.
func SaveProfiles(pf *ProfilesFile) error {
	pf.Kind = ProfilesKind
	pf.Version = ProfilesVersion
	return writeJSONAtomic(profilesPath(), pf)
}

func writeJSONAtomic(target string, v any) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d", target, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, target)
}

func repoGitCommonDir(cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	if paths, ok := gitutil.ResolveRepoPaths(cwd); ok && paths.CommonDir != "" {
		return paths.CommonDir
	}
	dir, err := gitutil.RunGit(cwd, "rev-parse", "--git-common-dir")
	if err != nil || dir == "" {
		return ""
	}
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	return filepath.Join(cwd, dir)
}

func readRepoPinFromCommonDir(gdir string) string {
	if gdir == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(gdir, "gentle-odd", "profile.json"))
	if err != nil {
		return ""
	}
	var pin repoPinFile
	if err := json.Unmarshal(data, &pin); err != nil {
		return ""
	}
	return strings.TrimSpace(pin.Profile)
}

func readRepoModeFromCommonDir(gdir string) string {
	if gdir == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(gdir, "gentle-odd", "orchestrator-mode.json"))
	if err != nil {
		return ""
	}
	var m repoModeFile
	if err := json.Unmarshal(data, &m); err != nil {
		return ""
	}
	if m.Mode == ModeOrganic || m.Mode == ModeFullDelegation {
		return m.Mode
	}
	return ""
}

func readRepoPin(cwd string) string {
	return readRepoPinFromCommonDir(repoGitCommonDir(cwd))
}

func readRepoMode(cwd string) string {
	return readRepoModeFromCommonDir(repoGitCommonDir(cwd))
}

// ReadRepoMode returns the repo-local orchestrator mode override, or "" if inherited.
func ReadRepoMode(cwd string) string {
	return readRepoMode(cwd)
}

// ReadRepoPin returns the repo-local pinned profile name, or "" if unpinned.
func ReadRepoPin(cwd string) string {
	return readRepoPin(cwd)
}

// SetRepoMode sets or clears (when mode == "") the repo-local orchestrator mode override.
func SetRepoMode(cwd, mode string) error {
	gdir := repoGitCommonDir(cwd)
	if gdir == "" {
		return fmt.Errorf("not inside a git repository")
	}
	target := filepath.Join(gdir, "gentle-odd", "orchestrator-mode.json")
	if mode == "" {
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if mode != ModeOrganic && mode != ModeFullDelegation {
		return fmt.Errorf("invalid mode %q", mode)
	}
	return writeJSONAtomic(target, repoModeFile{Mode: mode})
}

// NormalizeResponseStyle trims and lowercases raw input, mapping canonical
// values and supported aliases to StyleNormal or StylePlain.
func NormalizeResponseStyle(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case StyleNormal:
		return StyleNormal, nil
	case StylePlain, "non-technical", "nontechnical", "simple":
		return StylePlain, nil
	default:
		return "", fmt.Errorf("invalid response style %q (valid: %s | %s)", raw, StyleNormal, StylePlain)
	}
}

// ValidateResponseStyle validates a canonical stored or imported response style.
func ValidateResponseStyle(style string) error {
	if style == StyleNormal || style == StylePlain {
		return nil
	}
	return fmt.Errorf("invalid response style %q (valid: %s | %s)", style, StyleNormal, StylePlain)
}

func readRepoStyleFromCommonDir(gdir string) (string, bool, error) {
	if gdir == "" {
		return "", false, nil
	}
	data, err := os.ReadFile(filepath.Join(gdir, "gentle-odd", "response-style.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	var s repoStyleFile
	if err := json.Unmarshal(data, &s); err != nil {
		return "", false, fmt.Errorf("parse response-style.json: %w", err)
	}
	if err := ValidateResponseStyle(s.Style); err != nil {
		return "", false, fmt.Errorf("invalid response-style.json: %w", err)
	}
	return s.Style, true, nil
}

// ReadRepoStyle returns the repo-local response style override, whether one is
// present, and any read/validation error. Absent files or non-git directories
// return ("", false, nil).
func ReadRepoStyle(cwd string) (string, bool, error) {
	return readRepoStyleFromCommonDir(repoGitCommonDir(cwd))
}

// SetRepoStyle persists a normalized repo-local response style override at
// <git-common-dir>/gentle-odd/response-style.json with 0600 permissions.
func SetRepoStyle(cwd, style string) error {
	normalized, err := NormalizeResponseStyle(style)
	if err != nil {
		return err
	}
	gdir := repoGitCommonDir(cwd)
	if gdir == "" {
		return fmt.Errorf("not inside a git repository")
	}
	target := filepath.Join(gdir, "gentle-odd", "response-style.json")
	return writeJSONAtomic(target, repoStyleFile{Style: normalized})
}

// ClearRepoStyle removes the repo-local response style override so the repo
// inherits its profile's style.
func ClearRepoStyle(cwd string) error {
	gdir := repoGitCommonDir(cwd)
	if gdir == "" {
		return fmt.Errorf("not inside a git repository")
	}
	target := filepath.Join(gdir, "gentle-odd", "response-style.json")
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// SetProfileStyle updates a profile's response_style while preserving its
// existing OrchestratorMode.
func SetProfileStyle(profileName, style string) error {
	normalized, err := NormalizeResponseStyle(style)
	if err != nil {
		return err
	}
	pf, _, err := LoadProfiles()
	if err != nil {
		return err
	}
	if _, ok := pf.Profiles[profileName]; !ok {
		return fmt.Errorf("profile %q not found", profileName)
	}
	if pf.Workflow == nil {
		pf.Workflow = map[string]ProfileWorkflow{}
	}
	wf := pf.Workflow[profileName]
	if wf.OrchestratorMode == "" {
		wf.OrchestratorMode = ModeOrganic
	}
	wf.ResponseStyle = normalized
	pf.Workflow[profileName] = wf
	return SaveProfiles(pf)
}

// EffectiveProfileStyle returns the canonical response style configured on
// profileName, defaulting to StyleNormal.
func EffectiveProfileStyle(pf ProfilesFile, profileName string) string {
	if wf, ok := pf.Workflow[profileName]; ok && ValidateResponseStyle(wf.ResponseStyle) == nil {
		return wf.ResponseStyle
	}
	return StyleNormal
}

func resolveProfileStyle(pf *ProfilesFile, profileName string) ResolvedStyle {
	if pf != nil {
		if wf, ok := pf.Workflow[profileName]; ok && ValidateResponseStyle(wf.ResponseStyle) == nil {
			return ResolvedStyle{Style: wf.ResponseStyle, Source: "profile:" + profileName, Profile: profileName}
		}
	}
	return ResolvedStyle{Style: StyleNormal, Source: "default", Profile: profileName}
}

// ResolveEffectiveStyle resolves normal vs plain read-only with precedence:
// repo override ("repo") -> active/pinned profile ("profile:<name>") ->
// built-in normal ("default"). When an error is returned (such as a corrupt
// profiles.json or repo response-style.json), the returned ResolvedStyle is
// still a usable fallback ("default" normal when profile loading fails, or the
// resolved profile/"default" style when only the repo override fails).
func ResolveEffectiveStyle(cwd string) (ResolvedStyle, error) {
	gdir := repoGitCommonDir(cwd)
	profileName, _, pf, err := resolveEffectiveProfileWithCommonDir(gdir)
	if err != nil || pf == nil {
		return ResolvedStyle{Style: StyleNormal, Source: "default", Profile: "default"}, err
	}
	if repoStyle, ok, err := readRepoStyleFromCommonDir(gdir); err != nil {
		return resolveProfileStyle(pf, profileName), err
	} else if ok {
		return ResolvedStyle{Style: repoStyle, Source: "repo", Profile: profileName}, nil
	}
	return resolveProfileStyle(pf, profileName), nil
}

// SetRepoPin pins or unpins (when name == "") a profile to the repository.
func SetRepoPin(cwd, name string) error {
	gdir := repoGitCommonDir(cwd)
	if gdir == "" {
		return fmt.Errorf("not inside a git repository")
	}
	target := filepath.Join(gdir, "gentle-odd", "profile.json")
	if name == "" {
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeJSONAtomic(target, repoPinFile{Profile: name})
}

func resolveEffectiveProfileWithCommonDir(gdir string) (string, string, *ProfilesFile, error) {
	pf, exists, err := LoadProfiles()
	if err != nil {
		return "", "", nil, err
	}
	if pin := readRepoPinFromCommonDir(gdir); pin != "" {
		if _, ok := pf.Profiles[pin]; ok {
			return pin, "repo-pin", pf, nil
		}
	}
	src := "default"
	if exists {
		src = "global"
	}
	return pf.Active, src, pf, nil
}

// ResolveEffectiveProfile returns the active profile name and its source ("repo-pin", "global", or "default").
func ResolveEffectiveProfile(cwd string) (string, string, *ProfilesFile, error) {
	return resolveEffectiveProfileWithCommonDir(repoGitCommonDir(cwd))
}

// ResolveEffectiveMode resolves organic vs full-delegation read-only.
func ResolveEffectiveMode(cwd string) ResolvedMode {
	gdir := repoGitCommonDir(cwd)
	profileName, _, pf, err := resolveEffectiveProfileWithCommonDir(gdir)
	if err != nil || pf == nil {
		return ResolvedMode{Mode: ModeOrganic, Source: "default", Profile: "default"}
	}
	if repoMode := readRepoModeFromCommonDir(gdir); repoMode != "" {
		return ResolvedMode{Mode: repoMode, Source: "repo", Profile: profileName}
	}
	if wf, ok := pf.Workflow[profileName]; ok && (wf.OrchestratorMode == ModeOrganic || wf.OrchestratorMode == ModeFullDelegation) {
		return ResolvedMode{Mode: wf.OrchestratorMode, Source: "profile:" + profileName, Profile: profileName}
	}
	return ResolvedMode{Mode: ModeOrganic, Source: "default", Profile: profileName}
}

// ResolveRole resolves model, effort, and fallbacks for a role with CLI overrides winning.
func ResolveRole(cwd, role, modelOverride, effortOverride string) (ResolvedRole, error) {
	if !validRoleSet[role] {
		return ResolvedRole{}, fmt.Errorf("unknown role %q (valid: %s)", role, strings.Join(ValidRoles, ", "))
	}
	if !validEfforts[effortOverride] {
		return ResolvedRole{}, fmt.Errorf("invalid effort %q (valid: low, medium, high, xhigh, max)", effortOverride)
	}
	profileName, src, pf, err := ResolveEffectiveProfile(cwd)
	if err != nil {
		return ResolvedRole{}, err
	}
	entry := pf.Profiles[profileName][role]
	res := ResolvedRole{
		Role:      role,
		Model:     entry.Model,
		Effort:    entry.Effort,
		Fallbacks: append([]string(nil), entry.Fallbacks...),
		Profile:   profileName,
		Source:    src,
	}
	if strings.TrimSpace(modelOverride) != "" {
		res.Model = strings.TrimSpace(modelOverride)
		res.Source = "cli-override"
	}
	if strings.TrimSpace(effortOverride) != "" {
		res.Effort = strings.TrimSpace(effortOverride)
	}
	return res, nil
}

func isValidProfileName(name string) bool {
	return ValidateProfileName(name) == nil
}

// ValidateProfileName rejects empty/whitespace-only names, path separators,
// control characters, overlong names, and reserved record keys. It mirrors
// gentle-pi's PROFILE_NAME_PATTERN + reserved-names rule.
func ValidateProfileName(name string) error {
	if name == "" {
		return fmt.Errorf("invalid profile name: name must not be empty")
	}
	if strings.TrimSpace(name) != name {
		return fmt.Errorf("invalid profile name %q: leading or trailing whitespace", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("invalid profile name %q: control characters are not allowed", name)
		}
	}
	if strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("invalid profile name %q: path separators are not allowed", name)
	}
	if !profileNameRe.MatchString(name) {
		return fmt.Errorf("invalid profile name %q: use 1-64 characters (letters, numbers, '.', '_', '-') starting with a letter or number", name)
	}
	if reservedNames[name] {
		return fmt.Errorf("invalid profile name %q: name is reserved", name)
	}
	return nil
}

func cloneRoles(src map[string]RoleRouting) map[string]RoleRouting {
	out := make(map[string]RoleRouting, len(src))
	for role, cfg := range src {
		out[role] = RoleRouting{Model: cfg.Model, Effort: cfg.Effort, Fallbacks: append([]string(nil), cfg.Fallbacks...)}
	}
	return out
}

// DuplicateProfile deep-copies profile `from` (roles + workflow) to `to`.
func DuplicateProfile(pf *ProfilesFile, from, to string) error {
	if err := ValidateProfileName(from); err != nil {
		return err
	}
	if err := ValidateProfileName(to); err != nil {
		return err
	}
	cfg, ok := pf.Profiles[from]
	if !ok {
		return fmt.Errorf("profile %q not found", from)
	}
	if _, exists := pf.Profiles[to]; exists {
		return fmt.Errorf("profile %q already exists", to)
	}
	if pf.Profiles == nil {
		pf.Profiles = map[string]map[string]RoleRouting{}
	}
	if pf.Workflow == nil {
		pf.Workflow = map[string]ProfileWorkflow{}
	}
	pf.Profiles[to] = cloneRoles(cfg)
	if wf, ok := pf.Workflow[from]; ok {
		pf.Workflow[to] = wf
	}
	return nil
}

// RenameProfile moves profile `from` to `to`, updating Active and the
// per-profile workflow entry so no stale key survives.
func RenameProfile(pf *ProfilesFile, from, to string) error {
	if err := ValidateProfileName(from); err != nil {
		return err
	}
	if err := ValidateProfileName(to); err != nil {
		return err
	}
	cfg, ok := pf.Profiles[from]
	if !ok {
		return fmt.Errorf("profile %q not found", from)
	}
	if _, exists := pf.Profiles[to]; exists {
		return fmt.Errorf("profile %q already exists", to)
	}
	delete(pf.Profiles, from)
	pf.Profiles[to] = cfg
	if wf, ok := pf.Workflow[from]; ok {
		delete(pf.Workflow, from)
		pf.Workflow[to] = wf
	}
	if pf.Active == from {
		pf.Active = to
	}
	return nil
}

// DeleteProfile removes a profile and its workflow entry. Deleting the last
// remaining profile is refused; deleting the active profile moves Active to
// the first surviving profile (sorted).
func DeleteProfile(pf *ProfilesFile, name string) error {
	if err := ValidateProfileName(name); err != nil {
		return err
	}
	if _, ok := pf.Profiles[name]; !ok {
		return fmt.Errorf("profile %q not found", name)
	}
	if len(pf.Profiles) <= 1 {
		return fmt.Errorf("cannot delete the last remaining profile %q", name)
	}
	delete(pf.Profiles, name)
	delete(pf.Workflow, name)
	if pf.Active == name {
		names := make([]string, 0, len(pf.Profiles))
		for k := range pf.Profiles {
			names = append(names, k)
		}
		sort.Strings(names)
		pf.Active = names[0]
	}
	return nil
}

// ProfileExportPayload is the single-profile export/import document.
type ProfileExportPayload struct {
	Kind     string                 `json:"kind"`
	Version  int                    `json:"version"`
	Name     string                 `json:"name"`
	Roles    map[string]RoleRouting `json:"roles,omitempty"`
	Config   map[string]RoleRouting `json:"config,omitempty"`
	Workflow *ProfileWorkflow       `json:"workflow,omitempty"`
}

func (p *ProfileExportPayload) roles() map[string]RoleRouting {
	if len(p.Roles) > 0 {
		return p.Roles
	}
	return p.Config
}

// BuildExportPayload snapshots one profile into an export payload.
func BuildExportPayload(pf *ProfilesFile, name string) (*ProfileExportPayload, error) {
	cfg, ok := pf.Profiles[name]
	if !ok {
		return nil, fmt.Errorf("profile %q not found", name)
	}
	p := &ProfileExportPayload{
		Kind:    ProfileExportKind,
		Version: ProfileExportVersion,
		Name:    name,
		Roles:   cloneRoles(cfg),
	}
	if wf, ok := pf.Workflow[name]; ok {
		wfCopy := wf
		p.Workflow = &wfCopy
	}
	return p, nil
}

// ParseExportPayload validates an export payload: kind/version, profile name,
// known roles, and valid efforts. profiles.json itself is never touched here.
func ParseExportPayload(data []byte) (*ProfileExportPayload, error) {
	var p ProfileExportPayload
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("parse profile export: %w", err)
	}
	if p.Kind != ProfileExportKind {
		return nil, fmt.Errorf("invalid profile export kind %q (want %q)", p.Kind, ProfileExportKind)
	}
	if p.Version != ProfileExportVersion {
		return nil, fmt.Errorf("unsupported profile export version %d (want %d)", p.Version, ProfileExportVersion)
	}
	if err := ValidateProfileName(p.Name); err != nil {
		return nil, err
	}
	roles := p.roles()
	if len(roles) == 0 {
		return nil, fmt.Errorf("profile export %q has no role routing", p.Name)
	}
	for role, cfg := range roles {
		if !validRoleSet[role] {
			return nil, fmt.Errorf("unknown role %q in profile export %q (valid: %s)", role, p.Name, strings.Join(ValidRoles, ", "))
		}
		if !validEfforts[cfg.Effort] {
			return nil, fmt.Errorf("invalid effort %q for role %q in profile export %q", cfg.Effort, role, p.Name)
		}
		for _, m := range append([]string{cfg.Model}, cfg.Fallbacks...) {
			for _, r := range m {
				if r < 0x20 || r == 0x7f {
					return nil, fmt.Errorf("model id for role %q contains control characters", role)
				}
			}
		}
	}
	if p.Workflow != nil {
		if p.Workflow.OrchestratorMode != ModeOrganic && p.Workflow.OrchestratorMode != ModeFullDelegation {
			return nil, fmt.Errorf("invalid orchestrator mode %q in profile export %q", p.Workflow.OrchestratorMode, p.Name)
		}
		if p.Workflow.ResponseStyle != "" {
			if err := ValidateResponseStyle(p.Workflow.ResponseStyle); err != nil {
				return nil, fmt.Errorf("invalid response style %q in profile export %q (valid: %s | %s)", p.Workflow.ResponseStyle, p.Name, StyleNormal, StylePlain)
			}
		}
	}
	p.Roles = roles
	p.Config = nil
	return &p, nil
}

// SyncRepoPinOnRename best-effort rewrites a repo pin naming the old profile
// to the new name. Shared by the CLI and the TUI so a renamed pinned profile
// never leaves a dangling pin behind.
func SyncRepoPinOnRename(cwd, oldName, newName string) {
	if ReadRepoPin(cwd) == oldName {
		_ = SetRepoPin(cwd, newName)
	}
}

// SyncRepoPinOnDelete best-effort clears a repo pin naming the deleted
// profile. Shared by the CLI and the TUI so deleting a pinned profile never
// leaves a dangling pin on disk.
func SyncRepoPinOnDelete(cwd, deletedName string) {
	if ReadRepoPin(cwd) == deletedName {
		_ = SetRepoPin(cwd, "")
	}
}

func parseFlagSet(fs *flag.FlagSet, args []string) (bool, error) {
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return true, nil
	}
	return false, err
}

func isHelpArg(s string) bool {
	return s == "-h" || s == "--help"
}

func printProfileUsage() {
	fmt.Println(`gentle-odd profile — Manage agent model profiles, orchestrator mode, and response style

Usage:
  gentle-odd profile <list|show|create|use|pin|unpin|mode|style|set-role|duplicate|rename|delete|export|import> [flags]`)
}

// RunCLI handles `gentle-odd profile ...` subcommands.
func RunCLI(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: gentle-odd profile <list|show|create|use|pin|unpin|mode|style|set-role|duplicate|rename|delete|export|import>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "-h", "--help", "help":
		printProfileUsage()
		return nil

	case "list":
		fs := flag.NewFlagSet("profile list", flag.ContinueOnError)
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		names := make([]string, 0, len(pf.Profiles))
		for k := range pf.Profiles {
			names = append(names, k)
		}
		sort.Strings(names)
		if pretty {
			printProfileList(pf, names)
			return nil
		}
		return printJSON(map[string]any{
			"active":   pf.Active,
			"profiles": names,
			"workflow": pf.Workflow,
		})

	case "show":
		fs := flag.NewFlagSet("profile show", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "workspace directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		dir := resolveCWD(*cwd)
		name, src, pf, err := ResolveEffectiveProfile(dir)
		if err != nil {
			return err
		}
		mode := ResolveEffectiveMode(dir)
		style, err := ResolveEffectiveStyle(dir)
		if err != nil {
			return err
		}
		if pretty {
			printProfileShow(name, src, mode, style, pf.Profiles[name])
			return nil
		}
		return printJSON(map[string]any{
			"profile": name,
			"source":  src,
			"mode":    mode,
			"style":   style,
			"roles":   pf.Profiles[name],
		})

	case "create":
		if len(rest) == 0 {
			return fmt.Errorf("usage: gentle-odd profile create <name> [--mode organic|full-delegation] [--style normal|plain] [--pretty|--json]")
		}
		if isHelpArg(rest[0]) {
			fmt.Println("usage: gentle-odd profile create <name> [--mode organic|full-delegation] [--style normal|plain] [--pretty|--json]")
			return nil
		}
		name := rest[0]
		if !isValidProfileName(name) {
			return fmt.Errorf("invalid profile name %q", name)
		}
		fs := flag.NewFlagSet("profile create", flag.ContinueOnError)
		mode := fs.String("mode", ModeOrganic, "orchestrator mode")
		style := fs.String("style", "", "response style (normal|plain)")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest[1:]); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		if *mode != ModeOrganic && *mode != ModeFullDelegation {
			return fmt.Errorf("invalid mode %q (use organic or full-delegation)", *mode)
		}
		styleSet := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "style" {
				styleSet = true
			}
		})
		var normalizedStyle string
		if styleSet {
			normalizedStyle, err = NormalizeResponseStyle(*style)
			if err != nil {
				return err
			}
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		if _, exists := pf.Profiles[name]; exists {
			return fmt.Errorf("profile %q already exists", name)
		}
		// Clone active profile routing as starting point
		cloned := map[string]RoleRouting{}
		for role, cfg := range pf.Profiles[pf.Active] {
			cloned[role] = RoleRouting{
				Model:     cfg.Model,
				Effort:    cfg.Effort,
				Fallbacks: append([]string(nil), cfg.Fallbacks...),
			}
		}
		pf.Profiles[name] = cloned
		pf.Workflow[name] = ProfileWorkflow{
			OrchestratorMode: *mode,
			ResponseStyle:    normalizedStyle,
		}
		if err := SaveProfiles(pf); err != nil {
			return err
		}
		outStyle := normalizedStyle
		if outStyle == "" {
			outStyle = StyleNormal
		}
		if pretty {
			color := cliout.ColorEnabled(os.Stdout)
			printProfileAction("Created", []cliout.Row{
				{Label: "Profile", Value: cliout.Style(name, cliout.Cyan, color)},
				{Label: "Mode", Value: cliout.StatusBadge(*mode, color)},
				{Label: "Style", Value: cliout.Style(outStyle, styleColor(outStyle), color)},
			})
			return nil
		}
		return printJSON(map[string]any{"created": name, "mode": *mode, "style": outStyle})

	case "use":
		if len(rest) == 0 {
			return fmt.Errorf("usage: gentle-odd profile use <name> [--pretty|--json]")
		}
		if isHelpArg(rest[0]) {
			fmt.Println("usage: gentle-odd profile use <name> [--pretty|--json]")
			return nil
		}
		name := rest[0]
		fs := flag.NewFlagSet("profile use", flag.ContinueOnError)
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest[1:]); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		if _, exists := pf.Profiles[name]; !exists {
			return fmt.Errorf("profile %q not found", name)
		}
		pf.Active = name
		if err := SaveProfiles(pf); err != nil {
			return err
		}
		if pretty {
			color := cliout.ColorEnabled(os.Stdout)
			printProfileAction("Activated", []cliout.Row{
				{Label: "Active", Value: cliout.Style(name, cliout.Cyan, color)},
			})
			return nil
		}
		return printJSON(map[string]any{"active": name})

	case "pin":
		if len(rest) == 0 {
			return fmt.Errorf("usage: gentle-odd profile pin <name> [--cwd <dir>] [--pretty|--json]")
		}
		if isHelpArg(rest[0]) {
			fmt.Println("usage: gentle-odd profile pin <name> [--cwd <dir>] [--pretty|--json]")
			return nil
		}
		name := rest[0]
		fs := flag.NewFlagSet("profile pin", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest[1:]); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		if _, exists := pf.Profiles[name]; !exists {
			return fmt.Errorf("profile %q not found", name)
		}
		gdir := repoGitCommonDir(resolveCWD(*cwd))
		if gdir == "" {
			return fmt.Errorf("not inside a git repository")
		}
		pinPath := filepath.Join(gdir, "gentle-odd", "profile.json")
		if err := writeJSONAtomic(pinPath, repoPinFile{Profile: name}); err != nil {
			return err
		}
		if pretty {
			color := cliout.ColorEnabled(os.Stdout)
			printProfileAction("Pinned", []cliout.Row{
				{Label: "Pinned", Value: cliout.Style(name, cliout.Cyan, color)},
				{Label: "Path", Value: cliout.Style(cliout.SanitizeText(pinPath), cliout.Dim, color)},
			})
			return nil
		}
		return printJSON(map[string]any{"pinned": name, "path": pinPath})

	case "unpin":
		fs := flag.NewFlagSet("profile unpin", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		gdir := repoGitCommonDir(resolveCWD(*cwd))
		if gdir == "" {
			return fmt.Errorf("not inside a git repository")
		}
		pinPath := filepath.Join(gdir, "gentle-odd", "profile.json")
		if err := os.Remove(pinPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if pretty {
			color := cliout.ColorEnabled(os.Stdout)
			printProfileAction("Unpinned", []cliout.Row{
				{Label: "Status", Value: cliout.StatusBadge("ok", color) + " · repo pin cleared"},
			})
			return nil
		}
		return printJSON(map[string]any{"unpinned": true})

	case "mode":
		return runModeCLI(rest)

	case "style":
		return runStyleCLI(rest)

	case "set-role":
		if len(rest) == 0 {
			return fmt.Errorf("usage: gentle-odd profile set-role <role> --model <id> [--effort <level>] [--fallback <m1,m2>] [--profile <name>] [--pretty|--json]")
		}
		if isHelpArg(rest[0]) {
			fmt.Println("usage: gentle-odd profile set-role <role> --model <id> [--effort <level>] [--fallback <m1,m2>] [--profile <name>] [--pretty|--json]")
			return nil
		}
		role := rest[0]
		if !validRoleSet[role] {
			return fmt.Errorf("unknown role %q (valid: %s)", role, strings.Join(ValidRoles, ", "))
		}
		fs := flag.NewFlagSet("profile set-role", flag.ContinueOnError)
		model := fs.String("model", "", "model id")
		effort := fs.String("effort", "", "reasoning effort (low|medium|high|xhigh|max)")
		fallback := fs.String("fallback", "", "comma-separated fallback model ids")
		profileName := fs.String("profile", "", "target profile (default active)")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest[1:]); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		if !validEfforts[*effort] {
			return fmt.Errorf("invalid effort %q", *effort)
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		targetProfile := pf.Active
		if strings.TrimSpace(*profileName) != "" {
			targetProfile = strings.TrimSpace(*profileName)
		}
		if _, ok := pf.Profiles[targetProfile]; !ok {
			return fmt.Errorf("profile %q not found", targetProfile)
		}
		cur := pf.Profiles[targetProfile][role]
		if strings.TrimSpace(*model) != "" {
			cur.Model = strings.TrimSpace(*model)
		}
		if strings.TrimSpace(*effort) != "" {
			cur.Effort = strings.TrimSpace(*effort)
		}
		if strings.TrimSpace(*fallback) != "" {
			var fbs []string
			for _, item := range strings.Split(*fallback, ",") {
				if trimmed := strings.TrimSpace(item); trimmed != "" {
					fbs = append(fbs, trimmed)
				}
			}
			cur.Fallbacks = fbs
		}
		pf.Profiles[targetProfile][role] = cur
		if err := SaveProfiles(pf); err != nil {
			return err
		}
		if pretty {
			color := cliout.ColorEnabled(os.Stdout)
			rows := []cliout.Row{
				{Label: "Profile", Value: cliout.Style(targetProfile, cliout.Cyan, color)},
				{Label: "Role", Value: cliout.Style(role, cliout.Rose, color)},
				{Label: "Routing", Value: formatRoleRouting(cur, color)},
			}
			printProfileAction("Role Updated", rows)
			return nil
		}
		return printJSON(map[string]any{"profile": targetProfile, "role": role, "routing": cur})

	case "duplicate":
		if len(rest) > 0 && (isHelpArg(rest[0]) || (len(rest) > 1 && isHelpArg(rest[1]))) {
			fmt.Println("usage: gentle-odd profile duplicate <from> <to> [--pretty|--json]")
			return nil
		}
		if len(rest) < 2 {
			return fmt.Errorf("usage: gentle-odd profile duplicate <from> <to> [--pretty|--json]")
		}
		// Strict parsing BEFORE any mutation: no unexpected trailing args or flags.
		fs := flag.NewFlagSet("profile duplicate", flag.ContinueOnError)
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest[2:]); helped || err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("usage: gentle-odd profile duplicate <from> <to>: unexpected arguments %v", fs.Args())
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		if err := DuplicateProfile(pf, rest[0], rest[1]); err != nil {
			return err
		}
		if err := SaveProfiles(pf); err != nil {
			return err
		}
		if pretty {
			color := cliout.ColorEnabled(os.Stdout)
			printProfileAction("Duplicated", []cliout.Row{
				{Label: "From", Value: cliout.SanitizeText(rest[0])},
				{Label: "To", Value: cliout.Style(rest[1], cliout.Cyan, color)},
			})
			return nil
		}
		return printJSON(map[string]any{"duplicated": rest[1], "from": rest[0]})

	case "rename":
		if len(rest) > 0 && (isHelpArg(rest[0]) || (len(rest) > 1 && isHelpArg(rest[1]))) {
			fmt.Println("usage: gentle-odd profile rename <from> <to> [--cwd <dir>] [--pretty|--json]")
			return nil
		}
		if len(rest) < 2 {
			return fmt.Errorf("usage: gentle-odd profile rename <from> <to> [--cwd <dir>] [--pretty|--json]")
		}
		from, to := rest[0], rest[1]
		fs := flag.NewFlagSet("profile rename", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory (syncs its profile pin)")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest[2:]); helped || err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("usage: gentle-odd profile rename <from> <to> [--cwd <dir>]: unexpected arguments %v", fs.Args())
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		if err := RenameProfile(pf, from, to); err != nil {
			return err
		}
		if err := SaveProfiles(pf); err != nil {
			return err
		}
		SyncRepoPinOnRename(resolveCWD(*cwd), from, to)
		if pretty {
			color := cliout.ColorEnabled(os.Stdout)
			printProfileAction("Renamed", []cliout.Row{
				{Label: "From", Value: cliout.SanitizeText(from)},
				{Label: "To", Value: cliout.Style(to, cliout.Cyan, color)},
				{Label: "Active", Value: cliout.Style(pf.Active, cliout.Cyan, color)},
			})
			return nil
		}
		return printJSON(map[string]any{"renamed": to, "from": from, "active": pf.Active})

	case "delete":
		if len(rest) == 0 {
			return fmt.Errorf("usage: gentle-odd profile delete <name> [--cwd <dir>] [--pretty|--json]")
		}
		if isHelpArg(rest[0]) {
			fmt.Println("usage: gentle-odd profile delete <name> [--cwd <dir>] [--pretty|--json]")
			return nil
		}
		name := rest[0]
		fs := flag.NewFlagSet("profile delete", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "repository directory (clears its pin if it names the profile)")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest[1:]); helped || err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("usage: gentle-odd profile delete <name> [--cwd <dir>]: unexpected arguments %v", fs.Args())
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		if err := DeleteProfile(pf, name); err != nil {
			return err
		}
		if err := SaveProfiles(pf); err != nil {
			return err
		}
		SyncRepoPinOnDelete(resolveCWD(*cwd), name)
		if pretty {
			color := cliout.ColorEnabled(os.Stdout)
			printProfileAction("Deleted", []cliout.Row{
				{Label: "Deleted", Value: cliout.SanitizeText(name)},
				{Label: "Active", Value: cliout.Style(pf.Active, cliout.Cyan, color)},
			})
			return nil
		}
		return printJSON(map[string]any{"deleted": name, "active": pf.Active})

	case "export":
		if len(rest) == 0 {
			return fmt.Errorf("usage: gentle-odd profile export <name> [--out <file>] [--pretty|--json]")
		}
		if isHelpArg(rest[0]) {
			fmt.Println("usage: gentle-odd profile export <name> [--out <file>] [--pretty|--json]")
			return nil
		}
		name := rest[0]
		fs := flag.NewFlagSet("profile export", flag.ContinueOnError)
		outFile := fs.String("out", "", "write payload to file instead of stdout")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest[1:]); helped || err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("unexpected profile export arguments: %v", fs.Args())
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		outSet := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "out" {
				outSet = true
			}
		})
		if outSet && strings.TrimSpace(*outFile) == "" {
			return fmt.Errorf("profile export --out must not be empty")
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		payload, err := BuildExportPayload(pf, name)
		if err != nil {
			return err
		}
		if strings.TrimSpace(*outFile) != "" {
			data, err := json.MarshalIndent(payload, "", "  ")
			if err != nil {
				return err
			}
			data = append(data, '\n')
			if dir := filepath.Dir(*outFile); dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
			}
			if err := os.WriteFile(*outFile, data, 0o644); err != nil {
				return err
			}
			if pretty {
				color := cliout.ColorEnabled(os.Stdout)
				printProfileAction("Export", []cliout.Row{
					{Label: "Profile", Value: cliout.Style(name, cliout.Cyan, color)},
					{Label: "Out", Value: cliout.Style(*outFile, cliout.Cyan, color)},
				})
				return nil
			}
			return printJSON(map[string]any{"exported": name, "out": *outFile})
		}
		// Stdout export always emits raw JSON regardless of TTY or GENTLE_ODD_OUTPUT.
		return printJSON(payload)

	case "import":
		fs := flag.NewFlagSet("profile import", flag.ContinueOnError)
		inFile := fs.String("in", "", "profile export JSON file")
		nameOverride := fs.String("name", "", "import under this name instead of the payload name")
		force := fs.Bool("force", false, "overwrite an existing profile with the same name")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, rest); helped || err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("unexpected profile import arguments: %v", fs.Args())
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		nameSet := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "name" {
				nameSet = true
			}
		})
		if strings.TrimSpace(*inFile) == "" {
			return fmt.Errorf("usage: gentle-odd profile import --in <file> [--name <override>] [--force] [--pretty|--json]")
		}
		data, err := os.ReadFile(*inFile)
		if err != nil {
			return err
		}
		payload, err := ParseExportPayload(data)
		if err != nil {
			return err
		}
		target := payload.Name
		if nameSet {
			target = *nameOverride
		}
		if err := ValidateProfileName(target); err != nil {
			return err
		}
		pf, _, err := LoadProfiles()
		if err != nil {
			return err
		}
		_, exists := pf.Profiles[target]
		if exists && !*force {
			return fmt.Errorf("profile %q already exists (pass --force to overwrite)", target)
		}
		if pf.Profiles == nil {
			pf.Profiles = map[string]map[string]RoleRouting{}
		}
		if pf.Workflow == nil {
			pf.Workflow = map[string]ProfileWorkflow{}
		}
		pf.Profiles[target] = cloneRoles(payload.Roles)
		if payload.Workflow != nil {
			pf.Workflow[target] = *payload.Workflow
		} else if exists {
			delete(pf.Workflow, target)
		}
		if err := SaveProfiles(pf); err != nil {
			return err
		}
		if pretty {
			color := cliout.ColorEnabled(os.Stdout)
			printProfileAction("Imported", []cliout.Row{
				{Label: "Profile", Value: cliout.Style(target, cliout.Cyan, color)},
				{Label: "Forced", Value: fmt.Sprintf("%v", *force && exists)},
			})
			return nil
		}
		return printJSON(map[string]any{"imported": target, "forced": *force && exists})

	default:
		return fmt.Errorf("unknown profile subcommand %q", sub)
	}
}

func runModeCLI(args []string) error {
	if len(args) > 0 && (isHelpArg(args[0]) || args[0] == "help") {
		fmt.Println("usage: gentle-odd profile mode <status|set> [flags]")
		return nil
	}
	if len(args) == 0 || args[0] == "status" {
		fs := flag.NewFlagSet("profile mode status", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "workspace directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if len(args) > 0 {
			if helped, err := parseFlagSet(fs, args[1:]); helped || err != nil {
				return err
			}
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		m := ResolveEffectiveMode(resolveCWD(*cwd))
		if pretty {
			printOrchestratorMode(m)
			return nil
		}
		return printJSON(m)
	}
	if args[0] == "set" {
		if len(args) < 2 {
			return fmt.Errorf("usage: gentle-odd profile mode set <organic|full-delegation> [--scope profile|repo] [--cwd <dir>] [--pretty|--json]")
		}
		if isHelpArg(args[1]) {
			fmt.Println("usage: gentle-odd profile mode set <organic|full-delegation> [--scope profile|repo] [--cwd <dir>] [--pretty|--json]")
			return nil
		}
		mode := args[1]
		if mode != ModeOrganic && mode != ModeFullDelegation {
			return fmt.Errorf("invalid mode %q (use organic or full-delegation)", mode)
		}
		fs := flag.NewFlagSet("profile mode set", flag.ContinueOnError)
		scope := fs.String("scope", "profile", "scope: profile or repo")
		cwd := fs.String("cwd", "", "workspace directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, args[2:]); helped || err != nil {
			return err
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		dir := resolveCWD(*cwd)
		switch *scope {
		case "repo":
			gdir := repoGitCommonDir(dir)
			if gdir == "" {
				return fmt.Errorf("not inside a git repository")
			}
			target := filepath.Join(gdir, "gentle-odd", "orchestrator-mode.json")
			if err := writeJSONAtomic(target, repoModeFile{Mode: mode}); err != nil {
				return err
			}
			m := ResolveEffectiveMode(dir)
			if pretty {
				printOrchestratorMode(m)
				return nil
			}
			return printJSON(m)
		case "profile":
			profileName, _, pf, err := ResolveEffectiveProfile(dir)
			if err != nil {
				return err
			}
			if pf.Workflow == nil {
				pf.Workflow = map[string]ProfileWorkflow{}
			}
			wf := pf.Workflow[profileName]
			wf.OrchestratorMode = mode
			pf.Workflow[profileName] = wf
			if err := SaveProfiles(pf); err != nil {
				return err
			}
			m := ResolveEffectiveMode(dir)
			if pretty {
				printOrchestratorMode(m)
				return nil
			}
			return printJSON(m)
		default:
			return fmt.Errorf("invalid scope %q (use profile or repo)", *scope)
		}
	}
	return fmt.Errorf("usage: gentle-odd profile mode <status|set>")
}

func printEffectiveStyle(dir string, pretty bool) error {
	st, err := ResolveEffectiveStyle(dir)
	if err != nil {
		return err
	}
	if pretty {
		printResponseStyle(st)
		return nil
	}
	return printJSON(st)
}

func runStyleCLI(args []string) error {
	if len(args) > 0 && (isHelpArg(args[0]) || args[0] == "help") {
		fmt.Println("usage: gentle-odd profile style <status|set <normal|plain>|clear> [--scope profile|repo] [--cwd <dir>] [--pretty|--json]")
		return nil
	}
	if len(args) == 0 || args[0] == "status" {
		fs := flag.NewFlagSet("profile style status", flag.ContinueOnError)
		cwd := fs.String("cwd", "", "workspace directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if len(args) > 0 {
			if helped, err := parseFlagSet(fs, args[1:]); helped || err != nil {
				return err
			}
			if fs.NArg() != 0 {
				return fmt.Errorf("usage: gentle-odd profile style status [--cwd <dir>] [--pretty|--json]: unexpected arguments %v", fs.Args())
			}
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		return printEffectiveStyle(resolveCWD(*cwd), pretty)
	}
	if args[0] == "set" {
		if len(args) < 2 {
			return fmt.Errorf("usage: gentle-odd profile style set <normal|plain> [--scope profile|repo] [--cwd <dir>] [--pretty|--json]")
		}
		if isHelpArg(args[1]) {
			fmt.Println("usage: gentle-odd profile style set <normal|plain> [--scope profile|repo] [--cwd <dir>] [--pretty|--json]")
			return nil
		}
		normalized, err := NormalizeResponseStyle(args[1])
		if err != nil {
			return err
		}
		fs := flag.NewFlagSet("profile style set", flag.ContinueOnError)
		scope := fs.String("scope", "profile", "scope: profile or repo")
		cwd := fs.String("cwd", "", "workspace directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, args[2:]); helped || err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("usage: gentle-odd profile style set <normal|plain> [--scope profile|repo] [--cwd <dir>] [--pretty|--json]: unexpected arguments %v", fs.Args())
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		dir := resolveCWD(*cwd)
		switch *scope {
		case "repo":
			if err := SetRepoStyle(dir, normalized); err != nil {
				return err
			}
		case "profile":
			// Fail before mutating profiles.json if resolving the effective style
			// would error (for example, due to a corrupt repo response-style.json).
			st, err := ResolveEffectiveStyle(dir)
			if err != nil {
				return err
			}
			if err := SetProfileStyle(st.Profile, normalized); err != nil {
				return err
			}
		default:
			return fmt.Errorf("invalid scope %q (use profile or repo)", *scope)
		}
		return printEffectiveStyle(dir, pretty)
	}
	if args[0] == "clear" {
		fs := flag.NewFlagSet("profile style clear", flag.ContinueOnError)
		scope := fs.String("scope", "repo", "scope: repo")
		cwd := fs.String("cwd", "", "workspace directory")
		prettyFlag := cliout.RegisterOutputFlags(fs)
		if helped, err := parseFlagSet(fs, args[1:]); helped || err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("usage: gentle-odd profile style clear [--scope repo] [--cwd <dir>] [--pretty|--json]: unexpected arguments %v", fs.Args())
		}
		pretty, err := cliout.ResolveMode(fs, *prettyFlag)
		if err != nil {
			return err
		}
		switch *scope {
		case "repo":
			dir := resolveCWD(*cwd)
			if err := ClearRepoStyle(dir); err != nil {
				return err
			}
			return printEffectiveStyle(dir, pretty)
		case "profile":
			return fmt.Errorf("profile style clear only supports --scope repo (use 'gentle-odd profile style set normal --scope profile' to reset the profile default)")
		default:
			return fmt.Errorf("invalid scope %q (use repo)", *scope)
		}
	}
	return fmt.Errorf("usage: gentle-odd profile style <status|set <normal|plain>|clear>")
}

func resolveCWD(cwd string) string {
	if strings.TrimSpace(cwd) != "" {
		return cwd
	}
	d, _ := os.Getwd()
	return d
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func formatRoleRouting(cfg RoleRouting, color bool) string {
	model := cliout.SanitizeText(cfg.Model)
	if model == "" {
		model = "(inherit)"
	}
	effort := cliout.SanitizeText(cfg.Effort)
	if effort == "" {
		effort = "default"
	}
	val := cliout.Style(model, cliout.Cyan, color) + " " + cliout.Style("("+effort+")", cliout.Dim, color)
	if len(cfg.Fallbacks) > 0 {
		cleanFBs := make([]string, len(cfg.Fallbacks))
		for i, fb := range cfg.Fallbacks {
			cleanFBs[i] = cliout.SanitizeText(fb)
		}
		val += cliout.Style(" · fallback: "+strings.Join(cleanFBs, " → "), cliout.Dim, color)
	}
	return val
}

func printProfileAction(action string, rows []cliout.Row) {
	color := cliout.ColorEnabled(os.Stdout)
	fmt.Print(cliout.RenderBox("Gentle ODD · Profile "+cliout.SanitizeText(action), [][]cliout.Row{rows}, color))
}

func printOrchestratorMode(m ResolvedMode) {
	color := cliout.ColorEnabled(os.Stdout)
	modeName := cliout.SanitizeText(m.Mode)
	modeStyled := cliout.Style(modeName, cliout.Green, color)
	if modeName == ModeFullDelegation {
		modeStyled = cliout.Style(modeName, cliout.Amber, color)
	}
	rows := []cliout.Row{
		{Label: "Mode", Value: modeStyled},
		{Label: "Source", Value: cliout.Style(m.Source, cliout.Dim, color)},
		{Label: "Profile", Value: cliout.Style(m.Profile, cliout.Cyan, color)},
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · Orchestrator Mode", [][]cliout.Row{rows}, color))
}

func styleColor(style string) string {
	if style == StylePlain {
		return cliout.Cyan
	}
	return cliout.Green
}

func printResponseStyle(s ResolvedStyle) {
	color := cliout.ColorEnabled(os.Stdout)
	styleName := cliout.SanitizeText(s.Style)
	rows := []cliout.Row{
		{Label: "Style", Value: cliout.Style(styleName, styleColor(styleName), color)},
		{Label: "Source", Value: cliout.Style(s.Source, cliout.Dim, color)},
		{Label: "Profile", Value: cliout.Style(s.Profile, cliout.Cyan, color)},
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · Response Style", [][]cliout.Row{rows}, color))
}

func printProfileList(pf *ProfilesFile, names []string) {
	color := cliout.ColorEnabled(os.Stdout)
	activeMode := ModeOrganic
	if wf, ok := pf.Workflow[pf.Active]; ok && wf.OrchestratorMode != "" {
		activeMode = cliout.SanitizeText(wf.OrchestratorMode)
	}
	activeStyle := cliout.SanitizeText(EffectiveProfileStyle(*pf, pf.Active))
	modeColor := cliout.Green
	if activeMode == ModeFullDelegation {
		modeColor = cliout.Amber
	}
	sec1 := []cliout.Row{
		{Label: "Active", Value: cliout.Style(pf.Active, cliout.Cyan, color)},
		{Label: "Mode", Value: cliout.Style(activeMode, modeColor, color)},
		{Label: "Style", Value: cliout.Style(activeStyle, styleColor(activeStyle), color)},
	}
	var lines []string
	for _, n := range names {
		cleanName := cliout.SanitizeText(n)
		m := ModeOrganic
		if wf, ok := pf.Workflow[n]; ok && wf.OrchestratorMode != "" {
			m = cliout.SanitizeText(wf.OrchestratorMode)
		}
		st := cliout.SanitizeText(EffectiveProfileStyle(*pf, n))
		meta := cliout.Style("("+m+", "+st+")", cliout.Dim, color)
		if n == pf.Active {
			lines = append(lines, cliout.Style("* "+cleanName, cliout.Green, color)+" "+meta)
		} else {
			lines = append(lines, "  "+cleanName+" "+meta)
		}
	}
	sec2 := []cliout.Row{
		{Label: "Profiles", Value: strings.Join(lines, "\n")},
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · Profiles", [][]cliout.Row{sec1, sec2}, color))
}

func printProfileShow(name, src string, mode ResolvedMode, style ResolvedStyle, roles map[string]RoleRouting) {
	color := cliout.ColorEnabled(os.Stdout)
	modeName := cliout.SanitizeText(mode.Mode)
	modeColor := cliout.Green
	if modeName == ModeFullDelegation {
		modeColor = cliout.Amber
	}
	styleName := cliout.SanitizeText(style.Style)
	sec1 := []cliout.Row{
		{Label: "Profile", Value: cliout.Style(name, cliout.Cyan, color) + " " + cliout.Style("("+cliout.SanitizeText(src)+")", cliout.Dim, color)},
		{Label: "Mode", Value: cliout.Style(modeName, modeColor, color) + " " + cliout.Style("("+cliout.SanitizeText(mode.Source)+")", cliout.Dim, color)},
		{Label: "Style", Value: cliout.Style(styleName, styleColor(styleName), color) + " " + cliout.Style("("+cliout.SanitizeText(style.Source)+")", cliout.Dim, color)},
	}
	var sec2 []cliout.Row
	seen := map[string]bool{}
	for _, r := range ValidRoles {
		seen[r] = true
		sec2 = append(sec2, cliout.Row{Label: r, Value: formatRoleRouting(roles[r], color)})
	}
	var extras []string
	for r := range roles {
		if !seen[r] {
			extras = append(extras, r)
		}
	}
	sort.Strings(extras)
	for _, r := range extras {
		sec2 = append(sec2, cliout.Row{Label: r, Value: formatRoleRouting(roles[r], color)})
	}
	fmt.Print(cliout.RenderBox("Gentle ODD · Active Profile", [][]cliout.Row{sec1, sec2}, color))
}
