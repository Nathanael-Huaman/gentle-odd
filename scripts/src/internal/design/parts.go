package design

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	PartsFile                = "parts.json"
	MaxParts                 = 100
	MaxPartsFileBytes        = 1024 * 1024
	MaxPartSelectorLength    = 500
	MaxPartExcerptLength     = 300
	MaxPartInstructionLength = 2000
	MaxPartNoteLength        = 1000
)

var partIDRegex = regexp.MustCompile(`^[a-z0-9]{1,32}$`)

// Part represents one artboard element handed off on its own in parts.json.
type Part struct {
	ID            string  `json:"id"`
	File          string  `json:"file"`
	Selector      string  `json:"selector"`
	Excerpt       string  `json:"excerpt"`
	Instruction   string  `json:"instruction,omitempty"`
	Status        string  `json:"status"`
	Queued        bool    `json:"queued"`
	SentAt        string  `json:"sentAt"`
	StartedAt     *string `json:"startedAt"`
	ImplementedAt *string `json:"implementedAt"`
	Note          string  `json:"note,omitempty"`
}

// PartsDocument is the top-level parts.json document.
type PartsDocument struct {
	Version int    `json:"version"`
	Parts   []Part `json:"parts"`
}

// PartInput describes a new part to append via PartsStore.Add.
type PartInput struct {
	File        string
	Selector    string
	Excerpt     string
	Instruction string
}

// PartsStoreOption configures PartsStore dependencies.
type PartsStoreOption func(*PartsStore)

// WithPartsClock overrides the clock used for timestamps.
func WithPartsClock(now func() time.Time) PartsStoreOption {
	return func(s *PartsStore) {
		if now != nil {
			s.now = now
		}
	}
}

// WithPartsIDGen overrides the random ID generator.
func WithPartsIDGen(gen func() string) PartsStoreOption {
	return func(s *PartsStore) {
		if gen != nil {
			s.randomID = gen
		}
	}
}

// PartsStore owns design/<slug>/parts.json.
type PartsStore struct {
	designRoot string
	now        func() time.Time
	randomID   func() string
}

// NewPartsStore creates a PartsStore rooted at designRoot.
func NewPartsStore(designRoot string, opts ...PartsStoreOption) *PartsStore {
	s := &PartsStore{
		designRoot: designRoot,
		now:        func() time.Time { return time.Now().UTC() },
		randomID:   defaultPartID,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func defaultPartID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func parsePartEntry(where string, v any) (Part, error) {
	item, ok := v.(map[string]any)
	if !ok || item == nil {
		return Part{}, newError("invalid-file", fmt.Sprintf("%s must be an object", where), ErrInvalidFile)
	}
	id, _ := item["id"].(string)
	if !partIDRegex.MatchString(id) {
		return Part{}, newError("invalid-file", fmt.Sprintf("%s.id must be 1 to 32 lowercase letters or digits", where), ErrInvalidFile)
	}
	file, _ := item["file"].(string)
	if !IsArtboardPath(file) {
		return Part{}, newError("invalid-file", fmt.Sprintf("%s.file must be a relative .html artboard path", where), ErrInvalidFile)
	}
	selector, okSel := item["selector"].(string)
	if !okSel || utf16Len(selector) < 1 || utf16Len(selector) > MaxPartSelectorLength {
		return Part{}, newError("invalid-file", fmt.Sprintf("%s.selector must have 1 to %d characters", where, MaxPartSelectorLength), ErrInvalidFile)
	}
	excerpt, okExc := item["excerpt"].(string)
	if !okExc || utf16Len(excerpt) > MaxPartExcerptLength {
		return Part{}, newError("invalid-file", fmt.Sprintf("%s.excerpt must be text of at most %d characters", where, MaxPartExcerptLength), ErrInvalidFile)
	}

	var instruction string
	if rawInst, has := item["instruction"]; has {
		s, ok := rawInst.(string)
		if !ok || utf16Len(s) > MaxPartInstructionLength {
			return Part{}, newError("invalid-file", fmt.Sprintf("%s.instruction must be text of at most %d characters", where, MaxPartInstructionLength), ErrInvalidFile)
		}
		instruction = s
	}

	status, _ := item["status"].(string)
	if status != "sent" && status != "in_progress" && status != "implemented" {
		return Part{}, newError("invalid-file", fmt.Sprintf("%s.status must be \"sent\", \"in_progress\" or \"implemented\"", where), ErrInvalidFile)
	}
	queued, ok := item["queued"].(bool)
	if !ok {
		return Part{}, newError("invalid-file", fmt.Sprintf("%s.queued must be true or false", where), ErrInvalidFile)
	}
	sentAt, ok := isValidNonEmptyTimestamp(item["sentAt"])
	if !ok {
		return Part{}, newError("invalid-file", fmt.Sprintf("%s.sentAt must be a timestamp", where), ErrInvalidFile)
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
			return Part{}, newError("invalid-file", fmt.Sprintf("%s.%s must be a timestamp or null", where, pair.key), ErrInvalidFile)
		}
		*pair.dst = &ts
	}

	var note string
	if rawNote, has := item["note"]; has {
		s, ok := rawNote.(string)
		if !ok || utf16Len(s) > MaxPartNoteLength {
			return Part{}, newError("invalid-file", fmt.Sprintf("%s.note must be text of at most %d characters", where, MaxPartNoteLength), ErrInvalidFile)
		}
		note = s
	}

	return Part{
		ID:            id,
		File:          file,
		Selector:      selector,
		Excerpt:       excerpt,
		Instruction:   instruction,
		Status:        status,
		Queued:        queued,
		SentAt:        sentAt,
		StartedAt:     startedAt,
		ImplementedAt: implementedAt,
		Note:          note,
	}, nil
}

func parsePartsDocument(raw []byte) (*PartsDocument, error) {
	record, err := decodeJSONObject(raw, "parts.json")
	if err != nil {
		return nil, err
	}
	ver, ok := strictJSONInt(record["version"])
	if !ok || ver != 1 {
		return nil, newError("invalid-file", "parts.json version must be 1", ErrInvalidFile)
	}
	rawParts, has := record["parts"]
	if !has {
		return nil, newError("invalid-file", "parts.json parts must be a list", ErrInvalidFile)
	}
	arr, ok := rawParts.([]any)
	if !ok {
		return nil, newError("invalid-file", "parts.json parts must be a list", ErrInvalidFile)
	}
	if len(arr) > MaxParts {
		return nil, newError("invalid-file", fmt.Sprintf("parts.json may hold at most %d parts", MaxParts), ErrInvalidFile)
	}

	seen := make(map[string]struct{}, len(arr))
	parts := make([]Part, 0, len(arr))
	for i, entry := range arr {
		p, err := parsePartEntry(fmt.Sprintf("parts[%d]", i), entry)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[p.ID]; dup {
			return nil, newError("invalid-file", "parts.json ids must be unique", ErrInvalidFile)
		}
		seen[p.ID] = struct{}{}
		parts = append(parts, p)
	}
	return &PartsDocument{Version: 1, Parts: parts}, nil
}

func (s *PartsStore) load(path string) (*PartsDocument, error) {
	raw, exists, err := readDesignFile(path, MaxPartsFileBytes)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &PartsDocument{Version: 1, Parts: []Part{}}, nil
	}
	return parsePartsDocument(raw)
}

func (s *PartsStore) save(slug, path string, doc *PartsDocument) error {
	if doc.Parts == nil {
		doc.Parts = []Part{}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > MaxPartsFileBytes {
		return newError("too-large", fmt.Sprintf("design/%s/%s would grow to %d bytes, past the 1 MiB it can hold; nothing was written.", slug, PartsFile, len(data)), ErrTooLarge)
	}
	return WriteAtomicFile(path, data, 0o644)
}

// Read returns design/<slug>/parts.json (or an empty document when absent).
func (s *PartsStore) Read(slug string) (*PartsDocument, error) {
	path, err := LocateDesignFile(s.designRoot, slug, PartsFile, false)
	if err != nil {
		return nil, err
	}
	return s.load(path)
}

// Add validates and appends a new part with status "sent".
func (s *PartsStore) Add(slug string, in PartInput) (*Part, error) {
	if !IsArtboardPath(in.File) {
		return nil, newError("invalid-input", "file must be a relative .html path inside the design", ErrInvalidInput)
	}
	selector := collapseWhitespace(in.Selector)
	if l := utf16Len(selector); l < 1 || l > MaxPartSelectorLength {
		return nil, newError("invalid-input", fmt.Sprintf("selector must have 1 to %d characters", MaxPartSelectorLength), ErrInvalidInput)
	}
	excerpt := strings.TrimSpace(truncateUTF16(collapseWhitespace(in.Excerpt), MaxPartExcerptLength))
	instruction := normalizeNewlinesTrim(in.Instruction)
	if utf16Len(instruction) > MaxPartInstructionLength {
		return nil, newError("invalid-input", fmt.Sprintf("instruction must have at most %d characters", MaxPartInstructionLength), ErrInvalidInput)
	}

	path, err := LocateDesignFile(s.designRoot, slug, PartsFile, false)
	if err != nil {
		return nil, err
	}

	var created Part
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		if len(doc.Parts) >= MaxParts {
			return newError("limit", fmt.Sprintf("design/%s already has %d parts, the most a design can hold.", slug, MaxParts), ErrLimitExceeded)
		}
		taken := make(map[string]struct{}, len(doc.Parts))
		for _, p := range doc.Parts {
			taken[p.ID] = struct{}{}
		}
		var id string
		for attempt := 0; attempt < 16; attempt++ {
			cand := s.randomID()
			if partIDRegex.MatchString(cand) {
				if _, exists := taken[cand]; !exists {
					id = cand
					break
				}
			}
		}
		if id == "" {
			return newError("id-exhausted", "No unique part id could be generated.", ErrIDExhausted)
		}
		p := Part{
			ID:          id,
			File:        in.File,
			Selector:    selector,
			Excerpt:     excerpt,
			Instruction: instruction,
			Status:      "sent",
			Queued:      false,
			SentAt:      formatTimestamp(s.now()),
		}
		doc.Parts = append(doc.Parts, p)
		if err := s.save(slug, path, doc); err != nil {
			return err
		}
		created = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// SetStatus updates part id's status ("in_progress" or "implemented") and note.
// It never touches handoffs.json or chosen.
func (s *PartsStore) SetStatus(slug, id, status, note string) (*Part, error) {
	return s.setStatus(slug, "", id, status, note)
}

// SetStatusForFile updates part id's status after verifying it belongs to file.
func (s *PartsStore) SetStatusForFile(slug, file, id, status, note string) (*Part, error) {
	return s.setStatus(slug, file, id, status, note)
}

func (s *PartsStore) setStatus(slug, expectedFile, id, status, note string) (*Part, error) {
	if status != "in_progress" && status != "implemented" {
		return nil, newError("invalid-input", `status must be "in_progress" or "implemented"`, ErrInvalidInput)
	}
	if utf16Len(note) > MaxPartNoteLength {
		return nil, newError("invalid-input", fmt.Sprintf("note must have at most %d characters", MaxPartNoteLength), ErrInvalidInput)
	}
	cleanNote := normalizeNewlinesTrim(note)

	path, err := LocateDesignFile(s.designRoot, slug, PartsFile, false)
	if err != nil {
		return nil, err
	}

	var updated Part
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		idx := -1
		for i := range doc.Parts {
			if doc.Parts[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return newError("not-found", fmt.Sprintf("No part %q in design/%s/parts.json.", id, slug), ErrNotFound)
		}
		cur := doc.Parts[idx]
		if expectedFile != "" && cur.File != expectedFile {
			return newError("invalid-input", fmt.Sprintf("Part %q belongs to %s, not %s.", id, cur.File, expectedFile), ErrInvalidInput)
		}

		stamp := formatTimestamp(s.now())
		var startedAt *string
		if status == "in_progress" {
			if cur.Status == "in_progress" && cur.StartedAt != nil {
				v := *cur.StartedAt
				startedAt = &v
			} else {
				v := stamp
				startedAt = &v
			}
		} else if cur.StartedAt != nil {
			v := *cur.StartedAt
			startedAt = &v
		}

		var implementedAt *string
		if status == "implemented" {
			v := stamp
			implementedAt = &v
		}

		next := Part{
			ID:            cur.ID,
			File:          cur.File,
			Selector:      cur.Selector,
			Excerpt:       cur.Excerpt,
			Instruction:   cur.Instruction,
			Status:        status,
			Queued:        cur.Queued,
			SentAt:        cur.SentAt,
			StartedAt:     startedAt,
			ImplementedAt: implementedAt,
			Note:          cleanNote,
		}
		doc.Parts[idx] = next
		if err := s.save(slug, path, doc); err != nil {
			return err
		}
		updated = next
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// MarkQueued marks a still-sent part as queued.
func (s *PartsStore) MarkQueued(slug, id string) (bool, error) {
	path, err := LocateDesignFile(s.designRoot, slug, PartsFile, false)
	if err != nil {
		return false, err
	}
	changed := false
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		for i := range doc.Parts {
			if doc.Parts[i].ID == id {
				if doc.Parts[i].Status != "sent" || doc.Parts[i].Queued {
					return nil
				}
				doc.Parts[i].Queued = true
				if err := s.save(slug, path, doc); err != nil {
					return err
				}
				changed = true
				return nil
			}
		}
		return nil
	})
	return changed, err
}

// Remove deletes part id regardless of status; returns false when absent.
func (s *PartsStore) Remove(slug, id string) (bool, error) {
	path, err := LocateDesignFile(s.designRoot, slug, PartsFile, false)
	if err != nil {
		return false, err
	}
	removed := false
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		for i := range doc.Parts {
			if doc.Parts[i].ID == id {
				doc.Parts = append(doc.Parts[:i], doc.Parts[i+1:]...)
				if err := s.save(slug, path, doc); err != nil {
					return err
				}
				removed = true
				return nil
			}
		}
		return nil
	})
	return removed, err
}

// RemoveSent deletes part id only if its status is still "sent".
func (s *PartsStore) RemoveSent(slug, id string) (*Part, error) {
	if !partIDRegex.MatchString(id) {
		return nil, newError("invalid-input", "id must be 1 to 32 lowercase letters or digits", ErrInvalidInput)
	}
	path, err := LocateDesignFile(s.designRoot, slug, PartsFile, false)
	if err != nil {
		return nil, err
	}
	var removed Part
	err = SerializeWrite(path, func() error {
		doc, err := s.load(path)
		if err != nil {
			return err
		}
		idx := -1
		for i := range doc.Parts {
			if doc.Parts[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return newError("not-found", fmt.Sprintf("No part %q in design/%s/parts.json.", id, slug), ErrNotFound)
		}
		p := doc.Parts[idx]
		if p.Status != "sent" {
			return newError("not-sent", fmt.Sprintf("Part %q is %s, not sent; only a sent part can be removed.", id, p.Status), ErrPartNotSent)
		}
		doc.Parts = append(doc.Parts[:idx], doc.Parts[idx+1:]...)
		if err := s.save(slug, path, doc); err != nil {
			return err
		}
		removed = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &removed, nil
}
