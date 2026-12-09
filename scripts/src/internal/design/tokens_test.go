package design

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSystemTokens(t *testing.T) {
	root := filepath.Join(t.TempDir(), "design")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	// Missing system.md -> Exists=false, no error
	res, err := ParseSystemTokens(root)
	if err != nil || res.Exists || len(res.Tokens) != 0 {
		t.Fatalf("expected Exists=false, got %+v, err=%v", res, err)
	}

	md := `# Design System

## Colors

| Token | Value | Usage |
| --- | --- | --- |
| ` + "`--bg`" + ` | ` + "`#ffffff`" + ` | Surface |
| ` + "`--fg`" + ` | ` + "`#111827`" + ` | Ink |
| ` + "`--bg`" + ` | ` + "`#000000`" + ` | Duplicate ignored |

## Shadows and motion

| Token | Value |
| --- | --- |
| ` + "`--shadow-sm`" + ` | ` + "`0 1px 2px rgba(0,0,0,0.05)`" + ` |
| ` + "`--ease-out`" + ` | ` + "`cubic-bezier(0.2, 0.8, 0.2, 1)`" + ` |
| ` + "`--duration-fast`" + ` | ` + "`120ms`" + ` |

## Radius

| Pair | Notes |
| --- | --- |
| ` + "`--radius-sm` 8px, `--radius-md` 12px" + ` | Inline pair |
`
	if err := os.WriteFile(filepath.Join(root, "system.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err = ParseSystemTokens(root)
	if err != nil {
		t.Fatalf("ParseSystemTokens failed: %v", err)
	}
	if !res.Exists || res.Problem != "" || len(res.Tokens) != 7 {
		t.Fatalf("unexpected result: %+v", res)
	}

	want := map[string]struct {
		val, group string
	}{
		"--bg":            {"#ffffff", "color"},
		"--fg":            {"#111827", "color"},
		"--shadow-sm":     {"0 1px 2px rgba(0,0,0,0.05)", "shadow"},
		"--ease-out":      {"cubic-bezier(0.2, 0.8, 0.2, 1)", "motion"},
		"--duration-fast": {"120ms", "motion"},
		"--radius-sm":     {"8px", "radius"},
		"--radius-md":     {"12px", "radius"},
	}
	for _, tok := range res.Tokens {
		w, ok := want[tok.Name]
		if !ok {
			t.Errorf("unexpected token %+v", tok)
			continue
		}
		if tok.Value != w.val || tok.Group != w.group {
			t.Errorf("token %s: got (%q, %q), want (%q, %q)", tok.Name, tok.Value, tok.Group, w.val, w.group)
		}
	}

	// Oversized system.md -> Exists=true, Problem="too-large"
	_ = os.WriteFile(filepath.Join(root, "system.md"), []byte(strings.Repeat("a", MaxSystemMDBytes+1)), 0o644)
	res, err = ParseSystemTokens(root)
	if err != nil || !res.Exists || res.Problem != "too-large" || len(res.Tokens) != 0 {
		t.Fatalf("expected too-large problem, got %+v, err=%v", res, err)
	}
}

func TestParseSystemTokensMultiRowEscapedPipeAndCap(t *testing.T) {
	md := `## Typography
| ` + "`--font-sans`" + ` | ` + "`Inter\\|Fallback`" + ` |
## Spacing
| ` + "`--sp-1`, `--sp-2`" + ` | ` + "`4px`, `8px`" + ` |
## Layout
| ` + "`--container`" + ` | ` + "`1200px`" + ` |
## Misc
| ` + "`--z-modal`" + ` | ` + "`50`" + ` |
`
	toks := ParseSystemTokensText(md)
	if len(toks) != 5 {
		t.Fatalf("expected 5 tokens, got %d: %+v", len(toks), toks)
	}
	if toks[0].Group != "font" || toks[0].Value != "Inter|Fallback" {
		t.Fatalf("unexpected escaped pipe font token: %+v", toks[0])
	}
	if toks[1].Name != "--sp-1" || toks[1].Group != "spacing" || toks[2].Name != "--sp-2" {
		t.Fatalf("unexpected multi-pair spacing tokens: %+v", toks[1:3])
	}
	if toks[3].Group != "layout" || toks[4].Group != "other" {
		t.Fatalf("unexpected layout/other groups: %+v", toks[3:5])
	}

	// Cap at 500 tokens
	var big strings.Builder
	big.WriteString("## Colors\n")
	for i := 0; i < 520; i++ {
		big.WriteString("| `--c-" + string(rune('a'+i/26)) + string(rune('a'+i%26)) + "-" + string(rune('0'+i%10)) + "` | `#fff` |\n")
	}
	capped := ParseSystemTokensText(big.String())
	if len(capped) != MaxSystemTokens {
		t.Fatalf("expected %d capped tokens, got %d", MaxSystemTokens, len(capped))
	}
}
