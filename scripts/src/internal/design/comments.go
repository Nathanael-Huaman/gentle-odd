package design

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	CommentsFile       = "comments.json"
	ScreenshotsDir     = ".screenshots"
	MaxComments        = 500
	MaxCommentBytes    = 4 * 1024 * 1024
	MaxCommentLength   = 2000
	MaxSelectorLength  = 500
	MaxExcerptLength   = 300
	MaxNoteLength      = 500
	MaxScreenshotBytes = 5 * 1024 * 1024

	MinViewportWidth  = 240
	MaxViewportWidth  = 4096
	MinViewportHeight = 1
	MaxViewportHeight = 20000
)

var (
	commentIDRegex      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	screenshotPathRegex = regexp.MustCompile(`^\.screenshots/[A-Za-z0-9_-]{1,32}\.(png|jpg|webp|gif)$`)
	screenshotTypes     = map[string]string{
		"image/png":  "png",
		"image/jpeg": "jpg",
		"image/webp": "webp",
		"image/gif":  "gif",
	}
	extToMIME = map[string]string{
		"png":  "image/png",
		"jpg":  "image/jpeg",
		"webp": "image/webp",
		"gif":  "image/gif",
	}
)

// Viewport records the CSS-px size of the artboard when a comment was created.
type Viewport struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// DescribeViewport formats a viewport identically to the upstream canvas card.
func DescribeViewport(v Viewport) string {
	size := fmt.Sprintf("%d × %d", v.Width, v.Height)
	switch {
	case v.Width == 390 && v.Height == 844:
		return "Phone " + size
	case v.Width == 820 && v.Height == 1180:
		return "Tablet " + size
	default:
		return size
	}
}

// Comment represents a stored design comment in comments.json.
type Comment struct {
	ID         string    `json:"id"`
	File       string    `json:"file"`
	Selector   string    `json:"selector"`
	Excerpt    string    `json:"excerpt"`
	Comment    string    `json:"comment"`
	CreatedAt  string    `json:"createdAt"`
	Status     string    `json:"status"`
	SentAt     *string   `json:"sentAt"`
	ResolvedAt *string   `json:"resolvedAt"`
	Screenshot string    `json:"screenshot,omitempty"`
	Viewport   *Viewport `json:"viewport,omitempty"`
	Resolution string    `json:"resolution,omitempty"`
}

// CommentWithSlug pairs a Comment with its owning design slug.
type CommentWithSlug struct {
	Slug string `json:"slug"`
	Comment
}

// CommentsDocument is the top-level comments.json structure.
type CommentsDocument struct {
	Version  int       `json:"version"`
	Comments []Comment `json:"comments"`
}

// ScreenshotInput carries validated or candidate screenshot bytes for Add.
type ScreenshotInput struct {
	MIMEType string
	Data     []byte
}

// CommentInput describes a new comment to store via CommentStore.Add.
type CommentInput struct {
	File       string
	Selector   string
	Excerpt    string
	Comment    string
	Screenshot *ScreenshotInput
	Viewport   *Viewport
}

// Screenshot is a loaded screenshot returned by ReadScreenshot.
type Screenshot struct {
	Path     string
	MIMEType string
	Data     []byte
}

// ResolveResult reports resolved and unknown comment IDs from Resolve.
type ResolveResult struct {
	Resolved []string `json:"resolved"`
	Unknown  []string `json:"unknown"`
}

// CommentStoreOption configures CommentStore dependencies (for testing).
type CommentStoreOption func(*CommentStore)

// WithCommentClock overrides the clock used for timestamps.
func WithCommentClock(now func() time.Time) CommentStoreOption {
	return func(s *CommentStore) {
		if now != nil {
			s.now = now
		}
	}
}

// WithCommentIDGen overrides the random ID generator.
func WithCommentIDGen(gen func() string) CommentStoreOption {
	return func(s *CommentStore) {
		if gen != nil {
			s.randomID = gen
		}
	}
}

// CommentStore owns design/<slug>/comments.json and .screenshots/.
type CommentStore struct {
	designRoot string
	now        func() time.Time
	randomID   func() string
}

// NewCommentStore constructs a CommentStore rooted at designRoot.
func NewCommentStore(designRoot string, opts ...CommentStoreOption) *CommentStore {
	s := &CommentStore{
		designRoot: designRoot,
		now:        func() time.Time { return time.Now().UTC() },
		randomID:   defaultCommentID,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func defaultCommentID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b [8]byte
	_, _ = rand.Read(b[:])
	out := make([]byte, 8)
	for i, v := range b {
		out[i] = alphabet[int(v)%len(alphabet)]
	}
	return string(out)
}

// ValidCommentID reports whether id matches ^[A-Za-z0-9_-]{1,32}$.
func ValidCommentID(id string) bool {
	return commentIDRegex.MatchString(id)
}

// NormalizeNote normalizes a resolution note into a single line (splitting on
// CR/LF/LS/PS, trimming each line, dropping empty lines, and joining with " ").
func NormalizeNote(s string) string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == '\r' || r == '\n' || r == '\u2028' || r == '\u2029'
	})
	var kept []string
	for _, p := range parts {
		if trimmed := strings.TrimFunc(p, unicode.IsSpace); trimmed != "" {
			kept = append(kept, trimmed)
		}
	}
	return strings.Join(kept, " ")
}

// ValidateViewport verifies viewport dimensions are within allowed inclusive bounds.
func ValidateViewport(v Viewport) error {
	if v.Width < MinViewportWidth || v.Width > MaxViewportWidth {
		return newError("invalid-input", fmt.Sprintf("viewport width must be a whole number from %d to %d", MinViewportWidth, MaxViewportWidth), ErrInvalidInput)
	}
	if v.Height < MinViewportHeight || v.Height > MaxViewportHeight {
		return newError("invalid-input", fmt.Sprintf("viewport height must be a whole number from %d to %d", MinViewportHeight, MaxViewportHeight), ErrInvalidInput)
	}
	return nil
}

func validateCommentInput(in CommentInput) error {
	if !IsArtboardPath(in.File) {
		return newError("invalid-input", "file must be a relative .html path inside the design", ErrInvalidInput)
	}
	if l := utf16Len(in.Selector); l < 1 || l > MaxSelectorLength {
		return newError("invalid-input", fmt.Sprintf("selector must have 1 to %d characters", MaxSelectorLength), ErrInvalidInput)
	}
	if utf16Len(in.Excerpt) > MaxExcerptLength {
		return newError("invalid-input", fmt.Sprintf("excerpt must have at most %d characters", MaxExcerptLength), ErrInvalidInput)
	}
	if l := utf16Len(in.Comment); l < 1 || l > MaxCommentLength {
		return newError("invalid-input", fmt.Sprintf("comment must have 1 to %d characters", MaxCommentLength), ErrInvalidInput)
	}
	if in.Viewport != nil {
		if err := ValidateViewport(*in.Viewport); err != nil {
			return err
		}
	}
	return nil
}

func hasImageSignature(data []byte, mimeType string) bool {
	switch mimeType {
	case "image/png":
		return len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	case "image/jpeg":
		return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
	case "image/gif":
		return len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a")
	case "image/webp":
		return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
	default:
		return false
	}
}

func validateScreenshotInput(shot *ScreenshotInput) error {
	if shot == nil {
		return nil
	}
	if _, ok := screenshotTypes[shot.MIMEType]; !ok {
		return newError("invalid-input", "screenshot must be a PNG, JPEG, WebP or GIF image", ErrInvalidInput)
	}
	if len(shot.Data) == 0 {
		return newError("invalid-input", "screenshot is empty", ErrInvalidInput)
	}
	if len(shot.Data) > MaxScreenshotBytes {
		return newError("invalid-input", fmt.Sprintf("screenshot must be at most %d bytes", MaxScreenshotBytes), ErrInvalidInput)
	}
	if !hasImageSignature(shot.Data, shot.MIMEType) {
		return newError("invalid-input", fmt.Sprintf("screenshot content is not %s", shot.MIMEType), ErrInvalidInput)
	}
	return nil
}

func isValidTimestampValue(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || utf16Len(s) > 64 {
		return "", false
	}
	return s, true
}

func parseCommentsDocument(raw []byte) (*CommentsDocument, error) {
	record, err := decodeJSONObject(raw, "comments.json")
	if err != nil {
		return nil, err
	}
	ver, ok := strictJSONInt(record["version"])
	if !ok || ver != 1 {
		return nil, newError("invalid-file", "comments.json version must be 1", ErrInvalidFile)
	}
	rawComments, has := record["comments"]
	if !has {
		return nil, newError("invalid-file", "comments.json comments must be an array", ErrInvalidFile)
	}
	arr, ok := rawComments.([]any)
	if !ok {
		return nil, newError("invalid-file", "comments.json comments must be an array", ErrInvalidFile)
	}
	if len(arr) > MaxComments {
		return nil, newError("invalid-file", fmt.Sprintf("comments.json may hold at most %d comments", MaxComments), ErrInvalidFile)
	}

	seen := make(map[string]struct{}, len(arr))
	comments := make([]Comment, 0, len(arr))
	for i, entry := range arr {
		where := fmt.Sprintf("comments[%d]", i)
		item, ok := entry.(map[string]any)
		if !ok || item == nil {
			return nil, newError("invalid-file", fmt.Sprintf("%s must be an object", where), ErrInvalidFile)
		}
		id, _ := item["id"].(string)
		if !ValidCommentID(id) {
			return nil, newError("invalid-file", fmt.Sprintf("%s.id must be a unique id of letters, digits, _ or -", where), ErrInvalidFile)
		}
		if _, dup := seen[id]; dup {
			return nil, newError("invalid-file", fmt.Sprintf("%s.id must be a unique id of letters, digits, _ or -", where), ErrInvalidFile)
		}
		seen[id] = struct{}{}

		file, _ := item["file"].(string)
		selector, okSel := item["selector"].(string)
		excerpt, okExc := item["excerpt"].(string)
		commentText, okCom := item["comment"].(string)
		if !okSel || !okExc || !okCom {
			return nil, newError("invalid-file", fmt.Sprintf("%s: selector, excerpt and comment must be strings", where), ErrInvalidFile)
		}
		var vp *Viewport
		if rawVP, hasVP := item["viewport"]; hasVP {
			vpObj, ok := rawVP.(map[string]any)
			if !ok || vpObj == nil {
				return nil, newError("invalid-file", fmt.Sprintf("%s: viewport must be an object with width and height", where), ErrInvalidFile)
			}
			w, okW := strictJSONInt(vpObj["width"])
			h, okH := strictJSONInt(vpObj["height"])
			if !okW || !okH {
				return nil, newError("invalid-file", fmt.Sprintf("%s: viewport width and height must be integers", where), ErrInvalidFile)
			}
			vp = &Viewport{Width: w, Height: h}
		}

		if err := validateCommentInput(CommentInput{
			File:     file,
			Selector: selector,
			Excerpt:  excerpt,
			Comment:  commentText,
			Viewport: vp,
		}); err != nil {
			return nil, newError("invalid-file", fmt.Sprintf("%s: %s", where, err.Error()), ErrInvalidFile)
		}

		createdAt, ok := isValidTimestampValue(item["createdAt"])
		if !ok {
			return nil, newError("invalid-file", fmt.Sprintf("%s.createdAt must be a string", where), ErrInvalidFile)
		}
		status, _ := item["status"].(string)
		if status != "open" && status != "resolved" {
			return nil, newError("invalid-file", fmt.Sprintf("%s.status must be \"open\" or \"resolved\"", where), ErrInvalidFile)
		}

		var sentAt, resolvedAt *string
		for _, pair := range []struct {
			key string
			dst **string
		}{
			{"sentAt", &sentAt},
			{"resolvedAt", &resolvedAt},
		} {
			val, hasKey := item[pair.key]
			if !hasKey || val == nil {
				continue
			}
			ts, ok := isValidTimestampValue(val)
			if !ok {
				return nil, newError("invalid-file", fmt.Sprintf("%s.%s must be a string or null", where, pair.key), ErrInvalidFile)
			}
			*pair.dst = &ts
		}

		var screenshot string
		if rawShot, hasShot := item["screenshot"]; hasShot {
			s, ok := rawShot.(string)
			if !ok || !screenshotPathRegex.MatchString(s) {
				return nil, newError("invalid-file", fmt.Sprintf("%s.screenshot must be a .screenshots/<id>.<png|jpg|webp|gif> path", where), ErrInvalidFile)
			}
			screenshot = s
		}

		var resolution string
		if rawRes, hasRes := item["resolution"]; hasRes {
			s, ok := rawRes.(string)
			if !ok || utf16Len(s) > MaxNoteLength {
				return nil, newError("invalid-file", fmt.Sprintf("%s.resolution must be a string of at most %d characters", where, MaxNoteLength), ErrInvalidFile)
			}
			resolution = s
		}

		comments = append(comments, Comment{
			ID:         id,
			File:       file,
			Selector:   selector,
			Excerpt:    excerpt,
			Comment:    commentText,
			CreatedAt:  createdAt,
			Status:     status,
			SentAt:     sentAt,
			ResolvedAt: resolvedAt,
			Screenshot: screenshot,
			Viewport:   vp,
			Resolution: resolution,
		})
	}
	return &CommentsDocument{Version: 1, Comments: comments}, nil
}

func (s *CommentStore) load(path string) (*CommentsDocument, error) {
	raw, exists, err := readDesignFile(path, MaxCommentBytes)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &CommentsDocument{Version: 1, Comments: []Comment{}}, nil
	}
	return parseCommentsDocument(raw)
}

func (s *CommentStore) save(path string, doc *CommentsDocument) error {
	if doc.Comments == nil {
		doc.Comments = []Comment{}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > MaxCommentBytes {
		return newError("too-large", fmt.Sprintf("%s would grow to %d bytes, past the 4 MiB it can hold; nothing was written.", CommentsFile, len(data)), ErrTooLarge)
	}
	return WriteAtomicFile(path, data, 0o644)
}

func (s *CommentStore) screenshotsDir(designDir, slug string, create bool) (string, bool, error) {
	shots := filepath.Join(designDir, ScreenshotsDir)
	refused := newError("invalid-file", fmt.Sprintf("design/%s/%s must be a directory", slug, ScreenshotsDir), ErrInvalidFile)

	info, err := os.Lstat(shots)
	if err == nil {
		if !info.Mode().IsDir() {
			return "", false, refused
		}
		return shots, true, nil
	}
	if !isMissingErr(err) {
		return "", false, err
	}
	if !create {
		return "", false, nil
	}
	if err := os.Mkdir(shots, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return "", false, err
	}
	info, err = os.Lstat(shots)
	if err != nil || !info.Mode().IsDir() {
		return "", false, refused
	}
	return shots, true, nil
}

// Read loads design/<slug>/comments.json (or an empty document when absent).
func (s *CommentStore) Read(slug string) (*CommentsDocument, error) {
	path, err := LocateDesignFile(s.designRoot, slug, CommentsFile, false)
	if err != nil {
		return nil, err
	}
	return s.load(path)
}

// List returns comments for slug, optionally filtered by artboard file.
func (s *CommentStore) List(slug, fileFilter string) ([]Comment, error) {
	doc, err := s.Read(slug)
	if err != nil {
		return nil, err
	}
	if fileFilter == "" {
		out := make([]Comment, len(doc.Comments))
		copy(out, doc.Comments)
		return out, nil
	}
	out := make([]Comment, 0)
	for _, c := range doc.Comments {
		if c.File == fileFilter {
			out = append(out, c)
		}
	}
	return out, nil
}

// ListOpen returns open comments for slug, optionally filtered by artboard file.
func (s *CommentStore) ListOpen(slug, fileFilter string) ([]Comment, error) {
	doc, err := s.Read(slug)
	if err != nil {
		return nil, err
	}
	out := make([]Comment, 0)
	for _, c := range doc.Comments {
		if c.Status == "open" && (fileFilter == "" || c.File == fileFilter) {
			out = append(out, c)
		}
	}
	return out, nil
}

// ListAllOpen returns all open comments across valid designs in designRoot.
func (s *CommentStore) ListAllOpen() ([]CommentWithSlug, error) {
	found, _, err := s.ListAllOpenReport()
	return found, err
}

// ListAllOpenReport returns all open comments across designs plus per-design read errors.
func (s *CommentStore) ListAllOpenReport() ([]CommentWithSlug, []string, error) {
	designs, err := ListDesigns(s.designRoot)
	if err != nil {
		return nil, nil, err
	}
	found := make([]CommentWithSlug, 0)
	var problems []string
	for _, d := range designs {
		comments, err := s.ListOpen(d.Slug, "")
		if err != nil {
			problems = append(problems, fmt.Sprintf("design/%s/comments.json: %s", d.Slug, err.Error()))
			continue
		}
		for _, c := range comments {
			found = append(found, CommentWithSlug{Slug: d.Slug, Comment: c})
		}
	}
	return found, problems, nil
}

// Add appends a new comment (and optional validated screenshot) to comments.json.
func (s *CommentStore) Add(slug string, in CommentInput) (*Comment, error) {
	if err := validateCommentInput(in); err != nil {
		return nil, err
	}
	if err := validateScreenshotInput(in.Screenshot); err != nil {
		return nil, err
	}
	path, err := LocateDesignFile(s.designRoot, slug, CommentsFile, false)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)

	var created Comment
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		if len(doc.Comments) >= MaxComments {
			return newError("limit", fmt.Sprintf("design/%s already has %d comments, the most a design can hold.", slug, MaxComments), ErrLimitExceeded)
		}

		taken := make(map[string]struct{}, len(doc.Comments))
		for _, c := range doc.Comments {
			taken[c.ID] = struct{}{}
		}
		var id string
		for attempt := 0; attempt < 8; attempt++ {
			cand := s.randomID()
			if ValidCommentID(cand) {
				if _, exists := taken[cand]; !exists {
					id = cand
					break
				}
			}
		}
		if id == "" {
			return newError("id-exhausted", "No unique comment id could be generated.", ErrIDExhausted)
		}

		var vp *Viewport
		if in.Viewport != nil {
			vp = &Viewport{Width: in.Viewport.Width, Height: in.Viewport.Height}
		}
		c := Comment{
			ID:        id,
			File:      in.File,
			Selector:  in.Selector,
			Excerpt:   in.Excerpt,
			Comment:   in.Comment,
			CreatedAt: formatTimestamp(s.now()),
			Status:    "open",
			Viewport:  vp,
		}

		var shotFilePath string
		if in.Screenshot != nil {
			ext := screenshotTypes[in.Screenshot.MIMEType]
			name := fmt.Sprintf("%s.%s", id, ext)
			shots, _, err := s.screenshotsDir(dir, slug, true)
			if err != nil {
				return err
			}
			shotFilePath = filepath.Join(shots, name)
			if err := WriteAtomicFile(shotFilePath, in.Screenshot.Data, 0o644); err != nil {
				return err
			}
			c.Screenshot = ScreenshotsDir + "/" + name
		}

		doc.Comments = append(doc.Comments, c)
		if err := s.save(path, doc); err != nil {
			if shotFilePath != "" {
				_ = os.Remove(shotFilePath)
			}
			return err
		}
		created = c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// SetStatus transitions a single comment's status between "open" and "resolved".
func (s *CommentStore) SetStatus(slug, id, status string) (*Comment, error) {
	if status != "open" && status != "resolved" {
		return nil, newError("invalid-input", `status must be "open" or "resolved"`, ErrInvalidInput)
	}
	path, err := LocateDesignFile(s.designRoot, slug, CommentsFile, false)
	if err != nil {
		return nil, err
	}

	var updated Comment
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		idx := -1
		for i := range doc.Comments {
			if doc.Comments[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return newError("not-found", fmt.Sprintf("design/%s has no comment %s", slug, id), ErrNotFound)
		}

		c := &doc.Comments[idx]
		write := false
		if c.Status != status {
			c.Status = status
			if status == "resolved" {
				ts := formatTimestamp(s.now())
				c.ResolvedAt = &ts
			} else {
				c.ResolvedAt = nil
			}
			write = true
		}
		if status == "open" && c.Resolution != "" {
			c.Resolution = ""
			write = true
		}
		if write {
			if err := s.save(path, doc); err != nil {
				return err
			}
		}
		updated = *c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// SetText updates the comment body of an open comment; returns ErrCommentResolved if resolved.
func (s *CommentStore) SetText(slug, id, raw string) (*Comment, string, error) {
	text := normalizeNewlinesTrim(raw)
	if l := utf16Len(text); l < 1 || l > MaxCommentLength {
		return nil, "", newError("invalid-input", fmt.Sprintf("comment must have 1 to %d characters", MaxCommentLength), ErrInvalidInput)
	}
	path, err := LocateDesignFile(s.designRoot, slug, CommentsFile, false)
	if err != nil {
		return nil, "", err
	}

	var (
		updated Comment
		prev    string
	)
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		idx := -1
		for i := range doc.Comments {
			if doc.Comments[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return newError("not-found", fmt.Sprintf("design/%s has no comment %s", slug, id), ErrNotFound)
		}
		c := &doc.Comments[idx]
		if c.Status != "open" {
			return newError("locked", fmt.Sprintf("comment %s is resolved, so its text can no longer change; reopen it first", id), ErrCommentResolved)
		}
		prev = c.Comment
		c.Comment = text
		if prev != text {
			if err := s.save(path, doc); err != nil {
				return err
			}
		}
		updated = *c
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return &updated, prev, nil
}

// MarkSent stamps sentAt on matching comments that have not yet been sent.
func (s *CommentStore) MarkSent(slug string, ids []string) ([]Comment, error) {
	path, err := LocateDesignFile(s.designRoot, slug, CommentsFile, false)
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}

	var updated []Comment
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		stamp := formatTimestamp(s.now())
		for i := range doc.Comments {
			c := &doc.Comments[i]
			if _, ok := wanted[c.ID]; !ok || c.SentAt != nil {
				continue
			}
			ts := stamp
			c.SentAt = &ts
			updated = append(updated, *c)
		}
		if len(updated) > 0 {
			return s.save(path, doc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if updated == nil {
		updated = []Comment{}
	}
	return updated, nil
}

// SendAllOpen marks all open unsent comments in slug as sent and returns them.
func (s *CommentStore) SendAllOpen(slug string) ([]Comment, error) {
	path, err := LocateDesignFile(s.designRoot, slug, CommentsFile, false)
	if err != nil {
		return nil, err
	}
	var sent []Comment
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		stamp := formatTimestamp(s.now())
		for i := range doc.Comments {
			c := &doc.Comments[i]
			if c.Status == "open" && c.SentAt == nil {
				ts := stamp
				c.SentAt = &ts
				sent = append(sent, *c)
			}
		}
		if len(sent) > 0 {
			return s.save(path, doc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if sent == nil {
		sent = []Comment{}
	}
	return sent, nil
}

// Resolve marks up to 500 comment IDs resolved with an optional normalized one-line note.
func (s *CommentStore) Resolve(slug string, ids []string, note string) (*ResolveResult, error) {
	if len(ids) > MaxComments {
		return nil, newError("invalid-input", fmt.Sprintf("ids may contain at most %d entries", MaxComments), ErrInvalidInput)
	}
	if utf16Len(note) > MaxNoteLength {
		return nil, newError("invalid-input", fmt.Sprintf("note must have at most %d characters", MaxNoteLength), ErrInvalidInput)
	}
	normalized := NormalizeNote(note)

	path, err := LocateDesignFile(s.designRoot, slug, CommentsFile, false)
	if err != nil {
		return nil, err
	}

	res := &ResolveResult{Resolved: []string{}, Unknown: []string{}}
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		wanted := make(map[string]struct{}, len(ids))
		order := make([]string, 0, len(ids))
		for _, id := range ids {
			if _, seen := wanted[id]; !seen {
				wanted[id] = struct{}{}
				order = append(order, id)
			}
		}

		found := make(map[string]struct{}, len(order))
		stamp := formatTimestamp(s.now())
		write := false
		for i := range doc.Comments {
			c := &doc.Comments[i]
			if _, ok := wanted[c.ID]; !ok {
				continue
			}
			found[c.ID] = struct{}{}
			if c.Status != "resolved" {
				c.Status = "resolved"
				ts := stamp
				c.ResolvedAt = &ts
				write = true
			}
			if normalized != "" && c.Resolution != normalized {
				c.Resolution = normalized
				write = true
			}
			res.Resolved = append(res.Resolved, c.ID)
		}
		for _, id := range order {
			if _, ok := found[id]; !ok {
				res.Unknown = append(res.Unknown, id)
			}
		}
		if write {
			return s.save(path, doc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// ReadScreenshot loads the screenshot bytes of comment id without following symlinks.
func (s *CommentStore) ReadScreenshot(slug, id string) (*Screenshot, error) {
	path, err := LocateDesignFile(s.designRoot, slug, CommentsFile, false)
	if err != nil {
		return nil, err
	}
	doc, err := s.load(path)
	if err != nil {
		return nil, err
	}
	var shotRel string
	for _, c := range doc.Comments {
		if c.ID == id {
			shotRel = c.Screenshot
			break
		}
	}
	if shotRel == "" || !screenshotPathRegex.MatchString(shotRel) {
		return nil, nil
	}

	shots, exists, err := s.screenshotsDir(filepath.Dir(path), slug, false)
	if err != nil || !exists {
		return nil, err
	}
	name := strings.TrimPrefix(shotRel, ScreenshotsDir+"/")
	target := filepath.Join(shots, name)
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	mimeType := extToMIME[ext]

	linfo, err := os.Lstat(target)
	if err != nil {
		if isMissingErr(err) {
			return nil, nil
		}
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil
	}
	f, err := os.Open(target)
	if err != nil {
		if isMissingErr(err) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()

	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) || finfo.Size() > MaxScreenshotBytes {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxScreenshotBytes+1))
	if err != nil || len(data) > MaxScreenshotBytes {
		return nil, nil
	}
	return &Screenshot{
		Path:     shotRel,
		MIMEType: mimeType,
		Data:     data,
	}, nil
}
