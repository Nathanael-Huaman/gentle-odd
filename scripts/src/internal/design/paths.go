package design

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf16"
)

var (
	ErrNotFound          = errors.New("not found")
	ErrInvalidFile       = errors.New("invalid file")
	ErrInvalidInput      = errors.New("invalid input")
	ErrInvalidPreviewURL = errors.New("invalid preview url")
	ErrLimitExceeded     = errors.New("limit exceeded")
	ErrTooLarge          = errors.New("too large")
	ErrCommentResolved   = errors.New("comment is resolved")
	ErrPartNotSent       = errors.New("part is not sent")
	ErrUnreadableLayout  = errors.New("unreadable layout")
	ErrIDExhausted       = errors.New("id exhausted")
)

// Error is a typed store/validation error wrapping one or more sentinel errors.
type Error struct {
	Code      string
	Message   string
	Err       error
	Secondary error
}

func (e *Error) Error() string { return e.Message }

func (e *Error) Unwrap() []error {
	if e.Secondary != nil {
		return []error{e.Err, e.Secondary}
	}
	if e.Err != nil {
		return []error{e.Err}
	}
	return nil
}

func newError(code, msg string, err error) *Error {
	return &Error{Code: code, Message: msg, Err: err}
}

var (
	slugRegex        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	featurePathRegex = regexp.MustCompile(`^odd/tasks/[A-Za-z0-9][A-Za-z0-9._-]*\.md$`)
)

// ValidSlug reports whether slug is a valid kebab-case design directory name.
func ValidSlug(slug string) bool {
	return slugRegex.MatchString(slug)
}

// ValidFeaturePath reports whether rel is a valid repository-relative odd/tasks/<name>.md path.
func ValidFeaturePath(rel string) bool {
	return featurePathRegex.MatchString(rel)
}

// SafeSegment reports whether seg is a safe single path segment.
func SafeSegment(seg string) bool {
	if seg == "" || seg[0] == '.' {
		return false
	}
	for i := 0; i < len(seg); i++ {
		b := seg[i]
		if b == '/' || b == '\\' || b == ':' || b < 0x20 || b == 0x7f {
			return false
		}
	}
	return true
}

// RelativeSegments splits rel on '/' into safe path segments (1..512 bytes total).
func RelativeSegments(rel string) ([]string, bool) {
	if rel == "" || len(rel) > 512 {
		return nil, false
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if !SafeSegment(part) {
			return nil, false
		}
	}
	return parts, true
}

// IsArtboardPath reports whether rel is a safe relative .html path inside a design.
func IsArtboardPath(rel string) bool {
	segs, ok := RelativeSegments(rel)
	if !ok {
		return false
	}
	return strings.ToLower(filepath.Ext(segs[len(segs)-1])) == ".html"
}

// Within reports whether target is equal to or strictly inside root.
func Within(root, target string) bool {
	if filepath.IsAbs(root) != filepath.IsAbs(target) {
		return false
	}
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func isMissingErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		return true
	}
	return false
}

// ResolveInsideDesign resolves <designRoot>/<slug>/<segments...> via realpath,
// rejecting escaping symlinks, invalid slugs, and unsafe path segments.
func ResolveInsideDesign(designRoot, slug string, segments ...string) (string, error) {
	if !ValidSlug(slug) {
		return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
	}
	for _, seg := range segments {
		if !SafeSegment(seg) {
			return "", newError("invalid-input", fmt.Sprintf("unsafe path segment %q", seg), ErrInvalidInput)
		}
	}

	absRoot, err := filepath.Abs(designRoot)
	if err != nil {
		return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		if isMissingErr(err) {
			return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
		}
		return "", newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	rootInfo, err := os.Stat(realRoot)
	if err != nil || !rootInfo.IsDir() {
		return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
	}

	realDesign, err := filepath.EvalSymlinks(filepath.Join(realRoot, slug))
	if err != nil {
		if isMissingErr(err) {
			return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
		}
		return "", newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	if !Within(realRoot, realDesign) || realDesign == realRoot {
		return "", newError("invalid-file", fmt.Sprintf("design/%s escapes design root", slug), ErrInvalidFile)
	}
	designInfo, err := os.Stat(realDesign)
	if err != nil {
		if isMissingErr(err) {
			return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
		}
		return "", newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	if !designInfo.IsDir() {
		return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
	}

	if len(segments) == 0 {
		return realDesign, nil
	}

	joined := filepath.Join(append([]string{realDesign}, segments...)...)
	realTarget, err := filepath.EvalSymlinks(joined)
	if err != nil {
		if isMissingErr(err) {
			return "", newError("not-found", fmt.Sprintf("design/%s/%s not found", slug, strings.Join(segments, "/")), ErrNotFound)
		}
		return "", newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	if !Within(realDesign, realTarget) || realTarget == realDesign {
		return "", newError("invalid-file", fmt.Sprintf("design/%s/%s escapes design directory", slug, strings.Join(segments, "/")), ErrInvalidFile)
	}
	return realTarget, nil
}

// LocateDesignFile resolves <designRoot>/<slug>/<filename>, enforcing a real
// directory inside designRoot and verifying via Lstat that an existing target is
// a non-symlink regular file.
func LocateDesignFile(designRoot, slug, filename string, createDir bool) (string, error) {
	if !ValidSlug(slug) {
		return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
	}
	if !SafeSegment(filename) {
		return "", newError("invalid-input", fmt.Sprintf("invalid filename %q", filename), ErrInvalidInput)
	}

	absRoot, err := filepath.Abs(designRoot)
	if err != nil {
		return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
	}
	if createDir {
		if err := os.MkdirAll(absRoot, 0o755); err != nil {
			return "", newError("invalid-file", err.Error(), ErrInvalidFile)
		}
	}

	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		if isMissingErr(err) {
			return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
		}
		return "", newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	rootInfo, err := os.Stat(realRoot)
	if err != nil || !rootInfo.IsDir() {
		return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
	}

	designJoin := filepath.Join(realRoot, slug)
	linfo, err := os.Lstat(designJoin)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) || !createDir {
			return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
		}
		if err := os.Mkdir(designJoin, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return "", newError("invalid-file", err.Error(), ErrInvalidFile)
		}
		linfo, err = os.Lstat(designJoin)
		if err != nil {
			return "", newError("invalid-file", err.Error(), ErrInvalidFile)
		}
	}

	realDesign, err := filepath.EvalSymlinks(designJoin)
	if err != nil {
		if isMissingErr(err) {
			return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
		}
		return "", newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	if !Within(realRoot, realDesign) || realDesign == realRoot {
		return "", newError("invalid-file", fmt.Sprintf("design/%s escapes design root", slug), ErrInvalidFile)
	}
	// Ensure the resolved directory itself is a real directory (not a symlink or file).
	_ = linfo
	realDirInfo, err := os.Lstat(realDesign)
	if err != nil || !realDirInfo.Mode().IsDir() {
		return "", newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
	}

	target := filepath.Join(realDesign, filename)
	finfo, err := os.Lstat(target)
	if err == nil {
		if !finfo.Mode().IsRegular() {
			return "", newError("invalid-file", fmt.Sprintf("design/%s/%s must be a regular file", slug, filename), ErrInvalidFile)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	return target, nil
}

type pathLock struct {
	mu   sync.Mutex
	refs int
}

var (
	writeLocksMu sync.Mutex
	writeLocks   = make(map[string]*pathLock)
)

// SerializeWrite executes fn under a per-path mutex queue safe under -race.
func SerializeWrite(path string, fn func() error) error {
	key := filepath.Clean(path)

	writeLocksMu.Lock()
	pl, ok := writeLocks[key]
	if !ok {
		pl = &pathLock{}
		writeLocks[key] = pl
	}
	pl.refs++
	writeLocksMu.Unlock()

	defer func() {
		writeLocksMu.Lock()
		pl.refs--
		if pl.refs == 0 && writeLocks[key] == pl {
			delete(writeLocks, key)
		}
		writeLocksMu.Unlock()
	}()

	pl.mu.Lock()
	defer pl.mu.Unlock()
	return fn()
}

// WriteAtomicFile writes data atomically to path using an exclusive temp file
// in the same directory, Sync, Close, re-checking Lstat on target so symlinks are
// never replaced, and os.Rename.
func WriteAtomicFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)

	var (
		f       *os.File
		tmpPath string
		err     error
	)
	for attempt := 0; attempt < 8; attempt++ {
		var rnd [6]byte
		if _, rerr := rand.Read(rnd[:]); rerr != nil {
			return rerr
		}
		tmpPath = filepath.Join(dir, fmt.Sprintf(".%s.%s.tmp", base, hex.EncodeToString(rnd[:])))
		f, err = os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	if err != nil {
		return err
	}

	cleanup := true
	defer func() {
		if cleanup && tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return newError("invalid-file", fmt.Sprintf("%s must be a regular file", base), ErrInvalidFile)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readDesignFile(path string, maxBytes int64) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if isMissingErr(err) {
			return nil, false, nil
		}
		return nil, false, newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	if !info.Mode().IsRegular() {
		return nil, true, newError("invalid-file", fmt.Sprintf("%s must be a regular file", filepath.Base(path)), ErrInvalidFile)
	}
	if info.Size() > maxBytes {
		return nil, true, newError("invalid-file", fmt.Sprintf("%s is too large", filepath.Base(path)), ErrInvalidFile)
	}

	f, err := os.Open(path)
	if err != nil {
		if isMissingErr(err) {
			return nil, false, nil
		}
		return nil, true, newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	defer func() { _ = f.Close() }()

	finfo, err := f.Stat()
	if err != nil {
		return nil, true, newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	if !finfo.Mode().IsRegular() {
		return nil, true, newError("invalid-file", fmt.Sprintf("%s must be a regular file", filepath.Base(path)), ErrInvalidFile)
	}
	if !os.SameFile(info, finfo) {
		return nil, true, newError("invalid-file", fmt.Sprintf("%s changed during open", filepath.Base(path)), ErrInvalidFile)
	}
	if finfo.Size() > maxBytes {
		return nil, true, newError("invalid-file", fmt.Sprintf("%s is too large", filepath.Base(path)), ErrInvalidFile)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, true, newError("invalid-file", err.Error(), ErrInvalidFile)
	}
	if int64(len(data)) > maxBytes {
		return nil, true, newError("invalid-file", fmt.Sprintf("%s is too large", filepath.Base(path)), ErrInvalidFile)
	}
	return data, true, nil
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

func truncateUTF16(s string, max int) string {
	if max <= 0 {
		return ""
	}
	units := 0
	for i, r := range s {
		rl := utf16.RuneLen(r)
		if units+rl > max {
			return s[:i]
		}
		units += rl
	}
	return s
}

func collapseWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := true
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	return strings.TrimRight(b.String(), " ")
}

func normalizeNewlinesTrim(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(s)
}

func formatTimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
