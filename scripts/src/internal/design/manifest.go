package design

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	MaxManifestBytes = 256 * 1024
	MaxArtboards     = 64
	MaxArtboardSide  = 20000
)

// Artboard describes a single HTML artboard entry in design.json.
type Artboard struct {
	File     string `json:"file"`
	Title    string `json:"title"`
	Tradeoff string `json:"tradeoff"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
}

// DesignManifest represents a validated design/<slug>/design.json manifest.
type DesignManifest struct {
	Slug      string     `json:"slug"`
	Title     string     `json:"title"`
	Brief     string     `json:"brief"`
	Artboards []Artboard `json:"artboards"`
	Feature   string     `json:"feature,omitempty"`
	Warnings  []string   `json:"warnings,omitempty"`
}

// DesignSummary is a discovered design entry returned by ListDesigns.
type DesignSummary struct {
	Slug  string `json:"slug"`
	Title string `json:"title"`
	Mtime int64  `json:"mtime"`
	Valid bool   `json:"valid"`
}

func strictJSONInt(v any) (int, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	if i64, err := strconv.ParseInt(num.String(), 10, 64); err == nil {
		return int(i64), true
	}
	f, err := strconv.ParseFloat(num.String(), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, false
	}
	if f < math.MinInt || f > math.MaxInt {
		return 0, false
	}
	return int(f), true
}

func decodeJSONObject(raw []byte, label string) (map[string]any, error) {
	var syntaxCheck any
	if err := json.Unmarshal(raw, &syntaxCheck); err != nil {
		return nil, newError("invalid-file", fmt.Sprintf("%s is not valid JSON", label), ErrInvalidFile)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, newError("invalid-file", fmt.Sprintf("%s is not valid JSON", label), ErrInvalidFile)
	}
	obj, ok := val.(map[string]any)
	if !ok || obj == nil {
		return nil, newError("invalid-file", fmt.Sprintf("%s must be a JSON object", label), ErrInvalidFile)
	}
	return obj, nil
}

func parseManifest(slug string, raw []byte) (*DesignManifest, error) {
	record, err := decodeJSONObject(raw, "design.json")
	if err != nil {
		return nil, err
	}

	var titleStr string
	if rawTitle, has := record["title"]; has && rawTitle != nil {
		s, ok := rawTitle.(string)
		if !ok {
			return nil, newError("invalid-file", "title must be a string", ErrInvalidFile)
		}
		titleStr = strings.TrimSpace(s)
	} else if has && rawTitle == nil {
		return nil, newError("invalid-file", "title must be a string", ErrInvalidFile)
	}
	if titleStr == "" {
		titleStr = slug
	}

	var briefStr string
	if rawBrief, has := record["brief"]; has {
		s, ok := rawBrief.(string)
		if !ok {
			return nil, newError("invalid-file", "brief must be a string", ErrInvalidFile)
		}
		briefStr = strings.TrimSpace(s)
	}

	rawBoards, has := record["artboards"]
	if !has {
		return nil, newError("invalid-file", "artboards must be an array", ErrInvalidFile)
	}
	boardSlice, ok := rawBoards.([]any)
	if !ok {
		return nil, newError("invalid-file", "artboards must be an array", ErrInvalidFile)
	}
	if len(boardSlice) > MaxArtboards {
		return nil, newError("invalid-file", fmt.Sprintf("artboards must have at most %d entries", MaxArtboards), ErrInvalidFile)
	}

	artboards := make([]Artboard, 0, len(boardSlice))
	seenFiles := make(map[string]struct{}, len(boardSlice))
	for i, entry := range boardSlice {
		where := fmt.Sprintf("artboards[%d]", i)
		boardObj, ok := entry.(map[string]any)
		if !ok || boardObj == nil {
			return nil, newError("invalid-file", fmt.Sprintf("%s must be an object", where), ErrInvalidFile)
		}

		fileVal, _ := boardObj["file"].(string)
		segs, ok := RelativeSegments(fileVal)
		if !ok || strings.ToLower(filepath.Ext(segs[len(segs)-1])) != ".html" {
			return nil, newError("invalid-file", fmt.Sprintf("%s.file must be a relative .html path inside the design", where), ErrInvalidFile)
		}
		normFile := strings.Join(segs, "/")
		if _, dup := seenFiles[normFile]; dup {
			return nil, newError("invalid-file", fmt.Sprintf("%s.file %q is duplicated", where, normFile), ErrInvalidFile)
		}
		seenFiles[normFile] = struct{}{}

		var bTitle string
		if v, has := boardObj["title"]; has {
			s, ok := v.(string)
			if !ok {
				return nil, newError("invalid-file", fmt.Sprintf("%s.title must be a string", where), ErrInvalidFile)
			}
			bTitle = strings.TrimSpace(s)
		}
		if bTitle == "" {
			bTitle = normFile
		}

		var bTradeoff string
		if v, has := boardObj["tradeoff"]; has {
			s, ok := v.(string)
			if !ok {
				return nil, newError("invalid-file", fmt.Sprintf("%s.tradeoff must be a string", where), ErrInvalidFile)
			}
			bTradeoff = strings.TrimSpace(s)
		}

		w, ok := strictJSONInt(boardObj["width"])
		if !ok || w < 1 || w > MaxArtboardSide {
			return nil, newError("invalid-file", fmt.Sprintf("%s.width must be an integer between 1 and %d", where, MaxArtboardSide), ErrInvalidFile)
		}
		h, ok := strictJSONInt(boardObj["height"])
		if !ok || h < 1 || h > MaxArtboardSide {
			return nil, newError("invalid-file", fmt.Sprintf("%s.height must be an integer between 1 and %d", where, MaxArtboardSide), ErrInvalidFile)
		}

		artboards = append(artboards, Artboard{
			File:     normFile,
			Title:    bTitle,
			Tradeoff: bTradeoff,
			Width:    w,
			Height:   h,
		})
	}

	manifest := &DesignManifest{
		Slug:      slug,
		Title:     titleStr,
		Brief:     briefStr,
		Artboards: artboards,
	}
	if rawFeat, has := record["feature"]; has {
		if feat, ok := rawFeat.(string); ok && ValidFeaturePath(feat) {
			manifest.Feature = feat
		} else {
			manifest.Warnings = []string{"feature must be a relative odd/tasks/<name>.md path; it was ignored"}
		}
	}
	return manifest, nil
}

// ReadDesignManifest reads and validates design/<slug>/design.json with containment and limits.
func ReadDesignManifest(designRoot, slug string) (*DesignManifest, error) {
	path, err := ResolveInsideDesign(designRoot, slug, "design.json")
	if err != nil {
		return nil, err
	}
	raw, exists, err := readDesignFile(path, MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, newError("not-found", fmt.Sprintf("No design %q in design/.", slug), ErrNotFound)
	}
	return parseManifest(slug, raw)
}

// ListDesigns lists valid slug subdirectories under designRoot sorted by mtime desc.
func ListDesigns(designRoot string) ([]DesignSummary, error) {
	absRoot, err := filepath.Abs(designRoot)
	if err != nil {
		return []DesignSummary{}, nil
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		if isMissingErr(err) {
			return []DesignSummary{}, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(realRoot)
	if err != nil {
		if isMissingErr(err) {
			return []DesignSummary{}, nil
		}
		return nil, err
	}

	designs := make([]DesignSummary, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !ValidSlug(name) || (!entry.IsDir() && entry.Type()&os.ModeSymlink == 0) {
			continue
		}
		designDir, err := filepath.EvalSymlinks(filepath.Join(realRoot, name))
		if err != nil {
			if isMissingErr(err) {
				continue
			}
			return nil, err
		}
		if !Within(realRoot, designDir) || designDir == realRoot {
			continue
		}
		manifestPath, err := filepath.EvalSymlinks(filepath.Join(designDir, "design.json"))
		if err != nil {
			if isMissingErr(err) {
				continue
			}
			return nil, err
		}
		if !Within(designDir, manifestPath) || manifestPath == designDir {
			continue
		}
		info, err := os.Stat(manifestPath)
		if err != nil {
			if isMissingErr(err) {
				continue
			}
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}

		title := name
		valid := false
		if raw, exists, err := readDesignFile(manifestPath, MaxManifestBytes); err == nil && exists {
			if m, err := parseManifest(name, raw); err == nil {
				title = m.Title
				valid = true
			}
		}

		designs = append(designs, DesignSummary{
			Slug:  name,
			Title: title,
			Mtime: info.ModTime().UnixMilli(),
			Valid: valid,
		})
	}

	sort.Slice(designs, func(i, j int) bool {
		if designs[i].Mtime != designs[j].Mtime {
			return designs[i].Mtime > designs[j].Mtime
		}
		return designs[i].Slug < designs[j].Slug
	})
	return designs, nil
}
