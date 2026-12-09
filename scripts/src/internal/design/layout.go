package design

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

const (
	LayoutFile          = "layout.json"
	LayoutSystemKey     = "system"
	MaxLayoutPositions  = 100
	LayoutCoordinateMax = 2_000_000
	MaxLayoutFileBytes  = 256 * 1024
)

// Position stores canvas coordinates for an artboard or system board.
type Position struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Layout stores the canvas arrangement and board positions in layout.json.
type Layout struct {
	Arrangement string              `json:"arrangement"`
	Positions   map[string]Position `json:"positions"`
}

// LayoutStore owns design/<slug>/layout.json.
type LayoutStore struct {
	designRoot string
}

// NewLayoutStore creates a LayoutStore rooted at designRoot.
func NewLayoutStore(designRoot string) *LayoutStore {
	return &LayoutStore{designRoot: designRoot}
}

func validArrangement(a string) bool {
	return a == "row" || a == "column" || a == "grid" || a == "free"
}

func validCoord(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v == math.Trunc(v) && math.Abs(v) <= LayoutCoordinateMax
}

func strictJSONFloat(v any) (float64, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(num.String(), 64)
	if err != nil || !validCoord(f) {
		return 0, false
	}
	return f, true
}

// ValidateLayout validates an in-memory Layout value.
func ValidateLayout(l *Layout) error {
	if l == nil {
		return newError("invalid-input", "layout must be a JSON object", ErrInvalidInput)
	}
	if !validArrangement(l.Arrangement) {
		return newError("invalid-input", `arrangement must be "row", "column", "grid" or "free"`, ErrInvalidInput)
	}
	if l.Positions == nil {
		return newError("invalid-input", "positions must be an object", ErrInvalidInput)
	}
	if len(l.Positions) > MaxLayoutPositions {
		return newError("invalid-input", fmt.Sprintf("positions may hold at most %d boards", MaxLayoutPositions), ErrInvalidInput)
	}
	for k, pos := range l.Positions {
		if k != LayoutSystemKey && !IsArtboardPath(k) {
			return newError("invalid-input", fmt.Sprintf(`positions keys must be relative .html artboard paths or %q`, LayoutSystemKey), ErrInvalidInput)
		}
		if !validCoord(pos.X) || !validCoord(pos.Y) {
			return newError("invalid-input", fmt.Sprintf(`positions[%q] x and y must be integers between -%d and %d`, k, LayoutCoordinateMax, LayoutCoordinateMax), ErrInvalidInput)
		}
	}
	return nil
}

// ParseLayout strictly parses and validates a layout.json payload.
func ParseLayout(raw []byte) (*Layout, error) {
	record, err := decodeJSONObject(raw, "layout.json")
	if err != nil {
		return nil, newError("invalid-input", err.Error(), ErrInvalidInput)
	}

	var extras []string
	for k := range record {
		if k != "arrangement" && k != "positions" {
			extras = append(extras, k)
		}
	}
	if len(extras) > 0 {
		sort.Strings(extras)
		return nil, newError("invalid-input", fmt.Sprintf("layout has unknown keys: %s", strings.Join(extras, ", ")), ErrInvalidInput)
	}

	arrangement, _ := record["arrangement"].(string)
	if !validArrangement(arrangement) {
		return nil, newError("invalid-input", `arrangement must be "row", "column", "grid" or "free"`, ErrInvalidInput)
	}

	rawPos, has := record["positions"]
	if !has {
		return nil, newError("invalid-input", "positions must be an object", ErrInvalidInput)
	}
	posMap, ok := rawPos.(map[string]any)
	if !ok || posMap == nil {
		return nil, newError("invalid-input", "positions must be an object", ErrInvalidInput)
	}
	if len(posMap) > MaxLayoutPositions {
		return nil, newError("invalid-input", fmt.Sprintf("positions may hold at most %d boards", MaxLayoutPositions), ErrInvalidInput)
	}

	positions := make(map[string]Position, len(posMap))
	for k, rawVal := range posMap {
		if k != LayoutSystemKey && !IsArtboardPath(k) {
			return nil, newError("invalid-input", fmt.Sprintf(`positions keys must be relative .html artboard paths or %q`, LayoutSystemKey), ErrInvalidInput)
		}
		entry, ok := rawVal.(map[string]any)
		if !ok || entry == nil {
			return nil, newError("invalid-input", fmt.Sprintf(`positions[%q] must be an object with x and y`, k), ErrInvalidInput)
		}
		for ek := range entry {
			if ek != "x" && ek != "y" {
				return nil, newError("invalid-input", fmt.Sprintf(`positions[%q] may hold only x and y`, k), ErrInvalidInput)
			}
		}
		x, okX := strictJSONFloat(entry["x"])
		y, okY := strictJSONFloat(entry["y"])
		if !okX || !okY {
			return nil, newError("invalid-input", fmt.Sprintf(`positions[%q] x and y must be integers between -%d and %d`, k, LayoutCoordinateMax, LayoutCoordinateMax), ErrInvalidInput)
		}
		positions[k] = Position{X: x, Y: y}
	}
	return &Layout{Arrangement: arrangement, Positions: positions}, nil
}

// Read returns design/<slug>/layout.json, (nil, nil) if absent, or typed
// ErrUnreadableLayout if corrupt, oversized, or non-regular.
func (s *LayoutStore) Read(slug string) (*Layout, error) {
	path, err := LocateDesignFile(s.designRoot, slug, LayoutFile, false)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, err
		}
		return nil, &Error{
			Code:      "invalid-file",
			Message:   err.Error(),
			Err:       ErrUnreadableLayout,
			Secondary: ErrInvalidFile,
		}
	}

	raw, exists, err := readDesignFile(path, MaxLayoutFileBytes)
	if err != nil {
		return nil, &Error{
			Code:      "invalid-file",
			Message:   err.Error(),
			Err:       ErrUnreadableLayout,
			Secondary: ErrInvalidFile,
		}
	}
	if !exists {
		return nil, nil
	}
	layout, err := ParseLayout(raw)
	if err != nil {
		return nil, &Error{
			Code:      "invalid-file",
			Message:   err.Error(),
			Err:       ErrUnreadableLayout,
			Secondary: ErrInvalidFile,
		}
	}
	return layout, nil
}

// Save validates layout and writes design/<slug>/layout.json atomically.
func (s *LayoutStore) Save(slug string, layout *Layout) error {
	if err := ValidateLayout(layout); err != nil {
		return err
	}
	path, err := LocateDesignFile(s.designRoot, slug, LayoutFile, false)
	if err != nil {
		return err
	}

	data, err := json.MarshalIndent(layout, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > MaxLayoutFileBytes {
		return newError("invalid-input", fmt.Sprintf("layout.json exceeds %d bytes", MaxLayoutFileBytes), ErrInvalidInput)
	}
	return SerializeWrite(path, func() error {
		return WriteAtomicFile(path, data, 0o644)
	})
}
