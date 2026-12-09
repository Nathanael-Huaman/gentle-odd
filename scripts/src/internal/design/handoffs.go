package design

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	HandoffsFile         = "handoffs.json"
	MaxHandoffs          = 256
	MaxHandoffFileBytes  = 1024 * 1024
	MaxHandoffNoteLength = 1000
	MaxPreviewURLLength  = 2048
)

// HandoffEntry represents one artboard's handoff state in handoffs.json.
type HandoffEntry struct {
	Status        string  `json:"status"`
	Queued        bool    `json:"queued"`
	SentAt        string  `json:"sentAt"`
	StartedAt     *string `json:"startedAt"`
	ImplementedAt *string `json:"implementedAt"`
	Feature       string  `json:"feature,omitempty"`
	Note          string  `json:"note,omitempty"`
	PreviewURL    string  `json:"previewUrl,omitempty"`
}

// HandoffsDocument is the top-level handoffs.json document.
type HandoffsDocument struct {
	Version  int                     `json:"version"`
	Chosen   *string                 `json:"chosen"`
	Handoffs map[string]HandoffEntry `json:"handoffs"`
}

// HandoffSent captures the prior state replaced by MarkSent for rollback/queuing.
type HandoffSent struct {
	File           string
	Entry          HandoffEntry
	PreviousEntry  *HandoffEntry
	PreviousChosen *string
}

// HandoffStoreOption configures HandoffStore dependencies.
type HandoffStoreOption func(*HandoffStore)

// WithHandoffClock overrides the clock used for timestamps.
func WithHandoffClock(now func() time.Time) HandoffStoreOption {
	return func(s *HandoffStore) {
		if now != nil {
			s.now = now
		}
	}
}

// HandoffStore owns design/<slug>/handoffs.json.
type HandoffStore struct {
	designRoot string
	now        func() time.Time
}

// NewHandoffStore creates a HandoffStore rooted at designRoot.
func NewHandoffStore(designRoot string, opts ...HandoffStoreOption) *HandoffStore {
	s := &HandoffStore{
		designRoot: designRoot,
		now:        func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// ValidatePreviewURL enforces an http/https loopback-only URL (localhost,
// 127.0.0.1, or [::1]) with no userinfo, whitespace, or control chars, <= 2048 bytes.
func ValidatePreviewURL(raw string) (string, error) {
	if raw == "" {
		return "", newError("invalid-preview-url", "previewUrl must be a non-empty string", ErrInvalidPreviewURL)
	}
	if utf16Len(raw) > MaxPreviewURLLength {
		return "", newError("invalid-preview-url", fmt.Sprintf("previewUrl must have at most %d characters", MaxPreviewURLLength), ErrInvalidPreviewURL)
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b <= 0x20 || b == 0x7f {
			return "", newError("invalid-preview-url", "previewUrl must not contain whitespace or control characters", ErrInvalidPreviewURL)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", newError("invalid-preview-url", "previewUrl must be an absolute URL", ErrInvalidPreviewURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", newError("invalid-preview-url", "previewUrl must use http or https", ErrInvalidPreviewURL)
	}
	u.Scheme = scheme
	if u.User != nil {
		return "", newError("invalid-preview-url", "previewUrl must not carry credentials", ErrInvalidPreviewURL)
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "localhost", "127.0.0.1":
	case "::1":
		if !strings.HasPrefix(u.Host, "[::1]") {
			return "", newError("invalid-preview-url", "previewUrl must point at localhost, 127.0.0.1 or [::1]", ErrInvalidPreviewURL)
		}
	default:
		return "", newError("invalid-preview-url", "previewUrl must point at localhost, 127.0.0.1 or [::1]", ErrInvalidPreviewURL)
	}
	normalized := u.String()
	if utf16Len(normalized) > MaxPreviewURLLength {
		return "", newError("invalid-preview-url", fmt.Sprintf("previewUrl must have at most %d characters", MaxPreviewURLLength), ErrInvalidPreviewURL)
	}
	return normalized, nil
}

func parseHandoffEntry(where string, v any) (HandoffEntry, error) {
	item, ok := v.(map[string]any)
	if !ok || item == nil {
		return HandoffEntry{}, newError("invalid-file", fmt.Sprintf("%s must be an object", where), ErrInvalidFile)
	}
	status, _ := item["status"].(string)
	if status != "sent" && status != "in_progress" && status != "implemented" {
		return HandoffEntry{}, newError("invalid-file", fmt.Sprintf("%s.status must be \"sent\", \"in_progress\" or \"implemented\"", where), ErrInvalidFile)
	}
	queued, ok := item["queued"].(bool)
	if !ok {
		return HandoffEntry{}, newError("invalid-file", fmt.Sprintf("%s.queued must be true or false", where), ErrInvalidFile)
	}
	sentAt, ok := isValidNonEmptyTimestamp(item["sentAt"])
	if !ok {
		return HandoffEntry{}, newError("invalid-file", fmt.Sprintf("%s.sentAt must be a timestamp", where), ErrInvalidFile)
	}

	var startedAt, implementedAt *string
	for _, pair := range []struct {
		key string
		dst **string
	}{
		{"startedAt", &startedAt},
		{"implementedAt", &implementedAt},
	} {
		val, hasKey := item[pair.key]
		if !hasKey || val == nil {
			continue
		}
		ts, ok := isValidNonEmptyTimestamp(val)
		if !ok {
			return HandoffEntry{}, newError("invalid-file", fmt.Sprintf("%s.%s must be a timestamp or null", where, pair.key), ErrInvalidFile)
		}
		*pair.dst = &ts
	}

	var feature string
	if rawFeat, has := item["feature"]; has {
		s, ok := rawFeat.(string)
		if !ok || !ValidFeaturePath(s) {
			return HandoffEntry{}, newError("invalid-file", fmt.Sprintf("%s.feature must be a relative odd/tasks/<name>.md path", where), ErrInvalidFile)
		}
		feature = s
	}

	var note string
	if rawNote, has := item["note"]; has {
		s, ok := rawNote.(string)
		if !ok || utf16Len(s) > MaxHandoffNoteLength {
			return HandoffEntry{}, newError("invalid-file", fmt.Sprintf("%s.note must have at most %d characters", where, MaxHandoffNoteLength), ErrInvalidFile)
		}
		note = s
	}

	var previewURL string
	if rawPreview, has := item["previewUrl"]; has {
		s, ok := rawPreview.(string)
		if !ok {
			return HandoffEntry{}, newError("invalid-file", fmt.Sprintf("%s.previewUrl must be a string", where), ErrInvalidFile)
		}
		if _, err := ValidatePreviewURL(s); err != nil {
			return HandoffEntry{}, newError("invalid-file", fmt.Sprintf("%s.%s", where, err.Error()), ErrInvalidFile)
		}
		previewURL = s
	}

	return HandoffEntry{
		Status:        status,
		Queued:        queued,
		SentAt:        sentAt,
		StartedAt:     startedAt,
		ImplementedAt: implementedAt,
		Feature:       feature,
		Note:          note,
		PreviewURL:    previewURL,
	}, nil
}

func isValidNonEmptyTimestamp(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || s == "" || utf16Len(s) > 64 {
		return "", false
	}
	return s, true
}

func parseHandoffsDocument(raw []byte) (*HandoffsDocument, error) {
	record, err := decodeJSONObject(raw, "handoffs.json")
	if err != nil {
		return nil, err
	}
	ver, ok := strictJSONInt(record["version"])
	if !ok || ver != 1 {
		return nil, newError("invalid-file", "handoffs.json version must be 1", ErrInvalidFile)
	}
	rawHandoffs, has := record["handoffs"]
	if !has {
		return nil, newError("invalid-file", "handoffs.json handoffs must be an object", ErrInvalidFile)
	}
	entriesMap, ok := rawHandoffs.(map[string]any)
	if !ok || entriesMap == nil {
		return nil, newError("invalid-file", "handoffs.json handoffs must be an object", ErrInvalidFile)
	}
	if len(entriesMap) > MaxHandoffs {
		return nil, newError("invalid-file", fmt.Sprintf("handoffs.json may hold at most %d handoffs", MaxHandoffs), ErrInvalidFile)
	}

	handoffs := make(map[string]HandoffEntry, len(entriesMap))
	for file, rawEntry := range entriesMap {
		if !IsArtboardPath(file) {
			return nil, newError("invalid-file", fmt.Sprintf("handoffs.json key %q must be a relative .html artboard path", file), ErrInvalidFile)
		}
		entry, err := parseHandoffEntry(fmt.Sprintf("handoffs[%q]", file), rawEntry)
		if err != nil {
			return nil, err
		}
		handoffs[file] = entry
	}

	var chosen *string
	if rawChosen, has := record["chosen"]; has && rawChosen != nil {
		s, ok := rawChosen.(string)
		if !ok {
			return nil, newError("invalid-file", "handoffs.json chosen must be null or an artboard with a handoff", ErrInvalidFile)
		}
		if _, exists := handoffs[s]; !exists {
			return nil, newError("invalid-file", "handoffs.json chosen must be null or an artboard with a handoff", ErrInvalidFile)
		}
		chosen = &s
	}
	return &HandoffsDocument{
		Version:  1,
		Chosen:   chosen,
		Handoffs: handoffs,
	}, nil
}

func (s *HandoffStore) load(path string) (*HandoffsDocument, error) {
	raw, exists, err := readDesignFile(path, MaxHandoffFileBytes)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &HandoffsDocument{Version: 1, Chosen: nil, Handoffs: map[string]HandoffEntry{}}, nil
	}
	return parseHandoffsDocument(raw)
}

func (s *HandoffStore) save(path string, doc *HandoffsDocument) error {
	if doc.Handoffs == nil {
		doc.Handoffs = map[string]HandoffEntry{}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > MaxHandoffFileBytes {
		return newError("too-large", fmt.Sprintf("%s would grow to %d bytes, past the 1 MiB it can hold; nothing was written.", HandoffsFile, len(data)), ErrTooLarge)
	}
	return WriteAtomicFile(path, data, 0o644)
}

// Read returns design/<slug>/handoffs.json (or an empty document when absent).
func (s *HandoffStore) Read(slug string) (*HandoffsDocument, error) {
	path, err := LocateDesignFile(s.designRoot, slug, HandoffsFile, false)
	if err != nil {
		return nil, err
	}
	return s.load(path)
}

// MarkSent records a new handoff for file and sets it as the design's chosen artboard.
func (s *HandoffStore) MarkSent(slug, file string, queued bool, feature string) (*HandoffSent, error) {
	if !IsArtboardPath(file) {
		return nil, newError("invalid-input", "file must be a relative .html path inside the design", ErrInvalidInput)
	}
	if feature != "" && !ValidFeaturePath(feature) {
		return nil, newError("invalid-input", "feature must be a relative odd/tasks/<name>.md path", ErrInvalidInput)
	}
	path, err := LocateDesignFile(s.designRoot, slug, HandoffsFile, false)
	if err != nil {
		return nil, err
	}

	var result HandoffSent
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		prev, existed := doc.Handoffs[file]
		if !existed && len(doc.Handoffs) >= MaxHandoffs {
			return newError("limit", fmt.Sprintf("design/%s already has %d handoffs, the most a design can hold.", slug, MaxHandoffs), ErrLimitExceeded)
		}
		var prevEntry *HandoffEntry
		if existed {
			cp := prev
			prevEntry = &cp
		}
		var prevChosen *string
		if doc.Chosen != nil {
			c := *doc.Chosen
			prevChosen = &c
		}

		entry := HandoffEntry{
			Status:  "sent",
			Queued:  queued,
			SentAt:  formatTimestamp(s.now()),
			Feature: feature,
		}
		doc.Handoffs[file] = entry
		chosenFile := file
		doc.Chosen = &chosenFile
		if err := s.save(path, doc); err != nil {
			return err
		}
		result = HandoffSent{
			File:           file,
			Entry:          entry,
			PreviousEntry:  prevEntry,
			PreviousChosen: prevChosen,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// SetStatus records progress ("in_progress" or "implemented") on file,
// auto-setting chosen when no prior handoff exists for file.
func (s *HandoffStore) SetStatus(slug, file, status, note, previewURL string) (*HandoffEntry, error) {
	if !IsArtboardPath(file) {
		return nil, newError("invalid-input", "file must be a relative .html path inside the design", ErrInvalidInput)
	}
	if status != "in_progress" && status != "implemented" {
		return nil, newError("invalid-input", `status must be "in_progress" or "implemented"`, ErrInvalidInput)
	}
	if utf16Len(note) > MaxHandoffNoteLength {
		return nil, newError("invalid-input", fmt.Sprintf("note must have at most %d characters", MaxHandoffNoteLength), ErrInvalidInput)
	}
	cleanNote := normalizeNewlinesTrim(note)
	var cleanPreview string
	if previewURL != "" {
		validated, err := ValidatePreviewURL(previewURL)
		if err != nil {
			return nil, err
		}
		cleanPreview = validated
	}

	path, err := LocateDesignFile(s.designRoot, slug, HandoffsFile, false)
	if err != nil {
		return nil, err
	}

	var updated HandoffEntry
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		current, existed := doc.Handoffs[file]
		if !existed && len(doc.Handoffs) >= MaxHandoffs {
			return newError("limit", fmt.Sprintf("design/%s already has %d handoffs, the most a design can hold.", slug, MaxHandoffs), ErrLimitExceeded)
		}

		stamp := formatTimestamp(s.now())
		base := current
		if !existed {
			base = HandoffEntry{
				Status: status,
				Queued: false,
				SentAt: stamp,
			}
		}

		var startedAt *string
		if status == "in_progress" {
			if existed && current.Status == "in_progress" && current.StartedAt != nil {
				s := *current.StartedAt
				startedAt = &s
			} else {
				s := stamp
				startedAt = &s
			}
		} else if base.StartedAt != nil {
			s := *base.StartedAt
			startedAt = &s
		}

		var implementedAt *string
		if status == "implemented" {
			s := stamp
			implementedAt = &s
		}

		entry := HandoffEntry{
			Status:        status,
			Queued:        base.Queued,
			SentAt:        base.SentAt,
			StartedAt:     startedAt,
			ImplementedAt: implementedAt,
			Feature:       base.Feature,
			Note:          cleanNote,
			PreviewURL:    cleanPreview,
		}
		doc.Handoffs[file] = entry
		if !existed {
			chosenFile := file
			doc.Chosen = &chosenFile
		}
		if err := s.save(path, doc); err != nil {
			return err
		}
		updated = entry
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

func sameHandoffEntry(a, b HandoffEntry) bool {
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return string(ab) == string(bb)
}

// MarkQueued marks a sent handoff as queued unless it changed since MarkSent.
func (s *HandoffStore) MarkQueued(slug string, sent *HandoffSent) (bool, error) {
	if sent == nil || sent.Entry.Queued {
		return false, nil
	}
	path, err := LocateDesignFile(s.designRoot, slug, HandoffsFile, false)
	if err != nil {
		return false, err
	}
	changed := false
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		cur, ok := doc.Handoffs[sent.File]
		if !ok || !sameHandoffEntry(cur, sent.Entry) {
			return nil
		}
		cur.Queued = true
		doc.Handoffs[sent.File] = cur
		if err := s.save(path, doc); err != nil {
			return err
		}
		changed = true
		return nil
	})
	return changed, err
}

// RevertSent restores the previous handoff entry and chosen artboard if unchanged since MarkSent.
func (s *HandoffStore) RevertSent(slug string, sent *HandoffSent) (bool, error) {
	if sent == nil {
		return false, nil
	}
	path, err := LocateDesignFile(s.designRoot, slug, HandoffsFile, false)
	if err != nil {
		return false, err
	}
	reverted := false
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		cur, ok := doc.Handoffs[sent.File]
		if !ok || !sameHandoffEntry(cur, sent.Entry) {
			return nil
		}
		if sent.PreviousEntry != nil {
			doc.Handoffs[sent.File] = *sent.PreviousEntry
		} else {
			delete(doc.Handoffs, sent.File)
		}
		if doc.Chosen != nil && *doc.Chosen == sent.File {
			if sent.PreviousChosen != nil {
				if _, exists := doc.Handoffs[*sent.PreviousChosen]; exists {
					c := *sent.PreviousChosen
					doc.Chosen = &c
				} else {
					doc.Chosen = nil
				}
			} else {
				doc.Chosen = nil
			}
		}
		if err := s.save(path, doc); err != nil {
			return err
		}
		reverted = true
		return nil
	})
	return reverted, err
}
