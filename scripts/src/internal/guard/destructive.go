package guard

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// DestructionKind classifies destructive commands following gentle-shell lib/destructive-command-guard.ts.
type DestructionKind string

const (
	KindFilesystem DestructionKind = "filesystem"
	KindGit        DestructionKind = "git"
	KindDatabase   DestructionKind = "database"
)

// DestructiveMatch represents a detected destructive shell segment.
type DestructiveMatch struct {
	Kind   DestructionKind `json:"kind"`
	Reason string          `json:"reason"`
	Index  int             `json:"index"`
}

type parsedWord struct {
	value          string
	raw            string
	hasDynamic     bool
	hasDollarQuote bool
	hasGlob        bool
	hasTilde       bool
	hasBrace       bool
	argIdx         int
}

var dataCommands = map[string]bool{
	"grep": true, "egrep": true, "fgrep": true, "rg": true, "ag": true, "ack": true,
	"echo": true, "printf": true, "cat": true, "head": true, "tail": true, "less": true, "more": true,
	"wc": true, "sort": true, "uniq": true, "cut": true, "tr": true, "jq": true, "diff": true,
	"ls": true, "file": true, "stat": true,
}

var (
	wrappers = map[string]bool{
		"env": true, "sudo": true, "command": true, "exec": true, "nohup": true, "timeout": true, "xargs": true,
		"nice": true, "time": true, "stdbuf": true, "unbuffer": true, "builtin": true,
	}

	wrapperValueOptions = map[string]map[string]bool{
		"env":     {"-u": true, "--unset": true, "-C": true, "--chdir": true, "-P": true, "-a": true, "--argv0": true, "-S": true, "--split-string": true},
		"sudo":    {"-u": true, "-g": true, "-h": true, "-p": true, "-C": true, "-D": true, "--user": true, "--group": true, "--host": true, "--prompt": true, "--chdir": true},
		"timeout": {"-s": true, "--signal": true, "-k": true, "--kill-after": true},
		"xargs":   {"-n": true, "-I": true, "-P": true, "--max-args": true, "--replace": true, "--max-procs": true},
		"nice":    {"-n": true, "--adjustment": true},
		"time":    {"-f": true, "--format": true, "-o": true, "--output": true},
		"stdbuf":  {"-i": true, "--input": true, "-o": true, "--output": true, "-e": true, "--error": true},
		"exec":    {"-a": true},
	}

	pureDataHdocCmds = map[string]bool{
		"cat": true, "tee": true, "echo": true, "printf": true,
		"head": true, "tail": true, "wc": true,
		"grep": true, "egrep": true, "fgrep": true, "rg": true,
		"sort": true, "cut": true, "tr": true, "diff": true, "cmp": true,
	}

	pureDataGitSubcommands = map[string]bool{
		"commit": true, "tag": true, "notes": true,
	}

	pureDataGHSubcommands = map[string]map[string]bool{
		"pr":      {"create": true, "edit": true, "comment": true},
		"issue":   {"create": true, "edit": true, "comment": true},
		"release": {"create": true, "edit": true, "comment": true},
	}

	inertCommands = map[string]bool{
		"cd": true, "pwd": true, "true": true, "false": true, "test": true, "[": true, "mkdir": true, "touch": true,
	}

	readOnlyGit = map[string]bool{
		"status": true, "log": true, "diff": true, "show": true, "rev-parse": true, "rev-list": true, "ls-files": true, "describe": true,
	}

	readOnlyGH = map[string]map[string]bool{
		"pr":    {"view": true, "list": true, "checks": true, "diff": true, "status": true},
		"issue": {"view": true, "list": true, "status": true},
		"run":   {"view": true, "list": true},
	}

	executableInterpreters = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true, "ash": true,
		"csh": true, "tcsh": true, "mksh": true, "env": true, "exec": true, "xargs": true,
		"psql": true, "mysql": true, "mariadb": true, "sqlite3": true, "sqlcmd": true, "mongosh": true, "redis-cli": true,
		"python": true, "python2": true, "python3": true, "node": true, "nodejs": true, "deno": true, "bun": true,
		"ruby": true, "perl": true, "php": true, "osascript": true, "awk": true, "gawk": true, "lua": true,
		"tclsh": true, "expect": true, "eval": true, "source": true, ".": true,
	}

	sqlClients = map[string]bool{
		"psql": true, "mysql": true, "mariadb": true, "sqlite3": true, "sqlcmd": true, "mongosh": true, "redis-cli": true,
	}

	shellWrappers = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true, "ash": true, "csh": true, "tcsh": true, "mksh": true,
	}

	pureReadOnlyChildCmds = map[string]bool{
		"ls": true, "pwd": true, "which": true, "type": true,
		"wc": true, "head": true, "tail": true, "cat": true, "nl": true,
		"grep": true, "egrep": true, "fgrep": true,
		"diff": true, "cmp": true, "comm": true, "cut": true, "tr": true,
		"basename": true, "dirname": true, "realpath": true, "readlink": true,
		"echo": true, "true": true, "false": true,
		"uname": true, "id": true, "whoami": true, "date": true, "printenv": true,
		"shasum": true, "sha256sum": true, "md5": true, "md5sum": true, "cksum": true,
	}

	deniedChildHeads = map[string]bool{
		"cd": true, "pushd": true, "popd": true, "eval": true, "exec": true, "source": true, ".": true,
		"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true, "ash": true,
		"csh": true, "tcsh": true, "mksh": true,
		"xargs": true, "env": true, "sudo": true, "gentle-odd": true,
		"command": true, "nohup": true, "nice": true, "time": true, "timeout": true, "stdbuf": true, "unbuffer": true,
	}

	gitSafeReadOnlySubcommands = map[string]bool{
		"status": true, "diff": true, "log": true, "show": true, "rev-parse": true,
		"ls-files": true, "ls-tree": true, "cat-file": true, "merge-base": true, "describe": true,
		"rev-list": true, "shortlog": true, "blame": true, "grep": true, "name-rev": true,
		"for-each-ref": true, "check-ignore": true, "check-attr": true, "version": true, "help": true,
	}

	allowedChildEnvVars = map[string]bool{
		"LANG":        true,
		"LC_ALL":      true,
		"LC_CTYPE":    true,
		"LC_COLLATE":  true,
		"TZ":          true,
		"NO_COLOR":    true,
		"FORCE_COLOR": true,
		"CLICOLOR":    true,
		"TERM":        true,
		"CI":          true,
		"CGO_ENABLED": true,
		"GOOS":        true,
		"GOARCH":      true,
	}

	envAssignRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*=`)
	dbDropRe     = regexp.MustCompile(`(?i)\b(drop\s+(table|database|schema|index|view)|truncate\s+(table\s+)?\S+)`)
	dbDeleteNoWh = regexp.MustCompile(`(?i)\bdelete\s+from\s+\S+`)
	dbWhereRe    = regexp.MustCompile(`(?i)\bwhere\b`)
)

// parseShellAST parses a shell command using LangBash, falling back to LangPOSIX if needed,
// and splits any brace expansions inside word literals.
func parseShellAST(command string) (*syntax.File, error) {
	pBash := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := pBash.Parse(strings.NewReader(command), "")
	if err == nil {
		splitAllBraces(file)
		return file, nil
	}
	pPosix := syntax.NewParser(syntax.Variant(syntax.LangPOSIX))
	if posixFile, pErr := pPosix.Parse(strings.NewReader(command), ""); pErr == nil {
		splitAllBraces(posixFile)
		return posixFile, nil
	}
	return nil, err
}

func splitAllBraces(file *syntax.File) {
	if file == nil {
		return
	}
	syntax.Walk(file, func(node syntax.Node) bool {
		if w, ok := node.(*syntax.Word); ok {
			syntax.SplitBraces(w)
		}
		return true
	})
}

func executableName(val string) string {
	return path.Base(strings.ReplaceAll(val, `\`, "/"))
}

func printNode(n syntax.Node) string {
	if n == nil {
		return ""
	}
	var buf strings.Builder
	_ = syntax.NewPrinter().Print(&buf, n)
	return buf.String()
}

func isHdocWordQuoted(w *syntax.Word) bool {
	if w == nil {
		return false
	}
	quoted := false
	syntax.Walk(w, func(n syntax.Node) bool {
		if quoted || n == nil {
			return false
		}
		switch p := n.(type) {
		case *syntax.SglQuoted, *syntax.DblQuoted:
			quoted = true
			return false
		case *syntax.Lit:
			if strings.ContainsRune(p.Value, '\\') {
				quoted = true
				return false
			}
		}
		return true
	})
	return quoted
}

func unescapeUnquotedHdoc(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			if next == '$' || next == '`' || next == '\\' {
				b.WriteByte(next)
				i++
				continue
			}
			if next == '\n' {
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func redirectBodyTexts(r *syntax.Redirect) []string {
	if r == nil {
		return nil
	}
	if r.Op == syntax.WordHdoc {
		if r.Word == nil {
			return nil
		}
		expanded := expandWordBraces(r.Word)
		out := make([]string, 0, len(expanded))
		for _, pw := range expanded {
			if pw.value != "" {
				out = append(out, pw.value)
			}
		}
		return out
	}
	if r.Hdoc == nil {
		return nil
	}
	unquoted := (r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc) && !isHdocWordQuoted(r.Word)
	if len(r.Hdoc.Parts) == 1 {
		if lit, ok := r.Hdoc.Parts[0].(*syntax.Lit); ok {
			val := lit.Value
			if unquoted {
				val = unescapeUnquotedHdoc(val)
			}
			return []string{val}
		}
	}
	if !unquoted {
		return []string{printNode(r.Hdoc)}
	}
	var b strings.Builder
	for _, part := range r.Hdoc.Parts {
		if lit, ok := part.(*syntax.Lit); ok {
			b.WriteString(unescapeUnquotedHdoc(lit.Value))
		} else {
			b.WriteString(printNode(part))
		}
	}
	return []string{b.String()}
}

func unescapeUnquotedLit(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if s[i] == '\n' {
				continue
			}
			b.WriteByte(s[i])
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unescapeDblQuotedLit(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			if next == '$' || next == '`' || next == '"' || next == '\\' {
				b.WriteByte(next)
				i++
				continue
			}
			if next == '\n' {
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func hasUnescapedGlob(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '*' || s[i] == '?' || s[i] == '[' {
			return true
		}
	}
	return false
}

func unescapeANSIC(s string) string {
	var b strings.Builder
	n := len(s)
	for i := 0; i < n; i++ {
		if s[i] != '\\' || i+1 >= n {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'e', 'E':
			b.WriteByte(0x1b)
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case '\\', '\'', '"', '?':
			b.WriteByte(s[i])
		case '0', '1', '2', '3', '4', '5', '6', '7':
			j := i + 1
			for j < n && j < i+3 && isOctalDigit(s[j]) {
				j++
			}
			v, err := strconv.ParseUint(s[i:j], 8, 64)
			if err == nil {
				b.WriteByte(byte(v))
				i = j - 1
				continue
			}
			b.WriteByte('\\')
			b.WriteByte(s[i])
		case 'x':
			j := i + 1
			for j < n && j < i+3 && isHexDigit(s[j]) {
				j++
			}
			if j > i+1 {
				v, err := strconv.ParseUint(s[i+1:j], 16, 8)
				if err == nil {
					b.WriteByte(byte(v))
					i = j - 1
					continue
				}
			}
			b.WriteString("\\x")
		case 'u', 'U':
			maxDigits := 4
			if s[i] == 'U' {
				maxDigits = 8
			}
			j := i + 1
			for j < n && j < i+1+maxDigits && isHexDigit(s[j]) {
				j++
			}
			if j > i+1 {
				v, err := strconv.ParseUint(s[i+1:j], 16, 32)
				if err == nil && v <= 0x10FFFF {
					b.WriteRune(rune(v))
					i = j - 1
					continue
				}
			}
			b.WriteByte('\\')
			b.WriteByte(s[i])
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func isOctalDigit(c byte) bool {
	return c >= '0' && c <= '7'
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

const maxBraceCartesian = 4096

func expandWordBraces(w *syntax.Word) []parsedWord {
	if w == nil {
		return nil
	}
	if len(w.Parts) == 0 {
		return []parsedWord{{}}
	}
	raw := printNode(w)
	variants := []parsedWord{{raw: raw}}

	var walkParts func(parts []syntax.WordPart, quoted bool, isFirst bool)
	walkParts = func(parts []syntax.WordPart, quoted bool, isFirst bool) {
		for idx, part := range parts {
			switch p := part.(type) {
			case *syntax.Lit:
				litVal := p.Value
				if quoted {
					litVal = unescapeDblQuotedLit(p.Value)
				} else {
					litVal = unescapeUnquotedLit(p.Value)
				}
				glob := !quoted && hasUnescapedGlob(p.Value)
				tilde := !quoted && isFirst && idx == 0 && strings.HasPrefix(p.Value, "~")
				for vi := range variants {
					variants[vi].value += litVal
					variants[vi].hasGlob = variants[vi].hasGlob || glob
					variants[vi].hasTilde = variants[vi].hasTilde || tilde
				}
			case *syntax.SglQuoted:
				s := p.Value
				dollar := false
				if p.Dollar {
					dollar = true
					s = unescapeANSIC(p.Value)
				}
				for vi := range variants {
					variants[vi].value += s
					variants[vi].hasDollarQuote = variants[vi].hasDollarQuote || dollar
				}
			case *syntax.DblQuoted:
				walkParts(p.Parts, true, false)
			case *syntax.BraceExp:
				if !p.Sequence && len(p.Elems) > 0 {
					elemVariants := make([][]parsedWord, len(p.Elems))
					for ei, elem := range p.Elems {
						ev := expandWordBraces(elem)
						if len(ev) == 0 {
							ev = []parsedWord{{}}
						}
						elemVariants[ei] = ev
					}
					combine := func(prefix, ev parsedWord) parsedWord {
						return parsedWord{
							value:          prefix.value + ev.value,
							raw:            raw,
							hasDynamic:     prefix.hasDynamic || ev.hasDynamic,
							hasDollarQuote: prefix.hasDollarQuote || ev.hasDollarQuote,
							hasGlob:        prefix.hasGlob || ev.hasGlob,
							hasTilde:       prefix.hasTilde || (isFirst && idx == 0 && prefix.value == "" && ev.hasTilde),
							hasBrace:       true,
						}
					}
					var next []parsedWord
					// Expand single-branch words without cap; cap only multi-brace cartesian growth,
					// and still include every brace element with representative prefix/suffix.
					capped := false
					for vi, prefix := range variants {
						for ei, evs := range elemVariants {
							for evi, ev := range evs {
								if len(variants) == 1 || len(next) < maxBraceCartesian || vi == 0 || (ei == 0 && evi == 0) {
									next = append(next, combine(prefix, ev))
								} else {
									capped = true
								}
							}
						}
					}
					_ = capped
					if len(next) > 0 {
						variants = next
					}
				} else {
					txt := printNode(p)
					for vi := range variants {
						variants[vi].hasDynamic = true
						variants[vi].value += txt
					}
				}
			default:
				txt := printNode(p)
				for vi := range variants {
					variants[vi].hasDynamic = true
					variants[vi].value += txt
				}
			}
		}
	}

	walkParts(w.Parts, false, true)
	return variants
}

func parseWord(w *syntax.Word) parsedWord {
	if w == nil {
		return parsedWord{}
	}
	variants := expandWordBraces(w)
	if len(variants) == 0 {
		return parsedWord{}
	}
	return variants[0]
}

func parseCallArgs(words []*syntax.Word) []parsedWord {
	out := make([]parsedWord, len(words))
	for i, w := range words {
		pw := parseWord(w)
		pw.argIdx = i
		out[i] = pw
	}
	return out
}

func expandCallArgs(words []*syntax.Word) []parsedWord {
	out := make([]parsedWord, 0, len(words))
	for i, w := range words {
		variants := expandWordBraces(w)
		if len(variants) == 0 {
			out = append(out, parsedWord{argIdx: i})
			continue
		}
		for _, v := range variants {
			v.argIdx = i
			out = append(out, v)
		}
	}
	return out
}

type envFlagInfo struct {
	isSplitNext     bool
	isSplitAttached bool
	attachedPayload string
	takesNext       bool
}

func parseEnvFlag(v string) envFlagInfo {
	if v == "-" {
		return envFlagInfo{}
	}
	if v == "--split-string" {
		return envFlagInfo{isSplitNext: true, takesNext: true}
	}
	if payload, ok := strings.CutPrefix(v, "--split-string="); ok {
		return envFlagInfo{isSplitAttached: true, attachedPayload: payload}
	}
	if strings.HasPrefix(v, "--") {
		if wrapperValueOptions["env"][v] {
			return envFlagInfo{takesNext: true}
		}
		return envFlagInfo{}
	}
	if !strings.HasPrefix(v, "-") || len(v) <= 1 {
		return envFlagInfo{}
	}
	flags := v[1:]
	for j := 0; j < len(flags); j++ {
		switch flags[j] {
		case 'S':
			if j+1 < len(flags) {
				return envFlagInfo{isSplitAttached: true, attachedPayload: flags[j+1:]}
			}
			return envFlagInfo{isSplitNext: true, takesNext: true}
		case 'u', 'C', 'P', 'a':
			return envFlagInfo{takesNext: j+1 >= len(flags)}
		}
	}
	return envFlagInfo{}
}

func envFlagTakesNextArg(flag string) bool {
	return parseEnvFlag(flag).takesNext
}

func envSplitStringValLooksLikeFlagOrAssign(val string) bool {
	return envTokensLookLikeFlagsOrAssignsMode(splitEnvStringMode(val, false), 0, false) ||
		envTokensLookLikeFlagsOrAssignsMode(splitEnvStringMode(val, true), 0, true)
}

func envTokensLookLikeFlagsOrAssignsMode(tokens []string, depth int, hashComment bool) bool {
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if envAssignRe.MatchString(tok) {
			continue
		}
		if !isKnownEnvFlag(tok) {
			return false
		}
		info := parseEnvFlag(tok)
		if info.isSplitAttached {
			if depth >= 4 || !envTokensLookLikeFlagsOrAssignsMode(splitEnvStringMode(info.attachedPayload, hashComment), depth+1, hashComment) {
				return false
			}
			continue
		}
		if info.isSplitNext {
			if i+1 >= len(tokens) || depth >= 4 || !envTokensLookLikeFlagsOrAssignsMode(splitEnvStringMode(tokens[i+1], hashComment), depth+1, hashComment) {
				return false
			}
			i++
			continue
		}
		if info.takesNext {
			if i+1 >= len(tokens) {
				return false
			}
			i++
		}
	}
	return true
}

func headCursor(args []parsedWord) int {
	cursor := 0
	for cursor < len(args) {
		val := args[cursor].value
		if envAssignRe.MatchString(val) {
			cursor++
			continue
		}
		name := executableName(val)
		if !wrappers[name] {
			break
		}
		cursor++
		valOpts := wrapperValueOptions[name]
		for cursor < len(args) && (strings.HasPrefix(args[cursor].value, "-") || (name == "env" && envAssignRe.MatchString(args[cursor].value))) {
			flag := args[cursor].value
			cursor++
			if envAssignRe.MatchString(flag) {
				continue
			}
			if flag == "--" {
				break
			}
			if name == "env" {
				info := parseEnvFlag(flag)
				splitVal := ""
				hasSplit := false
				if info.isSplitAttached {
					splitVal = info.attachedPayload
					hasSplit = true
				} else if info.isSplitNext && cursor < len(args) {
					splitVal = args[cursor].value
					cursor++
					hasSplit = true
				} else if info.takesNext && cursor < len(args) {
					cursor++
				}
				if hasSplit && !envSplitStringValLooksLikeFlagOrAssign(splitVal) {
					break
				}
				continue
			}
			if valOpts != nil && valOpts[flag] && cursor < len(args) {
				cursor++
			}
		}
		if name == "timeout" && cursor < len(args) {
			cursor++
		}
	}
	return cursor
}

func callInterpreterHeads(call *syntax.CallExpr) []string {
	if call == nil || len(call.Args) == 0 {
		return nil
	}
	args := expandCallArgs(call.Args)
	var heads []string
	c := headCursor(args)
	if c < len(args) {
		heads = append(heads, executableName(args[c].value))
	}
	for _, a := range args {
		if envAssignRe.MatchString(a.value) {
			continue
		}
		name := executableName(a.value)
		if c >= len(args) || name == "xargs" {
			heads = append(heads, name)
		}
		break
	}
	return heads
}

func callHasInterpreterOrSQLWord(args []parsedWord, skipDotAfterHead bool) bool {
	for idx, a := range args {
		name := executableName(a.value)
		if skipDotAfterHead && idx > 0 && name == "." {
			continue
		}
		if executableInterpreters[name] || sqlClients[name] {
			return true
		}
	}
	return false
}

func isPureDataCall(call *syntax.CallExpr) bool {
	if call == nil || len(call.Args) == 0 || len(call.Assigns) > 0 {
		return false
	}
	args := expandCallArgs(call.Args)
	for _, a := range args {
		if a.hasDynamic || a.hasDollarQuote {
			return false
		}
	}
	c := headCursor(args)
	if c != 0 || c >= len(args) {
		return false
	}
	if callHasInterpreterOrSQLWord(args, true) {
		return false
	}
	head := executableName(args[0].value)
	if pureDataHdocCmds[head] {
		switch head {
		case "rg":
			for _, a := range args[1:] {
				if a.value == "--" {
					break
				}
				if a.value == "--pre" || strings.HasPrefix(a.value, "--pre=") || a.value == "--pre-glob" || strings.HasPrefix(a.value, "--pre-glob=") {
					return false
				}
			}
		case "sort":
			for _, a := range args[1:] {
				if a.value == "--" {
					break
				}
				if matchesLongOptOrPrefix(a.value, "--compress-program", "--com") {
					return false
				}
			}
		}
		return true
	}
	if head == "git" {
		idx := 1
		for idx < len(args) {
			if args[idx].value == "--no-pager" || args[idx].value == "-P" || args[idx].value == "--literal-pathspecs" || args[idx].value == "--no-optional-locks" {
				idx++
			} else if args[idx].value == "-C" && idx+1 < len(args) {
				idx += 2
			} else {
				break
			}
		}
		return idx < len(args) && pureDataGitSubcommands[args[idx].value]
	}
	if head == "gh" && len(args) >= 3 {
		sub, ok := pureDataGHSubcommands[args[1].value]
		return ok && sub[args[2].value]
	}
	return false
}

type hdocFileAnalysis struct {
	allPureData     bool
	hasProcSubst    bool
	hdocsInCmdSubst map[*syntax.Redirect]bool
	sqlClients      []string
}

func analyzeHdocFile(file *syntax.File) hdocFileAnalysis {
	res := hdocFileAnalysis{
		allPureData:     true,
		hdocsInCmdSubst: make(map[*syntax.Redirect]bool),
	}
	if file == nil {
		res.allPureData = false
		return res
	}
	sawCall := false
	seenSQL := make(map[string]bool)
	seenCmdSubst := make(map[*syntax.CmdSubst]bool)

	syntax.Walk(file, func(node syntax.Node) bool {
		if node == nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.ProcSubst:
			res.hasProcSubst = true
			res.allPureData = false
		case *syntax.CmdSubst:
			if !seenCmdSubst[n] {
				syntax.Walk(n, func(sub syntax.Node) bool {
					if cs, ok := sub.(*syntax.CmdSubst); ok {
						seenCmdSubst[cs] = true
					}
					if r, ok := sub.(*syntax.Redirect); ok {
						res.hdocsInCmdSubst[r] = true
					}
					return true
				})
			}
		case *syntax.FuncDecl, *syntax.CoprocClause, *syntax.DeclClause, *syntax.LetClause, *syntax.ArithmCmd, *syntax.TestClause:
			res.allPureData = false
		case *syntax.Stmt:
			if n.Cmd == nil && len(n.Redirs) > 0 {
				res.allPureData = false
			}
		case *syntax.CallExpr:
			sawCall = true
			if !isPureDataCall(n) {
				res.allPureData = false
			}
			for _, h := range callInterpreterHeads(n) {
				if sqlClients[h] && !seenSQL[h] {
					seenSQL[h] = true
					res.sqlClients = append(res.sqlClients, h)
				}
			}
		}
		return true
	})

	if !sawCall {
		res.allPureData = false
	}
	return res
}

func (a hdocFileAnalysis) shouldSkipRedirect(r *syntax.Redirect) bool {
	if r == nil {
		return true
	}
	return a.allPureData && !a.hasProcSubst && !a.hdocsInCmdSubst[r]
}

func hasCommandWordPrefix(s, prefix string) bool {
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	if len(s) == len(prefix) {
		return true
	}
	next := s[len(prefix)]
	return next == ' ' || next == '\t'
}

func stripSQLLinePrefixes(body string) string {
	lines := strings.Split(body, "\n")
	changed := false
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		switch {
		case strings.HasPrefix(trimmed, `\!`):
			lines[i] = strings.TrimLeft(trimmed[2:], " \t")
			changed = true
		case hasCommandWordPrefix(trimmed, ".shell"):
			lines[i] = strings.TrimLeft(trimmed[len(".shell"):], " \t")
			changed = true
		case hasCommandWordPrefix(trimmed, ".system"):
			lines[i] = strings.TrimLeft(trimmed[len(".system"):], " \t")
			changed = true
		}
	}
	if !changed {
		return body
	}
	return strings.Join(lines, "\n")
}

func shellOptionValueCount(v string) int {
	if !strings.HasPrefix(v, "--") && (strings.HasPrefix(v, "-") || strings.HasPrefix(v, "+")) && len(v) > 1 {
		count := 0
		for i := 1; i < len(v); i++ {
			if v[i] == 'o' || v[i] == 'O' {
				count++
			}
		}
		return count
	}
	return 0
}

func isShellOptionFlag(v string) bool {
	return (strings.HasPrefix(v, "-") && v != "-") || (strings.HasPrefix(v, "+") && v != "+")
}

func shellDashCPayload(rest []parsedWord) (string, bool) {
	for i := 0; i < len(rest); i++ {
		v := rest[i].value
		if v == "--" || v == "-" {
			break
		}
		if isShellDashCFlag(v) {
			next := i + 1 + shellOptionValueCount(v)
			for next < len(rest) {
				nv := rest[next].value
				if nv == "--" || nv == "-" {
					next++
					if next < len(rest) {
						return rest[next].value, true
					}
					return "", false
				}
				if cnt := shellOptionValueCount(nv); cnt > 0 {
					next += 1 + cnt
					continue
				}
				if isShellOptionFlag(nv) {
					next++
					continue
				}
				return nv, true
			}
			return "", false
		}
		i += shellOptionValueCount(v)
	}
	return "", false
}

func isReadOnlyVCSCall(args []parsedWord, cursor int, pipedInto bool) bool {
	if pipedInto || cursor != 0 || len(args) == 0 {
		return false
	}
	name := args[0].value
	if name != "git" && name != "gh" {
		return false
	}
	for _, a := range args {
		if a.hasDynamic || a.hasDollarQuote {
			return false
		}
	}
	if name == "gh" {
		if len(args) < 3 {
			return false
		}
		sub, ok := readOnlyGH[args[1].value]
		return ok && sub[args[2].value]
	}
	idx := 1
	for idx < len(args) {
		if args[idx].value == "--no-pager" {
			idx++
		} else if args[idx].value == "-C" && idx+1 < len(args) {
			idx += 2
		} else {
			break
		}
	}
	if idx >= len(args) {
		return false
	}
	return readOnlyGit[args[idx].value]
}

// RecognizeDestructiveCommands parses a shell command into an AST and detects
// recognizable destructive filesystem, git, and database operations.
func RecognizeDestructiveCommands(command string) []DestructiveMatch {
	if strings.TrimSpace(command) == "" {
		return nil
	}
	file, err := parseShellAST(command)
	if err != nil {
		return fallbackRecognizeDestructiveCommands(command)
	}

	var matches []DestructiveMatch
	checkedHdocs := make(map[*syntax.Redirect]bool)
	pipedTargets := make(map[*syntax.Stmt]bool)
	hdocAnalysis := analyzeHdocFile(file)

	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				markLeftmostPipedStmt(n.Y, pipedTargets)
			}
		case *syntax.Redirect:
			if (n.Op == syntax.Hdoc || n.Op == syntax.DashHdoc || n.Op == syntax.WordHdoc) && !checkedHdocs[n] {
				checkedHdocs[n] = true
				if !hdocAnalysis.shouldSkipRedirect(n) {
					for _, body := range redirectBodyTexts(n) {
						matchedDB := false
						for _, sqlClient := range hdocAnalysis.sqlClients {
							if m, ok := detectDatabaseDestructionText(sqlClient, int(n.Pos().Offset()), body); ok {
								matches = append(matches, m)
								matchedDB = true
								break
							}
						}
						if !matchedDB {
							if m, ok := detectDatabaseDestructionText("psql", int(n.Pos().Offset()), body); ok {
								matches = append(matches, m)
							}
						}
						matches = append(matches, RecognizeDestructiveCommands(stripSQLLinePrefixes(body))...)
					}
				}
			}
		}
		return true
	})

	// Second pass: inspect every *syntax.CallExpr while letting syntax.Walk descend into CmdSubst/ProcSubst.
	syntax.Walk(file, func(node syntax.Node) bool {
		stmt, isStmt := node.(*syntax.Stmt)
		if !isStmt {
			return true
		}
		call, ok := stmt.Cmd.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		pipedInto := pipedTargets[stmt]
		perArg := expandCallArgsPerPos(call.Args)
		if !hasMultiVariantArg(perArg) {
			args := make([]parsedWord, len(perArg))
			for i, vs := range perArg {
				args[i] = vs[0]
			}
			matches = append(matches, inspectSingleCallArgs(call, args, pipedInto)...)
			return true
		}
		matches = append(matches, inspectBraceCallExpr(call, perArg, pipedInto)...)
		return true
	})

	return matches
}

func expandCallArgsPerPos(words []*syntax.Word) [][]parsedWord {
	perArg := make([][]parsedWord, len(words))
	for i, w := range words {
		variants := expandWordBraces(w)
		if len(variants) == 0 {
			perArg[i] = []parsedWord{{argIdx: i}}
			continue
		}
		seen := make(map[string]bool, len(variants))
		deduped := make([]parsedWord, 0, len(variants))
		for _, v := range variants {
			v.argIdx = i
			key := v.value + "\x00" + strconv.FormatBool(v.hasDynamic) + strconv.FormatBool(v.hasDollarQuote)
			if seen[key] {
				continue
			}
			seen[key] = true
			deduped = append(deduped, v)
		}
		perArg[i] = deduped
	}
	return perArg
}

func hasMultiVariantArg(perArg [][]parsedWord) bool {
	for _, vs := range perArg {
		if len(vs) > 1 {
			return true
		}
	}
	return false
}

func shellQuoteValue(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isKnownEnvFlag(v string) bool {
	if v == "-" {
		return true
	}
	if v == "--" || !strings.HasPrefix(v, "-") {
		return false
	}
	if strings.HasPrefix(v, "--") {
		opt, _, _ := strings.Cut(v, "=")
		switch opt {
		case "--ignore-environment", "--null", "--debug", "--help", "--version",
			"--block-signal", "--default-signal", "--ignore-signal",
			"--unset", "--chdir", "--argv0", "--split-string":
			return true
		}
		return false
	}
	flags := v[1:]
	for j := 0; j < len(flags); j++ {
		switch flags[j] {
		case 'i', '0', 'v':
			continue
		case 'u', 'C', 'S', 'P', 'a':
			return true
		default:
			return false
		}
	}
	return true
}

const maxEnvSplices = 16

func isEnvSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

func splitEnvString(s string) []string {
	return splitEnvStringMode(s, false)
}

func splitEnvStringMode(s string, hashComment bool) []string {
	var tokens []string
	var buf strings.Builder
	hasToken := false
	flush := func() {
		if hasToken {
			tokens = append(tokens, buf.String())
			buf.Reset()
			hasToken = false
		}
	}

	i := 0
	for i < len(s) {
		ch := s[i]
		if isEnvSpace(ch) {
			flush()
			i++
			continue
		}
		if hashComment && !hasToken && ch == '#' {
			break
		}
		if ch == '\'' {
			hasToken = true
			i++
			for i < len(s) && s[i] != '\'' {
				buf.WriteByte(s[i])
				i++
			}
			if i < len(s) && s[i] == '\'' {
				i++
			}
			continue
		}
		if ch == '"' {
			hasToken = true
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					next := s[i+1]
					if next == '\\' || next == '"' || next == '\'' || next == '$' {
						buf.WriteByte(next)
						i += 2
						continue
					}
				}
				buf.WriteByte(s[i])
				i++
			}
			if i < len(s) && s[i] == '"' {
				i++
			}
			continue
		}
		if ch == '\\' {
			hasToken = true
			if i+1 < len(s) {
				buf.WriteByte(s[i+1])
				i += 2
			} else {
				buf.WriteByte('\\')
				i++
			}
			continue
		}
		hasToken = true
		buf.WriteByte(ch)
		i++
	}
	flush()
	return tokens
}

func shellJoin(args []string) string {
	if len(args) == 0 {
		return ""
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuoteValue(a)
	}
	return strings.Join(quoted, " ")
}

func spliceEnvArgs(args []string) ([]string, bool) {
	return spliceEnvArgsMode(args, false)
}

func spliceEnvArgsMode(args []string, hashComment bool) ([]string, bool) {
	cur := append([]string(nil), args...)
	didSplice := false
	splices := 0

	i := 0
	for i < len(cur) && splices < maxEnvSplices {
		val := cur[i]
		if envAssignRe.MatchString(val) {
			i++
			continue
		}
		name := executableName(val)
		if !wrappers[name] {
			break
		}
		i++
		if name != "env" {
			valOpts := wrapperValueOptions[name]
			for i < len(cur) && strings.HasPrefix(cur[i], "-") {
				flag := cur[i]
				i++
				if flag == "--" {
					break
				}
				if valOpts != nil && valOpts[flag] && i < len(cur) {
					i++
				}
			}
			if name == "timeout" && i < len(cur) {
				i++
			}
			continue
		}

		j := i
		for j < len(cur) && splices < maxEnvSplices {
			v := cur[j]
			if v == "--" {
				j++
				break
			}
			if envAssignRe.MatchString(v) {
				j++
				continue
			}
			if !strings.HasPrefix(v, "-") {
				break
			}
			info := parseEnvFlag(v)
			if info.isSplitAttached {
				spliced := splitEnvStringMode(info.attachedPayload, hashComment)
				next := make([]string, 0, len(cur)-1+len(spliced))
				next = append(next, cur[:j]...)
				next = append(next, spliced...)
				next = append(next, cur[j+1:]...)
				cur = next
				didSplice = true
				splices++
				continue
			}
			if info.isSplitNext {
				if j+1 >= len(cur) {
					j++
					break
				}
				spliced := splitEnvStringMode(cur[j+1], hashComment)
				next := make([]string, 0, len(cur)-2+len(spliced))
				next = append(next, cur[:j]...)
				next = append(next, spliced...)
				next = append(next, cur[j+2:]...)
				cur = next
				didSplice = true
				splices++
				continue
			}
			if info.takesNext {
				if j+1 < len(cur) {
					j += 2
				} else {
					j++
				}
				continue
			}
			j++
		}
		i = j
	}
	return cur, didSplice
}

func envSplitStringPayloads(args []parsedWord) []string {
	raw := make([]string, len(args))
	for i, a := range args {
		raw[i] = a.value
	}
	var payloads []string
	seen := make(map[string]bool)
	for _, hashComment := range []bool{false, true} {
		spliced, didSplice := spliceEnvArgsMode(raw, hashComment)
		if !didSplice {
			continue
		}
		joined := shellJoin(spliced)
		if joined != "" && !seen[joined] {
			seen[joined] = true
			payloads = append(payloads, joined)
		}
	}
	return payloads
}

func pickEnvRepArg(variants []parsedWord) string {
	for _, w := range variants {
		v := w.value
		if strings.HasPrefix(v, "-") && v != "--" {
			info := parseEnvFlag(v)
			if !info.takesNext && !info.isSplitAttached {
				return v
			}
		}
	}
	for _, w := range variants {
		v := w.value
		if strings.HasPrefix(v, "-") && v != "--" {
			return v
		}
	}
	for _, w := range variants {
		if executableName(w.value) == "env" || envAssignRe.MatchString(w.value) {
			return w.value
		}
	}
	if len(variants) > 0 {
		return variants[0].value
	}
	return ""
}

func envSplitStringPayloadsPerArg(restPerArg [][]parsedWord) []string {
	var payloads []string
	seen := make(map[string]bool)
	addSpliced := func(rawArgs []string) {
		for _, hashComment := range []bool{false, true} {
			spliced, didSplice := spliceEnvArgsMode(rawArgs, hashComment)
			if !didSplice {
				continue
			}
			joined := shellJoin(spliced)
			if joined != "" && !seen[joined] {
				seen[joined] = true
				payloads = append(payloads, joined)
			}
		}
	}

	total := 1
	for _, vs := range restPerArg {
		if len(vs) > 0 {
			total *= len(vs)
			if total > 64 {
				break
			}
		}
	}
	if total <= 64 {
		buf := make([]string, 1+len(restPerArg))
		buf[0] = "env"
		var walkCombo func(idx int)
		walkCombo = func(idx int) {
			if idx == len(restPerArg) {
				addSpliced(buf)
				return
			}
			for _, v := range restPerArg[idx] {
				buf[idx+1] = v.value
				walkCombo(idx + 1)
			}
		}
		walkCombo(0)
		return payloads
	}

	flat := make([]string, 1, 1+len(restPerArg))
	flat[0] = "env"
	for _, vs := range restPerArg {
		for _, v := range vs {
			flat = append(flat, v.value)
		}
	}
	addSpliced(flat)

	base := make([]string, 1+len(restPerArg))
	base[0] = "env"
	for i, vs := range restPerArg {
		base[i+1] = pickEnvRepArg(vs)
	}
	addSpliced(base)
	for i, vs := range restPerArg {
		if len(vs) <= 1 {
			continue
		}
		orig := base[i+1]
		for _, v := range vs {
			base[i+1] = v.value
			addSpliced(base)
		}
		base[i+1] = orig
	}
	for i := 0; i+1 < len(restPerArg); i++ {
		for _, sv := range restPerArg[i] {
			fi := parseEnvFlag(sv.value)
			if !(fi.isSplitNext && fi.takesNext) {
				continue
			}
			pair := append([]string(nil), base...)
			pair[i+1] = sv.value
			for _, pv := range restPerArg[i+1] {
				pair[i+2] = pv.value
				addSpliced(pair)
			}
			break
		}
	}
	return payloads
}

func inspectSingleCallArgs(call *syntax.CallExpr, args []parsedWord, pipedInto bool) []DestructiveMatch {
	var matches []DestructiveMatch
	for _, payload := range envSplitStringPayloads(args) {
		matches = append(matches, RecognizeDestructiveCommands(payload)...)
	}

	c := headCursor(args)
	if c >= len(args) {
		return matches
	}
	head := executableName(args[c].value)
	argPosIdx := args[c].argIdx
	if argPosIdx < 0 || argPosIdx >= len(call.Args) {
		argPosIdx = 0
	}
	headIdx := int(call.Args[argPosIdx].Pos().Offset())
	rest := args[c+1:]

	if dataCommands[head] || inertCommands[head] || isReadOnlyVCSCall(args, c, pipedInto) {
		return matches
	}

	if m, ok := detectFilesystemDestruction(head, headIdx, rest); ok {
		matches = append(matches, m)
		return matches
	}
	if head == "git" {
		if m, ok := detectGitDestruction(headIdx, rest); ok {
			matches = append(matches, m)
			return matches
		}
	}
	if m, ok := detectDatabaseDestruction(head, headIdx, rest); ok {
		matches = append(matches, m)
		return matches
	}
	if shellWrappers[head] {
		if payload, ok := shellDashCPayload(rest); ok {
			matches = append(matches, RecognizeDestructiveCommands(payload)...)
		}
	}
	if head == "eval" && len(rest) > 0 {
		joined := make([]string, len(rest))
		for i, a := range rest {
			joined[i] = a.value
		}
		matches = append(matches, RecognizeDestructiveCommands(strings.Join(joined, " "))...)
	}
	return matches
}

func isUnconditionalDashDash(vs []parsedWord) bool {
	if len(vs) == 0 {
		return false
	}
	for _, v := range vs {
		if v.value != "--" {
			return false
		}
	}
	return true
}

func flattenUnionArgs(perArg [][]parsedWord, stopOnUnconditionalDashDash bool) []parsedWord {
	var out []parsedWord
	for _, vs := range perArg {
		if stopOnUnconditionalDashDash && isUnconditionalDashDash(vs) {
			break
		}
		for _, v := range vs {
			if stopOnUnconditionalDashDash && v.value == "--" {
				continue
			}
			out = append(out, v)
		}
	}
	return out
}

func shellDashCPayloadsPerArg(restPerArg [][]parsedWord) []string {
	var payloads []string
	seen := make(map[string]bool)
	addPayload := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			payloads = append(payloads, s)
		}
	}

	for i := 0; i < len(restPerArg); i++ {
		if isUnconditionalDashDash(restPerArg[i]) {
			break
		}
		hasDashC := false
		minOptVals := -1
		skipCounts := make(map[int]bool)
		for _, w := range restPerArg[i] {
			cnt := shellOptionValueCount(w.value)
			if isShellDashCFlag(w.value) {
				hasDashC = true
				skipCounts[cnt] = true
			}
			if minOptVals == -1 || cnt < minOptVals {
				minOptVals = cnt
			}
		}
		if hasDashC {
			for skipOptArgs := range skipCounts {
				next := i + 1 + skipOptArgs
				for next < len(restPerArg) {
					hasEndMarker := false
					maxOptValCount := 0
					hasNonFlag := false
					allFlags := true
					for _, w := range restPerArg[next] {
						nv := w.value
						if nv == "--" || nv == "-" {
							hasEndMarker = true
							continue
						}
						if cnt := shellOptionValueCount(nv); cnt > 0 {
							if cnt > maxOptValCount {
								maxOptValCount = cnt
							}
							continue
						}
						if isShellOptionFlag(nv) {
							continue
						}
						allFlags = false
						hasNonFlag = true
						addPayload(nv)
					}
					if hasEndMarker && next+1 < len(restPerArg) {
						for _, w := range restPerArg[next+1] {
							addPayload(w.value)
						}
					}
					if maxOptValCount > 0 && next+1+maxOptValCount < len(restPerArg) {
						for _, w := range restPerArg[next+1+maxOptValCount] {
							if !isShellOptionFlag(w.value) && w.value != "-" && w.value != "--" {
								addPayload(w.value)
							}
						}
					}
					if allFlags || !hasNonFlag {
						next += 1 + maxOptValCount
						continue
					}
					break
				}
			}
		}
		if minOptVals > 0 {
			i += minOptVals
		}
	}
	return payloads
}

func addWrapperTargets(head string, pos int, perArg [][]parsedWord, targets map[int]bool) {
	valOpts := wrapperValueOptions[head]
	nextPos := pos + 1
	for nextPos < len(perArg) {
		hasFlag := false
		hasValueFlag := false
		hasNonFlag := false
		for _, fw := range perArg[nextPos] {
			if strings.HasPrefix(fw.value, "-") {
				hasFlag = true
				if (valOpts != nil && valOpts[fw.value]) || (head == "env" && envFlagTakesNextArg(fw.value)) {
					hasValueFlag = true
				}
			} else {
				hasNonFlag = true
			}
		}
		if hasNonFlag {
			if head == "timeout" && nextPos == pos+1 {
				targets[nextPos+1] = true
			} else {
				targets[nextPos] = true
			}
		}
		if hasValueFlag && nextPos+2 < len(perArg) {
			targets[nextPos+2] = true
		}
		if !hasFlag {
			break
		}
		if hasValueFlag {
			nextPos += 2
		} else {
			nextPos++
		}
	}
	if head == "timeout" && nextPos < len(perArg) {
		targets[nextPos+1] = true
	} else if nextPos < len(perArg) {
		targets[nextPos] = true
	}
}

func inspectBraceCallExpr(call *syntax.CallExpr, perArg [][]parsedWord, pipedInto bool) []DestructiveMatch {
	// Small cartesian products can be checked with exact per-argument combinations.
	total := 1
	for _, vs := range perArg {
		total *= len(vs)
		if total > 64 {
			break
		}
	}
	if total <= 64 {
		var matches []DestructiveMatch
		buf := make([]parsedWord, len(perArg))
		var walkCombo func(idx int)
		walkCombo = func(idx int) {
			if idx == len(perArg) {
				matches = append(matches, inspectSingleCallArgs(call, buf, pipedInto)...)
				return
			}
			for _, v := range perArg[idx] {
				buf[idx] = v
				walkCombo(idx + 1)
			}
		}
		walkCombo(0)
		// Also inspect flattened union (e.g. `{rm,-rf} /`).
		matches = append(matches, inspectSingleCallArgs(call, flattenUnionArgs(perArg, false), pipedInto)...)
		return matches
	}

	// For >64 combinations, inspect the flattened union of ALL brace elements at each arg position
	// without dropping any element beyond 64.
	var matches []DestructiveMatch
	visitedPos := make(map[int]bool)
	var inspectAtPos func(pos int)
	inspectAtPos = func(pos int) {
		if pos >= len(perArg) || visitedPos[pos] {
			return
		}
		visitedPos[pos] = true

		headIdx := int(call.Args[pos].Pos().Offset())
		restPerArg := perArg[pos+1:]
		rmRest := flattenUnionArgs(restPerArg, true)
		allRest := flattenUnionArgs(restPerArg, false)

		canSkipEnv := false
		wrapperSkipTargets := make(map[int]bool)

		for hwi, hw := range perArg[pos] {
			if envAssignRe.MatchString(hw.value) {
				canSkipEnv = true
				continue
			}
			head := executableName(hw.value)
			if wrappers[head] {
				if head == "env" {
					for _, p := range envSplitStringPayloadsPerArg(restPerArg) {
						matches = append(matches, RecognizeDestructiveCommands(p)...)
					}
				}
				addWrapperTargets(head, pos, perArg, wrapperSkipTargets)
				continue
			}
			if dataCommands[head] || inertCommands[head] {
				continue
			}
			samePosSiblings := make([]parsedWord, 0, len(perArg[pos])-1)
			for sibIdx, sw := range perArg[pos] {
				if sibIdx != hwi && sw.value != "--" {
					samePosSiblings = append(samePosSiblings, sw)
				}
			}
			rmRestWithSiblings := append(samePosSiblings, rmRest...)
			if m, ok := detectFilesystemDestruction(head, headIdx, rmRestWithSiblings); ok {
				matches = append(matches, m)
				continue
			}
			if head == "git" {
				// Inspect every plausible subcommand position in restPerArg.
				for subPos := 0; subPos < len(restPerArg); subPos++ {
					allFlags := true
					for _, sw := range restPerArg[subPos] {
						if !strings.HasPrefix(sw.value, "-") {
							allFlags = false
							if !readOnlyGit[sw.value] {
								subRest := flattenUnionArgs(restPerArg[subPos+1:], false)
								if m, ok := detectGitDestruction(headIdx, append([]parsedWord{sw}, subRest...)); ok {
									matches = append(matches, m)
								}
							}
						}
					}
					if !allFlags {
						// Still advance if this position could also be a flag value (e.g. after -C/-c)
						if subPos == 0 {
							continue
						}
						prevCouldTakeVal := false
						for _, pw := range restPerArg[subPos-1] {
							if pw.value == "-C" || pw.value == "-c" || pw.value == "--git-dir" || pw.value == "--work-tree" {
								prevCouldTakeVal = true
								break
							}
						}
						if !prevCouldTakeVal {
							break
						}
					}
				}
			}
			if m, ok := detectDatabaseDestruction(head, headIdx, allRest); ok {
				matches = append(matches, m)
				continue
			}
			if shellWrappers[head] {
				for _, payload := range shellDashCPayloadsPerArg(restPerArg) {
					matches = append(matches, RecognizeDestructiveCommands(payload)...)
				}
			}
			if head == "eval" && len(allRest) > 0 {
				for _, aw := range allRest {
					matches = append(matches, RecognizeDestructiveCommands(aw.value)...)
				}
			}
		}

		if canSkipEnv {
			inspectAtPos(pos + 1)
		}
		for nextPos := range wrapperSkipTargets {
			inspectAtPos(nextPos)
		}
	}

	inspectAtPos(0)
	return matches
}

func collectShellAndEvalPayloadsPerArg(perArg [][]parsedWord) []string {
	var payloads []string
	seen := make(map[string]bool)
	addPayload := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			payloads = append(payloads, s)
		}
	}
	visitedPos := make(map[int]bool)
	var walkPos func(pos int)
	walkPos = func(pos int) {
		if pos >= len(perArg) || visitedPos[pos] {
			return
		}
		visitedPos[pos] = true
		restPerArg := perArg[pos+1:]
		canSkipEnv := false
		wrapperSkipTargets := make(map[int]bool)
		for _, hw := range perArg[pos] {
			if envAssignRe.MatchString(hw.value) {
				canSkipEnv = true
				continue
			}
			head := executableName(hw.value)
			if wrappers[head] {
				if head == "env" {
					for _, p := range envSplitStringPayloadsPerArg(restPerArg) {
						addPayload(p)
					}
				}
				addWrapperTargets(head, pos, perArg, wrapperSkipTargets)
				continue
			}
			if shellWrappers[head] {
				for _, p := range shellDashCPayloadsPerArg(restPerArg) {
					addPayload(p)
				}
			}
			if head == "eval" {
				for _, aw := range flattenUnionArgs(restPerArg, false) {
					addPayload(aw.value)
				}
			}
		}
		if canSkipEnv {
			walkPos(pos + 1)
		}
		for nextPos := range wrapperSkipTargets {
			walkPos(nextPos)
		}
	}
	walkPos(0)
	return payloads
}

func markLeftmostPipedStmt(s *syntax.Stmt, piped map[*syntax.Stmt]bool) {
	if s == nil {
		return
	}
	piped[s] = true
	if bin, ok := s.Cmd.(*syntax.BinaryCmd); ok && (bin.Op == syntax.Pipe || bin.Op == syntax.PipeAll) {
		markLeftmostPipedStmt(bin.X, piped)
	}
}

func fallbackRecognizeDestructiveCommands(command string) []DestructiveMatch {
	var matches []DestructiveMatch
	// Split on newlines and common delimiters to ensure malformed quotes/parens cannot hide destructive commands.
	replacer := strings.NewReplacer(";", "\n", "&&", "\n", "||", "\n", "|", "\n", "$(", "\n", "`", "\n")
	normalized := replacer.Replace(command)
	for _, line := range strings.Split(normalized, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		words := make([]parsedWord, len(fields))
		for i, f := range fields {
			clean := strings.Trim(f, `"'`)
			words[i] = parsedWord{value: clean, raw: f}
		}
		c := headCursor(words)
		if c >= len(words) {
			continue
		}
		head := executableName(words[c].value)
		rest := words[c+1:]
		if m, ok := detectFilesystemDestruction(head, 0, rest); ok {
			matches = append(matches, m)
		} else if head == "git" {
			if m, ok := detectGitDestruction(0, rest); ok {
				matches = append(matches, m)
			}
		} else if m, ok := detectDatabaseDestruction(head, 0, rest); ok {
			matches = append(matches, m)
		}
	}
	if len(matches) == 0 {
		if m, ok := detectDatabaseDestructionText("psql", 0, command); ok {
			matches = append(matches, m)
		}
	}
	return matches
}

func isShellDashCFlag(arg string) bool {
	if arg == "-c" || arg == "-lc" {
		return true
	}
	if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 1 {
		return strings.ContainsRune(arg[1:], 'c')
	}
	return false
}

func detectFilesystemDestruction(head string, idx int, args []parsedWord) (DestructiveMatch, bool) {
	switch head {
	case "rm":
		recursive := false
		for _, a := range args {
			if a.value == "--" {
				break
			}
			if a.value == "--recursive" {
				recursive = true
				break
			}
			if strings.HasPrefix(a.value, "-") && !strings.HasPrefix(a.value, "--") {
				if strings.ContainsAny(a.value[1:], "rR") {
					recursive = true
					break
				}
			}
		}
		if recursive {
			return DestructiveMatch{Kind: KindFilesystem, Reason: "recursive rm command", Index: idx}, true
		}
	case "find":
		for _, a := range args {
			if a.value == "-delete" {
				return DestructiveMatch{Kind: KindFilesystem, Reason: "find -delete command", Index: idx}, true
			}
		}
	case "shred", "mkfs", "mkfs.ext4", "mkfs.apfs", "diskutil":
		if head == "diskutil" {
			for _, a := range args {
				if strings.HasPrefix(strings.ToLower(a.value), "erase") || strings.EqualFold(a.value, "zeroDisk") {
					return DestructiveMatch{Kind: KindFilesystem, Reason: "destructive diskutil operation", Index: idx}, true
				}
			}
			return DestructiveMatch{}, false
		}
		return DestructiveMatch{Kind: KindFilesystem, Reason: "destructive filesystem utility: " + head, Index: idx}, true
	case "dd":
		for _, a := range args {
			if strings.HasPrefix(a.value, "of=/dev/") {
				return DestructiveMatch{Kind: KindFilesystem, Reason: "dd writing to block device", Index: idx}, true
			}
		}
	case "chmod":
		hasRecursive := false
		has777 := false
		for _, a := range args {
			if a.value == "-R" || a.value == "--recursive" {
				hasRecursive = true
			}
			if a.value == "777" || a.value == "0777" {
				has777 = true
			}
		}
		if hasRecursive && has777 {
			return DestructiveMatch{Kind: KindFilesystem, Reason: "recursive chmod 777", Index: idx}, true
		}
	}
	return DestructiveMatch{}, false
}

func detectGitDestruction(idx int, args []parsedWord) (DestructiveMatch, bool) {
	i := 0
	for i < len(args) {
		v := args[i].value
		if v == "-C" || v == "-c" || v == "--git-dir" || v == "--work-tree" {
			i += 2
			continue
		}
		if strings.HasPrefix(v, "-") {
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return DestructiveMatch{}, false
	}
	sub := args[i].value
	rest := args[i+1:]

	switch sub {
	case "push":
		for _, a := range rest {
			if a.value == "-f" || a.value == "--force" || a.value == "--force-with-lease" || strings.HasPrefix(a.value, "--force-with-lease=") || a.value == "--mirror" {
				return DestructiveMatch{Kind: KindGit, Reason: "git push force/mirror", Index: idx}, true
			}
		}
	case "reset":
		for _, a := range rest {
			if a.value == "--hard" || a.value == "--merge" {
				return DestructiveMatch{Kind: KindGit, Reason: "git reset " + a.value, Index: idx}, true
			}
		}
	case "clean":
		for _, a := range rest {
			if a.value == "--force" || (strings.HasPrefix(a.value, "-") && !strings.HasPrefix(a.value, "--") && strings.ContainsRune(a.value[1:], 'f')) {
				return DestructiveMatch{Kind: KindGit, Reason: "git clean force", Index: idx}, true
			}
		}
	case "checkout":
		afterDash := false
		for _, a := range rest {
			if a.value == "--" {
				afterDash = true
				continue
			}
			if afterDash && (a.value == "." || a.value == "./" || a.value == "*") {
				return DestructiveMatch{Kind: KindGit, Reason: "git checkout discarding working tree", Index: idx}, true
			}
			if a.value == "-f" || a.value == "--force" {
				return DestructiveMatch{Kind: KindGit, Reason: "git checkout --force", Index: idx}, true
			}
		}
	case "restore":
		for _, a := range rest {
			if a.value == "." || a.value == "./" || a.value == ":/" {
				return DestructiveMatch{Kind: KindGit, Reason: "git restore discarding working tree", Index: idx}, true
			}
		}
	case "branch":
		for _, a := range rest {
			if a.value == "-D" {
				return DestructiveMatch{Kind: KindGit, Reason: "git branch -D force delete", Index: idx}, true
			}
		}
	case "filter-branch", "filter-repo":
		return DestructiveMatch{Kind: KindGit, Reason: "git history rewrite (" + sub + ")", Index: idx}, true
	case "stash":
		if len(rest) > 0 && (rest[0].value == "clear" || rest[0].value == "drop") {
			return DestructiveMatch{Kind: KindGit, Reason: "git stash " + rest[0].value, Index: idx}, true
		}
	}
	return DestructiveMatch{}, false
}

func detectDatabaseDestruction(head string, idx int, args []parsedWord) (DestructiveMatch, bool) {
	if !sqlClients[head] {
		return DestructiveMatch{}, false
	}
	joined := make([]string, 0, len(args))
	for _, a := range args {
		joined = append(joined, a.value)
	}
	return detectDatabaseDestructionText(head, idx, strings.Join(joined, " "))
}

func detectDatabaseDestructionText(head string, idx int, full string) (DestructiveMatch, bool) {
	if !sqlClients[head] {
		return DestructiveMatch{}, false
	}
	if head == "redis-cli" {
		for _, word := range strings.Fields(full) {
			upper := strings.ToUpper(word)
			if upper == "FLUSHALL" || upper == "FLUSHDB" {
				return DestructiveMatch{Kind: KindDatabase, Reason: "redis " + upper, Index: idx}, true
			}
		}
		return DestructiveMatch{}, false
	}
	if dbDropRe.MatchString(full) {
		return DestructiveMatch{Kind: KindDatabase, Reason: "destructive SQL DROP/TRUNCATE statement", Index: idx}, true
	}
	if dbDeleteNoWh.MatchString(full) && !dbWhereRe.MatchString(full) {
		return DestructiveMatch{Kind: KindDatabase, Reason: "unbounded SQL DELETE FROM without WHERE", Index: idx}, true
	}
	return DestructiveMatch{}, false
}

// CheckChildShellMutation enforces a strict AST-based allowlist on child run_command invocations.
// Regardless of child role (read-only or writer), child shell commands fail closed on parse errors
// and cannot perform file writes, output redirections (other than /dev/null and pure fd dups),
// heredocs, here-strings, process substitutions, background execution, function declarations,
// arbitrary interpreters, dangerous env overrides, or mutating commands/flags.
func CheckChildShellMutation(command, repoRoot string, readOnly bool, allowedSurfaces []string) (string, bool) {
	return CheckChildShellMutationForRole(command, repoRoot, readOnly, allowedSurfaces, "", repoRoot)
}

// CheckChildShellMutationForRole applies the child policy with verifier scratch context.
func CheckChildShellMutationForRole(command, repoRoot string, readOnly bool, allowedSurfaces []string, role, cwd string) (string, bool) {
	if strings.TrimSpace(command) == "" {
		return "Gentle ODD child safety blocked empty shell command.", true
	}
	p := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := p.Parse(strings.NewReader(command), "")
	if err != nil {
		return fmt.Sprintf("Gentle ODD child safety blocked unparseable shell command: %v", err), true
	}
	if len(file.Stmts) == 0 {
		return "Gentle ODD child safety blocked empty shell command.", true
	}
	splitAllBraces(file)

	var blockReason string
	syntax.Walk(file, func(node syntax.Node) bool {
		if blockReason != "" || node == nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.ProcSubst:
			blockReason = "Gentle ODD child safety blocked process substitution in child run_command."
			return false
		case *syntax.BraceExp:
			blockReason = "Gentle ODD child safety blocked brace expansion in child run_command."
			return false
		case *syntax.ExtGlob:
			blockReason = "Gentle ODD child safety blocked extended globbing in child run_command."
			return false
		case *syntax.ArithmExp:
			blockReason = "Gentle ODD child safety blocked arithmetic expansion $(( ... )) in child run_command."
			return false
		case *syntax.ParamExp:
			if n.Exp != nil || n.Index != nil || n.Slice != nil {
				blockReason = "Gentle ODD child safety blocked parameter expansion modifier/index/slice in child run_command."
				return false
			}
		case *syntax.Word:
			if reason, blocked := checkChildWordSafety(n); blocked {
				blockReason = reason
				return false
			}
		case *syntax.FuncDecl:
			blockReason = "Gentle ODD child safety blocked function declaration in child run_command."
			return false
		case *syntax.CoprocClause:
			blockReason = "Gentle ODD child safety blocked coproc in child run_command."
			return false
		case *syntax.DeclClause:
			blockReason = "Gentle ODD child safety blocked shell declaration/export clause in child run_command."
			return false
		case *syntax.LetClause:
			blockReason = "Gentle ODD child safety blocked shell let clause in child run_command."
			return false
		case *syntax.ForClause:
			blockReason = "Gentle ODD child safety blocked for/select loop in child run_command."
			return false
		case *syntax.WhileClause:
			blockReason = "Gentle ODD child safety blocked while/until loop in child run_command."
			return false
		case *syntax.TestClause:
			blockReason = "Gentle ODD child safety blocked bash test clause [[ ... ]] in child run_command."
			return false
		case *syntax.ArithmCmd:
			blockReason = "Gentle ODD child safety blocked arithmetic command (( ... )) in child run_command."
			return false
		case *syntax.Stmt:
			if n.Background || n.Coprocess || n.Disown {
				blockReason = "Gentle ODD child safety blocked background/async statement in child run_command."
				return false
			}
			if n.Cmd == nil && len(n.Redirs) > 0 {
				blockReason = "Gentle ODD child safety blocked redirection without command."
				return false
			}
		case *syntax.Redirect:
			if reason, blocked := checkChildRedirect(n); blocked {
				blockReason = reason
				return false
			}
		case *syntax.CallExpr:
			if role == "gentle-ai-explore" && isCodegraphCall(n) && (len(file.Stmts) != 1 || file.Stmts[0].Negated || file.Stmts[0].Cmd != n) {
				blockReason = `Gentle ODD child safety: command "codegraph" must be invoked as a single standalone command (no pipes, chaining, or subshells).`
				return false
			}
			if reason, blocked := checkChildCallExpr(n, readOnly, role, cwd, repoRoot, allowedSurfaces); blocked {
				blockReason = reason
				return false
			}
		}
		return true
	})

	if blockReason != "" {
		return blockReason, true
	}
	return "", false
}

func checkChildWordSafety(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	hasUnquotedParen := false
	hasGlobQualPrefix := false
	hasColon := false
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsRune(p.Value, ':') {
				hasColon = true
			}
			for i := 0; i < len(p.Value); i++ {
				if p.Value[i] == '\\' && i+1 < len(p.Value) {
					i++
					continue
				}
				if p.Value[i] == '(' {
					hasUnquotedParen = true
					if i > 0 {
						prev := p.Value[i-1]
						if prev == '*' || prev == '+' || prev == '?' || prev == '@' || prev == '!' {
							hasGlobQualPrefix = true
						}
					}
				}
			}
		case *syntax.SglQuoted:
			if strings.ContainsRune(p.Value, ':') {
				hasColon = true
			}
		}
	}
	if hasGlobQualPrefix {
		return "Gentle ODD child safety blocked extended glob/zsh qualifier syntax in child run_command.", true
	}
	if hasUnquotedParen && hasColon {
		return "Gentle ODD child safety blocked unquoted glob qualifier syntax in child run_command.", true
	}
	return "", false
}

func matchesLongOptOrPrefix(arg, full, minPrefix string) bool {
	opt, _, _ := strings.Cut(arg, "=")
	return strings.HasPrefix(opt, minPrefix) && strings.HasPrefix(full, opt)
}

func checkChildRedirect(r *syntax.Redirect) (string, bool) {
	switch r.Op {
	case syntax.RdrIn:
		return "", false
	case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
		if r.Word != nil {
			pw := parseWord(r.Word)
			if !pw.hasDynamic && !pw.hasDollarQuote && !pw.hasGlob && !pw.hasTilde && pw.value == "/dev/null" {
				return "", false
			}
		}
		return fmt.Sprintf("Gentle ODD child safety blocked shell output redirection to %q (only /dev/null and fd duplications like 2>&1 are permitted).", printNode(r.Word)), true
	case syntax.DplOut, syntax.DplIn:
		if r.Word != nil {
			pw := parseWord(r.Word)
			if !pw.hasDynamic && !pw.hasDollarQuote && !pw.hasGlob && !pw.hasTilde &&
				(pw.value == "1" || pw.value == "2" || pw.value == "-") {
				return "", false
			}
		}
		return fmt.Sprintf("Gentle ODD child safety blocked non-fd-dup redirection target %q.", printNode(r.Word)), true
	case syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		return fmt.Sprintf("Gentle ODD child safety blocked heredoc/here-string %q in child run_command.", r.Op.String()), true
	default:
		return fmt.Sprintf("Gentle ODD child safety blocked shell redirection %q in child run_command.", r.Op.String()), true
	}
}

func checkChildCallExpr(call *syntax.CallExpr, readOnly bool, role, cwd, repoRoot string, allowedSurfaces []string) (string, bool) {
	if len(call.Args) == 0 {
		return "Gentle ODD child safety blocked bare variable assignment without command.", true
	}
	for _, a := range call.Assigns {
		if a.Name == nil {
			return "Gentle ODD child safety blocked complex variable assignment in child run_command.", true
		}
		if !allowedChildEnvVars[a.Name.Value] {
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted environment assignment %q.", a.Name.Value), true
		}
	}

	headWord := parseWord(call.Args[0])
	if headWord.hasDynamic || headWord.hasDollarQuote || headWord.hasGlob || headWord.hasTilde || strings.TrimSpace(headWord.value) == "" {
		return fmt.Sprintf("Gentle ODD child safety blocked dynamic or unparseable command head %q.", headWord.raw), true
	}

	head := filepath.Base(strings.ReplaceAll(headWord.value, `\`, "/"))
	if deniedChildHeads[head] {
		return fmt.Sprintf("Gentle ODD child safety blocked disallowed shell/wrapper command %q.", head), true
	}

	args := parseCallArgs(call.Args[1:])
	if pureReadOnlyChildCmds[head] {
		return "", false
	}

	switch head {
	case "rg":
		return checkChildRgCommand(args)
	case "sort":
		return checkChildSortCommand(args)
	case "find":
		return checkChildFindCommand(args)
	case "sed":
		return checkChildSedCommand(args)
	case "codesign":
		return checkChildCodesignCommand(args)
	case "git":
		return checkChildGitCommand(args, cwd, repoRoot)
	case "go":
		if reason, blocked := checkChildGoCommand(args, cwd, repoRoot); blocked {
			if role == "gentle-ai-verify" && verifierGoRunScratch(args, cwd, repoRoot) {
				return "", false
			}
			return reason, true
		}
		return "", false
	case "node":
		if reason, blocked := checkChildNodeCommand(args, cwd, cwd, repoRoot); blocked {
			if role == "gentle-ai-verify" && verifierNodeScratch(args, cwd, repoRoot) {
				return "", false
			}
			return reason, true
		}
		return "", false
	case "npm", "pnpm", "yarn", "bun":
		return checkChildPkgMgrCommand(head, args, readOnly, role, cwd, repoRoot)
	case "cargo":
		return checkChildCargoCommand(args)
	case "pytest", "jest", "vitest", "mocha", "rspec", "phpunit":
		return checkChildTestRunnerCommand(head, args)
	case "tsc":
		return checkChildTscCommand(args, cwd, cwd, repoRoot)
	case "agy":
		return checkChildAgyCommand(args)
	case "codegraph":
		if role != "gentle-ai-explore" {
			return `Gentle ODD child safety: command "codegraph" is only allowed for read-only role "gentle-ai-explore".`, true
		}
		if headWord.value != "codegraph" {
			return `Gentle ODD child safety: command "codegraph" must be invoked by bare command name (path-qualified executables are blocked).`, true
		}
		return checkChildCodegraphCommand(args, cwd, repoRoot)
	case "mkdir", "cp":
		if !canUseWriterFileCmd(readOnly, role, allowedSurfaces) {
			return fmt.Sprintf("Gentle ODD child safety blocked %q (only allowed for bounded writers with non-empty allowed surfaces).", head), true
		}
		if headWord.value != head {
			return fmt.Sprintf("Gentle ODD child safety: command %q must be invoked by bare command name (path-qualified executables are blocked).", head), true
		}
		validSurfaces, err := ValidateSurfaces(allowedSurfaces)
		if err != nil {
			return fmt.Sprintf("Gentle ODD child safety blocked %q: invalid allowed edit surfaces: %v", head, err), true
		}
		if head == "mkdir" {
			return checkChildMkdirCommand(args, cwd, repoRoot, validSurfaces)
		}
		return checkChildCpCommand(args, cwd, repoRoot, validSurfaces)
	default:
		return fmt.Sprintf("Gentle ODD child safety: command %q is not in the child run_command allowlist (use read_file/edit_file/write_file for file operations).", head), true
	}
}

func isExplicitReadOnlyRole(role string) bool {
	return role == "gentle-ai-verify" ||
		role == "gentle-ai-explore" ||
		strings.HasPrefix(role, "review-") ||
		strings.HasPrefix(role, "jd-judge-")
}

func canUseWriterFileCmd(readOnly bool, role string, allowedSurfaces []string) bool {
	if readOnly || len(allowedSurfaces) == 0 || isExplicitReadOnlyRole(role) {
		return false
	}
	return role == "gentle-ai-worker" || role == "jd-fix-agent" || role == ""
}

func resolveChildRepoPath(rawVal, cwd, repoRoot string) (string, string, bool) {
	trimRepo := strings.TrimSpace(repoRoot)
	trimCwd := strings.TrimSpace(cwd)
	if trimRepo == "" || !filepath.IsAbs(trimRepo) || trimCwd == "" || !filepath.IsAbs(trimCwd) {
		return "", "", false
	}
	if os.PathSeparator == '/' && strings.ContainsRune(rawVal, '\\') {
		return "", "", false
	}
	absRoot, err := filepath.Abs(trimRepo)
	if err != nil {
		return "", "", false
	}
	if eval, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = eval
	}
	var candidate string
	if filepath.IsAbs(rawVal) {
		candidate = filepath.Clean(rawVal)
	} else {
		if _, err := ResolveRepoRelative(absRoot, trimCwd); err != nil {
			return "", "", false
		}
		resolvedCwd, err := resolveDeepestSymlink(trimCwd)
		if err != nil {
			return "", "", false
		}
		candidate = filepath.Join(resolvedCwd, filepath.FromSlash(rawVal))
	}
	rel, err := ResolveRepoRelative(absRoot, candidate)
	if err != nil {
		return "", "", false
	}
	return filepath.Join(absRoot, filepath.FromSlash(rel)), rel, true
}

func isSurfaceDirAncestor(pParts, rParts []string) bool {
	if len(rParts) == 0 {
		return len(pParts) > 0
	}
	if len(pParts) == 0 {
		return false
	}
	if pParts[0] == "**" {
		if isSurfaceDirAncestor(pParts[1:], rParts) {
			return true
		}
		return isSurfaceDirAncestor(pParts, rParts[1:])
	}
	if !matchSegment(pParts[0], rParts[0]) {
		return false
	}
	return isSurfaceDirAncestor(pParts[1:], rParts[1:])
}

func isDirAllowedForMkdir(repoRoot, absDir, relDir string, allowedSurfaces []string) bool {
	normRel := path.Clean(strings.TrimPrefix(strings.ReplaceAll(relDir, `\`, "/"), "./"))
	if normRel == "" || normRel == "." || normRel == ".." || strings.HasPrefix(normRel, "../") {
		return false
	}
	if allowed, _, err := IsPathAllowed(repoRoot, absDir, allowedSurfaces); err == nil && allowed {
		return true
	}
	if allowed, _, err := IsPathAllowed(repoRoot, filepath.Join(absDir, "__probe__"), allowedSurfaces); err == nil && allowed {
		return true
	}
	rParts := strings.Split(normRel, "/")
	for _, s := range allowedSurfaces {
		sClean := strings.TrimSuffix(strings.TrimPrefix(strings.ReplaceAll(s, `\`, "/"), "./"), "/")
		if sClean == "" || sClean == "." {
			continue
		}
		if isSurfaceDirAncestor(strings.Split(sClean, "/"), rParts) {
			return true
		}
	}
	return false
}

func checkChildMkdirCommand(args []parsedWord, cwd, repoRoot string, allowedSurfaces []string) (string, bool) {
	if len(args) == 0 {
		return "Gentle ODD child safety blocked bare mkdir invocation.", true
	}
	var targets []parsedWord
	afterDash := false
	for _, a := range args {
		if a.hasDynamic || a.hasDollarQuote || a.hasGlob || a.hasTilde || a.hasBrace || strings.ContainsAny(a.raw, "{}") {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic or expandable mkdir argument %q.", a.raw), true
		}
		if !afterDash && a.value == "--" {
			afterDash = true
			continue
		}
		if !afterDash && strings.HasPrefix(a.value, "-") {
			if a.value == "-p" || a.value == "--parents" {
				continue
			}
			return fmt.Sprintf("Gentle ODD child safety blocked mkdir flag %q (only -p, --parents, and -- are permitted).", a.value), true
		}
		if !hasSafeLiteralChildPathSyntax(a, a.value) {
			return fmt.Sprintf("Gentle ODD child safety blocked unsafe mkdir path %q.", a.raw), true
		}
		targets = append(targets, a)
	}
	if len(targets) == 0 {
		return "Gentle ODD child safety requires at least one target directory for mkdir.", true
	}
	for _, t := range targets {
		absDir, relDir, ok := resolveChildRepoPath(t.value, cwd, repoRoot)
		if !ok || relDir == "." || relDir == "" {
			return fmt.Sprintf("Gentle ODD child safety blocked mkdir target outside repository root or invalid: %q.", t.raw), true
		}
		if !isDirAllowedForMkdir(repoRoot, absDir, relDir, allowedSurfaces) {
			return fmt.Sprintf("Gentle ODD child safety blocked mkdir target %q outside allowed edit surfaces.", relDir), true
		}
	}
	return "", false
}

func isUnderAntigravityCLI(resolvedPath string) bool {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return false
	}
	agyBase := filepath.Join(home, ".gemini", "antigravity-cli")
	if r, rerr := resolveDeepestSymlink(agyBase); rerr == nil {
		agyBase = r
	} else {
		agyBase = filepath.Clean(agyBase)
	}
	if r, rerr := resolveDeepestSymlink(resolvedPath); rerr == nil {
		resolvedPath = r
	} else {
		resolvedPath = filepath.Clean(resolvedPath)
	}
	return resolvedPath == agyBase || strictDescendant(agyBase, resolvedPath)
}

func isBrainScratchDescendant(resolvedPath string) bool {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return false
	}
	brainBase := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	if r, rerr := resolveDeepestSymlink(brainBase); rerr == nil {
		brainBase = r
	} else {
		brainBase = filepath.Clean(brainBase)
	}
	if r, rerr := resolveDeepestSymlink(resolvedPath); rerr == nil {
		resolvedPath = r
	} else {
		resolvedPath = filepath.Clean(resolvedPath)
	}
	if !strictDescendant(brainBase, resolvedPath) {
		return false
	}
	rel, err := filepath.Rel(brainBase, resolvedPath)
	if err != nil {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 3 {
		return false
	}
	convID := parts[0]
	if convID == "" || convID == "." || convID == ".." {
		return false
	}
	return parts[1] == "scratch" || parts[1] == ".user_uploaded"
}

func isAllowedCpSource(srcWord parsedWord, cwd, repoRoot string) (string, bool) {
	rawSrc := srcWord.value
	if !hasSafeLiteralChildPathSyntax(srcWord, rawSrc) {
		return "", false
	}
	if IsSensitivePath(rawSrc) {
		return "", false
	}
	var candidate string
	if filepath.IsAbs(rawSrc) {
		candidate = filepath.Clean(rawSrc)
	} else {
		trimCwd := strings.TrimSpace(cwd)
		if trimCwd == "" || !filepath.IsAbs(trimCwd) {
			return "", false
		}
		resolvedCwd, err := resolveDeepestSymlink(trimCwd)
		if err != nil {
			return "", false
		}
		candidate = filepath.Join(resolvedCwd, filepath.FromSlash(rawSrc))
	}
	if IsSensitivePath(candidate) {
		return "", false
	}
	if info, err := os.Lstat(candidate); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", false
		}
	} else if !os.IsNotExist(err) {
		return "", false
	}
	resolvedSrc, err := resolveDeepestSymlink(candidate)
	if err != nil {
		return "", false
	}
	if IsSensitivePath(resolvedSrc) {
		return "", false
	}
	if isUnderAntigravityCLI(resolvedSrc) {
		return resolvedSrc, isBrainScratchDescendant(resolvedSrc)
	}
	if strings.TrimSpace(repoRoot) != "" && filepath.IsAbs(repoRoot) {
		if rel, err := ResolveRepoRelative(repoRoot, resolvedSrc); err == nil && rel != "." && rel != "" {
			return resolvedSrc, true
		}
	}
	if tempDescendant(resolvedSrc) {
		return resolvedSrc, true
	}
	return "", false
}

func checkChildCpCommand(args []parsedWord, cwd, repoRoot string, allowedSurfaces []string) (string, bool) {
	if len(args) == 0 {
		return "Gentle ODD child safety blocked bare cp invocation.", true
	}
	var pos []parsedWord
	afterDash := false
	for _, a := range args {
		if a.hasDynamic || a.hasDollarQuote || a.hasGlob || a.hasTilde || a.hasBrace || strings.ContainsAny(a.raw, "{}") {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic or expandable cp argument %q.", a.raw), true
		}
		if !afterDash && a.value == "--" {
			afterDash = true
			continue
		}
		if !afterDash && strings.HasPrefix(a.value, "-") {
			return fmt.Sprintf("Gentle ODD child safety blocked cp flag %q (only -- is permitted).", a.value), true
		}
		if !hasSafeLiteralChildPathSyntax(a, a.value) {
			return fmt.Sprintf("Gentle ODD child safety blocked unsafe cp path %q.", a.raw), true
		}
		pos = append(pos, a)
	}
	if len(pos) < 2 {
		return "Gentle ODD child safety requires at least one source and one destination for cp.", true
	}

	sources := pos[:len(pos)-1]
	destWord := pos[len(pos)-1]

	absDest, relDest, ok := resolveChildRepoPath(destWord.value, cwd, repoRoot)
	if !ok {
		return fmt.Sprintf("Gentle ODD child safety blocked cp destination outside repository root: %q.", destWord.raw), true
	}

	destTrailingSlash := strings.HasSuffix(destWord.value, "/")
	destStat, destStatErr := os.Stat(absDest)
	destExistsDir := destStatErr == nil && destStat.IsDir()
	destExistsNonDir := destStatErr == nil && !destStat.IsDir()
	destIsDir := len(sources) > 1 || destTrailingSlash || destExistsDir

	if destIsDir && destExistsNonDir {
		return fmt.Sprintf("Gentle ODD child safety blocked cp directory destination pointing to existing non-directory: %q.", destWord.raw), true
	}

	for _, src := range sources {
		if _, srcOK := isAllowedCpSource(src, cwd, repoRoot); !srcOK {
			return fmt.Sprintf("Gentle ODD child safety blocked cp source %q (must be a non-sensitive regular file inside repo, temp, or brain scratch).", src.raw), true
		}
		if destIsDir {
			base := filepath.Base(src.value)
			if base == "" || base == "." || base == ".." || base == "/" || base == string(filepath.Separator) {
				return fmt.Sprintf("Gentle ODD child safety blocked cp source with invalid basename: %q.", src.raw), true
			}
			targetPath := filepath.Join(absDest, base)
			if allowed, _, err := IsPathAllowed(repoRoot, targetPath, allowedSurfaces); err != nil || !allowed {
				return fmt.Sprintf("Gentle ODD child safety blocked cp destination %q outside allowed edit surfaces.", path.Join(relDest, base)), true
			}
		}
	}

	if !destIsDir {
		if relDest == "." || relDest == "" {
			return fmt.Sprintf("Gentle ODD child safety blocked cp destination %q (repository root).", destWord.raw), true
		}
		if allowed, _, err := IsPathAllowed(repoRoot, absDest, allowedSurfaces); err != nil || !allowed {
			return fmt.Sprintf("Gentle ODD child safety blocked cp destination %q outside allowed edit surfaces.", relDest), true
		}
	}
	return "", false
}

func isCodegraphCall(call *syntax.CallExpr) bool {
	if call == nil || len(call.Args) == 0 {
		return false
	}
	headWord := parseWord(call.Args[0])
	if headWord.value == "" {
		return false
	}
	return filepath.Base(strings.ReplaceAll(headWord.value, `\`, "/")) == "codegraph"
}

func isPositiveDecimalInt(w parsedWord, val string) bool {
	if w.hasDynamic || w.hasDollarQuote || w.hasGlob || w.hasTilde || w.hasBrace || val == "" {
		return false
	}
	for i := 0; i < len(val); i++ {
		if val[i] < '0' || val[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(val)
	return err == nil && n > 0
}

func isCodegraphPathInRepo(pathWord parsedWord, rawVal, cwd, repoRoot string) bool {
	if !hasSafeLiteralChildPathSyntax(pathWord, rawVal) {
		return false
	}
	trimRepo := strings.TrimSpace(repoRoot)
	trimCwd := strings.TrimSpace(cwd)
	if trimRepo == "" || !filepath.IsAbs(trimRepo) || trimCwd == "" || !filepath.IsAbs(trimCwd) {
		return false
	}
	if filepath.IsAbs(rawVal) {
		_, err := ResolveRepoRelative(trimRepo, rawVal)
		return err == nil
	}
	if _, err := ResolveRepoRelative(trimRepo, trimCwd); err != nil {
		return false
	}
	resolvedCwd, err := resolveDeepestSymlink(trimCwd)
	if err != nil {
		return false
	}
	_, err = ResolveRepoRelative(trimRepo, filepath.Join(resolvedCwd, filepath.FromSlash(rawVal)))
	return err == nil
}

func checkChildCodegraphCommand(args []parsedWord, cwd, repoRoot string) (string, bool) {
	if len(args) == 0 {
		return `Gentle ODD child safety: only read-only "codegraph explore" is allowed.`, true
	}
	sub := args[0]
	if sub.hasDynamic || sub.hasDollarQuote || sub.hasGlob || sub.hasTilde || sub.value != "explore" {
		return fmt.Sprintf(`Gentle ODD child safety: disallowed codegraph subcommand %q (only read-only "codegraph explore" is allowed).`, sub.raw), true
	}
	rest := args[1:]
	for _, a := range rest {
		if a.hasDynamic || a.hasDollarQuote || a.hasGlob || a.hasTilde || a.hasBrace {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic or expandable codegraph argument %q.", a.raw), true
		}
	}

	sawHelp := false
	hasQuery := false
	sawPath := false
	afterDash := false
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		v := a.value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if afterDash || !strings.HasPrefix(v, "-") || v == "-" {
			if strings.TrimSpace(v) != "" {
				hasQuery = true
			}
			continue
		}
		switch {
		case v == "--color" || v == "--no-color":
			continue
		case v == "-h" || v == "--help":
			sawHelp = true
			continue
		case v == "--max-files":
			if i+1 >= len(rest) {
				return "Gentle ODD child safety blocked incomplete codegraph --max-files flag.", true
			}
			if !isPositiveDecimalInt(rest[i+1], rest[i+1].value) {
				return fmt.Sprintf("Gentle ODD child safety blocked invalid codegraph --max-files value %q (expected positive integer).", rest[i+1].raw), true
			}
			i++
			continue
		case strings.HasPrefix(v, "--max-files="):
			val := strings.TrimPrefix(v, "--max-files=")
			if !isPositiveDecimalInt(a, val) {
				return fmt.Sprintf("Gentle ODD child safety blocked invalid codegraph --max-files value %q (expected positive integer).", val), true
			}
			continue
		case v == "-p" || v == "--path":
			if i+1 >= len(rest) {
				return fmt.Sprintf("Gentle ODD child safety blocked incomplete codegraph %s flag.", v), true
			}
			if !isCodegraphPathInRepo(rest[i+1], rest[i+1].value, cwd, repoRoot) {
				return fmt.Sprintf("Gentle ODD child safety blocked invalid or outside-repo codegraph %s path %q.", v, rest[i+1].raw), true
			}
			sawPath = true
			i++
			continue
		case strings.HasPrefix(v, "--path="):
			val := strings.TrimPrefix(v, "--path=")
			if !isCodegraphPathInRepo(a, val, cwd, repoRoot) {
				return fmt.Sprintf("Gentle ODD child safety blocked invalid or outside-repo codegraph --path value %q.", val), true
			}
			sawPath = true
			continue
		default:
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted codegraph explore flag %q.", v), true
		}
	}
	if !sawHelp && !hasQuery {
		return "Gentle ODD child safety requires at least one non-empty query argument for codegraph explore (or --help).", true
	}
	if !sawPath && !isCodegraphPathInRepo(parsedWord{value: "."}, ".", cwd, repoRoot) {
		return fmt.Sprintf("Gentle ODD child safety blocked codegraph explore outside repoRoot %q (cwd=%q).", repoRoot, cwd), true
	}
	return "", false
}

func checkChildRgCommand(args []parsedWord) (string, bool) {
	allowedLongBool := map[string]bool{
		"--line-number":        true,
		"--ignore-case":        true,
		"--files":              true,
		"--files-with-matches": true,
		"--count":              true,
		"--smart-case":         true,
		"--fixed-strings":      true,
		"--word-regexp":        true,
		"--invert-match":       true,
		"--no-heading":         true,
		"--with-filename":      true,
		"--no-filename":        true,
		"--hidden":             true,
		"--no-ignore":          true,
		"--quiet":              true,
		"--json":               true,
	}
	allowedLongVal := map[string]bool{
		"--regexp":         true,
		"--glob":           true,
		"--type":           true,
		"--type-not":       true,
		"--after-context":  true,
		"--before-context": true,
		"--context":        true,
		"--color":          true,
	}
	allowedShortBool := map[byte]bool{
		'n': true, 'i': true, 'l': true, 'c': true, 'S': true, 'F': true,
		'w': true, 'v': true, 'H': true, 'I': true, 'L': true, 'q': true,
		's': true, 'u': true,
	}
	allowedShortVal := map[byte]bool{
		'e': true, 'g': true, 't': true, 'T': true, 'A': true, 'B': true, 'C': true,
	}

	afterDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		v := a.value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if !afterDash && (a.hasDynamic || a.hasDollarQuote) {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic argument %q before -- in rg.", a.raw), true
		}
		if afterDash || !strings.HasPrefix(v, "-") || v == "-" {
			continue
		}
		if strings.HasPrefix(v, "--") {
			opt, _, hasEq := strings.Cut(v, "=")
			if allowedLongBool[opt] {
				if hasEq {
					return fmt.Sprintf("Gentle ODD child safety blocked unexpected value on rg flag %q.", v), true
				}
				continue
			}
			if allowedLongVal[opt] {
				if !hasEq {
					if i+1 >= len(args) {
						return fmt.Sprintf("Gentle ODD child safety blocked incomplete rg flag %q.", v), true
					}
					if args[i+1].hasDynamic || args[i+1].hasDollarQuote {
						return fmt.Sprintf("Gentle ODD child safety blocked dynamic value for rg flag %q.", v), true
					}
					i++
				}
				continue
			}
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted rg flag %q.", v), true
		}
		flags := v[1:]
		for j := 0; j < len(flags); j++ {
			ch := flags[j]
			if allowedShortBool[ch] {
				continue
			}
			if allowedShortVal[ch] {
				if j+1 < len(flags) {
					break
				}
				if i+1 >= len(args) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete rg flag %q.", v), true
				}
				if args[i+1].hasDynamic || args[i+1].hasDollarQuote {
					return fmt.Sprintf("Gentle ODD child safety blocked dynamic value for rg flag %q.", v), true
				}
				i++
				break
			}
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted rg flag %q.", v), true
		}
	}
	return "", false
}

func checkChildSortCommand(args []parsedWord) (string, bool) {
	allowedLongBool := map[string]bool{
		"--unique":             true,
		"--reverse":            true,
		"--numeric-sort":       true,
		"--human-numeric-sort": true,
		"--version-sort":       true,
		"--ignore-case":        true,
		"--check":              true,
	}
	allowedShortBool := map[byte]bool{
		'u': true, 'r': true, 'n': true, 'h': true, 'V': true,
		'f': true, 'i': true, 'b': true, 'd': true, 'c': true, 'C': true,
	}
	allowedShortVal := map[byte]bool{
		'k': true, 't': true,
	}

	afterDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		v := a.value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if !afterDash && (a.hasDynamic || a.hasDollarQuote) {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic argument %q before -- in sort.", a.raw), true
		}
		if afterDash || !strings.HasPrefix(v, "-") || v == "-" {
			continue
		}
		if strings.HasPrefix(v, "--") {
			if allowedLongBool[v] {
				continue
			}
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted sort flag %q.", v), true
		}
		flags := v[1:]
		for j := 0; j < len(flags); j++ {
			ch := flags[j]
			if allowedShortBool[ch] {
				continue
			}
			if allowedShortVal[ch] {
				if j+1 < len(flags) {
					break
				}
				if i+1 >= len(args) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete sort flag %q.", v), true
				}
				if args[i+1].hasDynamic || args[i+1].hasDollarQuote {
					return fmt.Sprintf("Gentle ODD child safety blocked dynamic value for sort flag %q.", v), true
				}
				i++
				break
			}
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted sort flag %q.", v), true
		}
	}
	return "", false
}

func checkChildFindCommand(args []parsedWord) (string, bool) {
	allowedBool := map[string]bool{
		"-L": true, "-H": true, "-P": true,
		"-not": true, "-and": true, "-or": true, "-a": true, "-o": true,
		"-print": true, "-print0": true, "-prune": true, "-empty": true,
	}
	allowedVal := map[string]bool{
		"-name": true, "-iname": true, "-path": true, "-ipath": true,
		"-type": true, "-maxdepth": true, "-mindepth": true,
		"-size": true, "-mtime": true, "-newer": true,
		"-regex": true, "-iregex": true,
	}

	for i := 0; i < len(args); i++ {
		a := args[i]
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic find argument %q.", a.raw), true
		}
		v := a.value
		if !strings.HasPrefix(v, "-") {
			continue
		}
		if allowedBool[v] {
			continue
		}
		if allowedVal[v] {
			if i+1 >= len(args) {
				return fmt.Sprintf("Gentle ODD child safety blocked incomplete find primary %q.", v), true
			}
			if args[i+1].hasDynamic || args[i+1].hasDollarQuote {
				return fmt.Sprintf("Gentle ODD child safety blocked dynamic find argument %q.", args[i+1].raw), true
			}
			i++
			continue
		}
		return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted find flag/primary %q.", v), true
	}
	return "", false
}

func checkChildCodesignCommand(args []parsedWord) (string, bool) {
	allowedLong := map[string]bool{
		"--verify":  true,
		"--display": true,
		"--verbose": true,
		"--deep":    true,
		"--strict":  true,
	}

	hasReadOnlyAction := false
	afterDash := false
	for _, a := range args {
		v := a.value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if !afterDash && (a.hasDynamic || a.hasDollarQuote) {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic codesign argument %q.", a.raw), true
		}
		if afterDash || !strings.HasPrefix(v, "-") || v == "-" {
			continue
		}
		if strings.HasPrefix(v, "--") {
			if !allowedLong[v] {
				return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted codesign flag %q.", v), true
			}
			if v == "--verify" || v == "--display" {
				hasReadOnlyAction = true
			}
			continue
		}
		for _, ch := range v[1:] {
			switch ch {
			case 'v', 'd':
				hasReadOnlyAction = true
			default:
				return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted codesign flag %q.", v), true
			}
		}
	}
	if !hasReadOnlyAction {
		return "Gentle ODD child safety requires codesign --verify/-v or --display/-d.", true
	}
	return "", false
}

func checkChildSedCommand(args []parsedWord) (string, bool) {
	hasScriptFlag := false
	var scripts []parsedWord
	var pos []parsedWord
	seenDoubleDash := false
	stopFlags := false

	for i := 0; i < len(args); i++ {
		a := args[i]
		v := a.value
		if !seenDoubleDash && v == "--" {
			seenDoubleDash = true
			stopFlags = true
			continue
		}
		if !seenDoubleDash && (a.hasDynamic || a.hasDollarQuote) {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic sed argument %q.", a.raw), true
		}
		if stopFlags && !seenDoubleDash && strings.HasPrefix(v, "-") && len(v) > 1 {
			return fmt.Sprintf("Gentle ODD child safety blocked sed flag %q after positional argument.", v), true
		}
		if !stopFlags && strings.HasPrefix(v, "-") && len(v) > 1 {
			if strings.HasPrefix(v, "--") {
				return fmt.Sprintf("Gentle ODD child safety blocked long sed flag %q.", v), true
			}
			flags := v[1:]
			for k := 0; k < len(flags); k++ {
				ch := flags[k]
				switch ch {
				case 'n', 'E', 'r':
				case 'e':
					hasScriptFlag = true
					rest := flags[k+1:]
					if rest != "" {
						scripts = append(scripts, parsedWord{value: rest, raw: a.raw, hasDynamic: a.hasDynamic, hasDollarQuote: a.hasDollarQuote})
					} else if i+1 < len(args) {
						scripts = append(scripts, args[i+1])
						i++
					} else {
						return "Gentle ODD child safety blocked incomplete sed -e invocation.", true
					}
					k = len(flags)
				default:
					return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted sed flag %q.", v), true
				}
			}
			continue
		}
		stopFlags = true
		pos = append(pos, a)
	}

	if !hasScriptFlag {
		if len(pos) == 0 {
			return "Gentle ODD child safety blocked sed without script expression.", true
		}
		scripts = append(scripts, pos[0])
	}

	for _, sc := range scripts {
		if sc.hasDynamic || sc.hasDollarQuote {
			return "Gentle ODD child safety blocked sed with dynamic script expansion.", true
		}
		if sedScriptHasWriteOrExec(sc.value) {
			return "Gentle ODD child safety blocked sed write/execute script command (w/W/e).", true
		}
	}
	return "", false
}

// sedScriptHasWriteOrExec scans sed expressions for w/W (file write) or e (command exec)
// commands or s///w / s///e flags, while ignoring literal characters inside regexes and replacements.
func sedScriptHasWriteOrExec(script string) bool {
	n := len(script)
	i := 0
	for i < n {
		for i < n {
			c := script[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == '{' || c == '}' || c == ',' || c == '!' || c == '$' || (c >= '0' && c <= '9') {
				i++
				continue
			}
			if c == '/' || (c == '\\' && i+1 < n) {
				var delim byte
				if c == '/' {
					delim = '/'
					i++
				} else {
					delim = script[i+1]
					i += 2
				}
				if !skipSedDelimited(&i, script, delim, true) {
					return true
				}
				continue
			}
			break
		}
		if i >= n {
			break
		}
		cmd := script[i]
		i++
		switch cmd {
		case '#':
			for i < n && script[i] != '\n' {
				i++
			}
		case 'w', 'W', 'e':
			return true
		case 's', 'y':
			if i >= n {
				return true
			}
			delim := script[i]
			i++
			if !skipSedDelimited(&i, script, delim, cmd == 's') {
				return true
			}
			if !skipSedDelimited(&i, script, delim, false) {
				return true
			}
			if cmd == 's' {
				for i < n && script[i] != ';' && script[i] != '\n' && script[i] != '}' {
					fl := script[i]
					if fl == 'w' || fl == 'W' || fl == 'e' {
						return true
					}
					i++
				}
			}
		case 'a', 'i', 'c':
			for i < n {
				if script[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if script[i] == '\n' {
					i++
					break
				}
				i++
			}
		case ':', 'b', 't', 'T', 'r', 'R':
			for i < n && script[i] != ';' && script[i] != '\n' && script[i] != '}' {
				i++
			}
		}
	}
	return false
}

func skipSedDelimited(pos *int, s string, delim byte, allowCharClass bool) bool {
	n := len(s)
	inClass := false
	for *pos < n {
		c := s[*pos]
		if !inClass && c == '\\' && *pos+1 < n {
			*pos += 2
			continue
		}
		if allowCharClass {
			if c == '[' && !inClass {
				inClass = true
				*pos++
				if *pos < n && s[*pos] == '^' {
					*pos++
				}
				if *pos < n && s[*pos] == ']' {
					*pos++
				}
				continue
			}
			if inClass && c == '[' && *pos+1 < n && (s[*pos+1] == ':' || s[*pos+1] == '=' || s[*pos+1] == '.') {
				kind := s[*pos+1]
				closeIdx := *pos + 2
				closed := false
				for closeIdx+1 < n {
					if s[closeIdx] == kind && s[closeIdx+1] == ']' {
						*pos = closeIdx + 2
						closed = true
						break
					}
					closeIdx++
				}
				if !closed {
					return false
				}
				continue
			}
			if c == ']' && inClass {
				inClass = false
				*pos++
				continue
			}
		}
		if !inClass && c == delim {
			*pos++
			return true
		}
		*pos++
	}
	return false
}

func checkChildGitCommand(args []parsedWord, cwd, repoRoot string) (string, bool) {
	i := 0
	effectiveDir := strings.TrimSpace(cwd)
	for i < len(args) {
		a := args[i]
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic global git argument %q.", a.raw), true
		}
		v := a.value
		if v == "-C" || (strings.HasPrefix(v, "-C") && len(v) > 2) {
			var dirVal string
			var dirWord parsedWord
			if v == "-C" {
				if i+1 >= len(args) || args[i+1].hasDynamic || args[i+1].hasDollarQuote {
					return "Gentle ODD child safety blocked ambiguous git -C flag.", true
				}
				dirVal = args[i+1].value
				dirWord = args[i+1]
				i += 2
			} else {
				dirVal = v[2:]
				dirWord = a
				i++
			}
			if !hasSafeLiteralChildPathSyntax(dirWord, dirVal) || !isContainedChildPath(effectiveDir, dirVal, cwd, repoRoot, true) {
				return fmt.Sprintf("Gentle ODD child safety blocked unsafe or escaping git -C directory %q.", dirVal), true
			}
			nextDir, ok := advanceContainedDir(effectiveDir, dirVal)
			if !ok {
				return fmt.Sprintf("Gentle ODD child safety blocked unsafe or escaping git -C directory %q.", dirVal), true
			}
			effectiveDir = nextDir
			continue
		}
		if v == "--no-pager" || v == "-P" || v == "--literal-pathspecs" || v == "--no-optional-locks" || v == "--version" || v == "-v" || v == "--help" || v == "-h" {
			i++
			continue
		}
		if strings.HasPrefix(v, "-") {
			return fmt.Sprintf("Gentle ODD child safety blocked global git flag %q.", v), true
		}
		break
	}
	if i >= len(args) {
		if len(args) > 0 && (args[len(args)-1].value == "--version" || args[len(args)-1].value == "-v" || args[len(args)-1].value == "--help" || args[len(args)-1].value == "-h") {
			return "", false
		}
		return "Gentle ODD child safety blocked git without read-only subcommand.", true
	}
	sub := args[i].value
	rest := args[i+1:]

	afterDash := false
	for _, a := range rest {
		v := a.value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if afterDash {
			continue
		}
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic git flag/argument %q.", a.raw), true
		}
		if v == "--ext-diff" || v == "--textconv" || matchesLongOptOrPrefix(v, "--output", "--o") ||
			v == "--upload-pack" || strings.HasPrefix(v, "--upload-pack=") ||
			v == "--receive-pack" || strings.HasPrefix(v, "--receive-pack=") ||
			v == "--exec" || strings.HasPrefix(v, "--exec=") ||
			v == "--exec-path" || strings.HasPrefix(v, "--exec-path=") ||
			v == "--git-dir" || strings.HasPrefix(v, "--git-dir=") ||
			v == "--work-tree" || strings.HasPrefix(v, "--work-tree=") ||
			v == "--config-env" || strings.HasPrefix(v, "--config-env=") ||
			(strings.HasPrefix(v, "-c") && len(v) > 2) {
			return fmt.Sprintf("Gentle ODD child safety blocked git flag %q.", v), true
		}
	}

	if gitSafeReadOnlySubcommands[sub] {
		if sub == "grep" {
			return checkChildGitGrepCommand(rest)
		}
		return "", false
	}

	switch sub {
	case "symbolic-ref":
		var pos []parsedWord
		dash := false
		for _, a := range rest {
			v := a.value
			if !dash && v == "--" {
				dash = true
				continue
			}
			if !dash && strings.HasPrefix(v, "-") && v != "-" {
				switch v {
				case "-q", "--quiet", "--short":
				default:
					return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted git symbolic-ref flag %q.", v), true
				}
				continue
			}
			pos = append(pos, a)
		}
		if len(pos) > 1 {
			return "Gentle ODD child safety blocked mutating git symbolic-ref write.", true
		}
		return "", false

	case "branch":
		hasList := false
		dash := false
		for _, a := range rest {
			v := a.value
			if !dash && v == "--" {
				dash = true
				continue
			}
			if !dash && strings.HasPrefix(v, "-") {
				switch v {
				case "-l", "--list":
					hasList = true
				case "-a", "--all", "-r", "--remotes", "--show-current", "-v", "-vv", "--verbose", "--no-color", "--color":
				default:
					return fmt.Sprintf("Gentle ODD child safety blocked disallowed git branch flag %q.", v), true
				}
				continue
			}
			if !hasList {
				return "Gentle ODD child safety blocked git branch positional creation/modification.", true
			}
		}
		return "", false

	case "tag":
		if len(rest) == 0 {
			return "", false
		}
		hasList := false
		dash := false
		for _, a := range rest {
			v := a.value
			if !dash && v == "--" {
				dash = true
				continue
			}
			if !dash && strings.HasPrefix(v, "-") {
				if v == "-l" || v == "--list" {
					hasList = true
					continue
				}
				return fmt.Sprintf("Gentle ODD child safety blocked disallowed git tag flag %q.", v), true
			}
			if !hasList {
				return "Gentle ODD child safety blocked git tag positional creation.", true
			}
		}
		if !hasList {
			return "Gentle ODD child safety requires git tag -l/--list for arguments.", true
		}
		return "", false

	case "remote":
		if len(rest) == 0 {
			return "", false
		}
		if len(rest) == 1 && (rest[0].value == "-v" || rest[0].value == "--verbose") {
			return "", false
		}
		if len(rest) == 2 && (rest[0].value == "show" || rest[0].value == "get-url") && !strings.HasPrefix(rest[1].value, "-") {
			return "", false
		}
		return fmt.Sprintf("Gentle ODD child safety blocked mutating git remote %q.", rest[0].value), true

	case "stash":
		if len(rest) > 0 && (rest[0].value == "list" || rest[0].value == "show") {
			return "", false
		}
		return "Gentle ODD child safety blocked mutating git stash command (only list/show allowed).", true

	case "config":
		return checkChildGitConfigCommand(rest)

	default:
		return fmt.Sprintf("Gentle ODD child safety blocked disallowed git subcommand %q.", "git "+sub), true
	}
}

func checkChildGitGrepCommand(rest []parsedWord) (string, bool) {
	allowedLongBool := map[string]bool{
		"--line-number":         true,
		"--ignore-case":         true,
		"--files-with-matches":  true,
		"--files-without-match": true,
		"--count":               true,
		"--word-regexp":         true,
		"--invert-match":        true,
		"--fixed-strings":       true,
		"--extended-regexp":     true,
		"--perl-regexp":         true,
		"--no-index":            true,
		"--untracked":           true,
		"--cached":              true,
		"--color":               true,
		"--no-color":            true,
		"--heading":             true,
		"--break":               true,
		"--show-function":       true,
		"--name-only":           true,
		"--full-name":           true,
		"--quiet":               true,
		"--only-matching":       true,
	}
	allowedShortBool := map[byte]bool{
		'n': true, 'i': true, 'l': true, 'c': true, 'w': true, 'v': true,
		'E': true, 'F': true, 'P': true, 'I': true, 'h': true, 'H': true,
		'q': true, 's': true, 'L': true, 'o': true, 'z': true,
	}
	isDigits := func(s string) bool {
		if s == "" {
			return false
		}
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return true
	}

	afterDash := false
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		v := a.value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if !afterDash && (a.hasDynamic || a.hasDollarQuote) {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic git grep argument %q.", a.raw), true
		}
		if afterDash || !strings.HasPrefix(v, "-") || v == "-" {
			continue
		}
		if strings.HasPrefix(v, "--") {
			if allowedLongBool[v] {
				continue
			}
			if v == "--color=always" || v == "--color=never" || v == "--color=auto" {
				continue
			}
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted git grep flag %q.", v), true
		}
		flags := v[1:]
		for j := 0; j < len(flags); j++ {
			ch := flags[j]
			if allowedShortBool[ch] {
				continue
			}
			if ch == 'e' {
				if j+1 < len(flags) {
					break
				}
				if i+1 >= len(rest) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete git grep flag %q.", v), true
				}
				if rest[i+1].hasDynamic || rest[i+1].hasDollarQuote {
					return fmt.Sprintf("Gentle ODD child safety blocked dynamic value for git grep flag %q.", v), true
				}
				i++
				break
			}
			if ch == 'A' || ch == 'B' || ch == 'C' {
				if j+1 < len(flags) {
					if !isDigits(flags[j+1:]) {
						return fmt.Sprintf("Gentle ODD child safety blocked non-numeric git grep context flag %q.", v), true
					}
					break
				}
				if i+1 >= len(rest) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete git grep flag %q.", v), true
				}
				if rest[i+1].hasDynamic || rest[i+1].hasDollarQuote || !isDigits(rest[i+1].value) {
					return fmt.Sprintf("Gentle ODD child safety blocked invalid value for git grep flag %q.", v), true
				}
				i++
				break
			}
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted git grep flag %q.", v), true
		}
	}
	return "", false
}

func checkChildGitConfigCommand(rest []parsedWord) (string, bool) {
	readMode := ""
	afterDash := false
	posCount := 0
	for j := 0; j < len(rest); j++ {
		v := rest[j].value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if afterDash || !strings.HasPrefix(v, "-") || v == "-" {
			posCount++
			continue
		}
		switch v {
		case "--get", "--get-all":
			if readMode != "" && readMode != "get" {
				return fmt.Sprintf("Gentle ODD child safety blocked conflicting git config flag %q.", v), true
			}
			readMode = "get"
		case "--list", "-l":
			if readMode != "" && readMode != "list" {
				return fmt.Sprintf("Gentle ODD child safety blocked conflicting git config flag %q.", v), true
			}
			readMode = "list"
		default:
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted git config flag %q.", v), true
		}
	}
	if readMode == "" {
		return "Gentle ODD child safety requires git config --get, --get-all, --list, or -l before --.", true
	}
	if readMode == "list" && posCount > 0 {
		return "Gentle ODD child safety blocked positional arguments with git config --list.", true
	}
	if readMode == "get" && (posCount == 0 || posCount > 2) {
		return "Gentle ODD child safety blocked git config --get with invalid positional argument count.", true
	}
	return "", false
}

func normalizeGoFlag(arg string) (name, val string, hasVal, isFlag, malformed bool) {
	if !strings.HasPrefix(arg, "-") || len(arg) <= 1 || arg == "--" {
		return "", "", false, false, false
	}
	s := arg[1:]
	if strings.HasPrefix(s, "-") {
		s = s[1:]
	}
	if strings.HasPrefix(s, "-") || s == "" {
		return "", "", false, true, true
	}
	name, val, hasVal = strings.Cut(s, "=")
	return name, val, hasVal, true, false
}

func checkChildGoCommand(args []parsedWord, cwd, repoRoot string) (string, bool) {
	i := 0
	seenDirFlag := false
	for i < len(args) {
		a := args[i]
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic go flag %q.", a.raw), true
		}
		name, val, hasVal, isFlag, malformed := normalizeGoFlag(a.value)
		if malformed {
			return fmt.Sprintf("Gentle ODD child safety blocked malformed go flag %q.", a.value), true
		}
		if isFlag && name == "C" {
			if seenDirFlag {
				return fmt.Sprintf("Gentle ODD child safety blocked conflicting go -C flag %q.", a.value), true
			}
			var dirVal string
			var dirWord parsedWord
			if hasVal {
				dirVal = val
				dirWord = a
				i++
			} else {
				if i+1 >= len(args) {
					return "Gentle ODD child safety blocked incomplete go -C flag.", true
				}
				if args[i+1].hasDynamic || args[i+1].hasDollarQuote {
					return "Gentle ODD child safety blocked ambiguous go -C flag.", true
				}
				dirVal = args[i+1].value
				dirWord = args[i+1]
				i += 2
			}
			if !hasSafeLiteralChildPathSyntax(dirWord, dirVal) || !isContainedChildPath(cwd, dirVal, cwd, repoRoot, true) {
				return fmt.Sprintf("Gentle ODD child safety blocked unsafe or escaping go -C directory %q.", dirVal), true
			}
			seenDirFlag = true
			continue
		}
		break
	}
	if i >= len(args) {
		return "Gentle ODD child safety blocked go without allowed subcommand.", true
	}
	if args[i].hasDynamic || args[i].hasDollarQuote {
		return fmt.Sprintf("Gentle ODD child safety blocked dynamic go subcommand %q.", args[i].raw), true
	}
	sub := args[i].value
	rest := args[i+1:]

	var boolFlags, valFlags map[string]bool
	allowMod := false
	switch sub {
	case "test":
		boolFlags = map[string]bool{
			"v": true, "race": true, "benchmem": true, "short": true,
			"json": true, "failfast": true, "n": true, "x": true, "cover": true,
		}
		valFlags = map[string]bool{
			"count": true, "run": true, "skip": true, "bench": true, "benchtime": true,
			"timeout": true, "shuffle": true, "parallel": true, "tags": true,
			"covermode": true, "coverpkg": true,
		}
		allowMod = true
	case "vet":
		boolFlags = map[string]bool{"v": true, "n": true, "x": true, "json": true}
		valFlags = map[string]bool{"tags": true}
		allowMod = true
	case "list":
		boolFlags = map[string]bool{"m": true, "u": true, "all": true, "deps": true, "e": true, "json": true}
		valFlags = map[string]bool{"f": true, "tags": true}
		allowMod = true
	case "version":
		boolFlags = map[string]bool{"m": true, "v": true}
	case "env":
		boolFlags = map[string]bool{"json": true}
	case "doc":
		boolFlags = map[string]bool{"all": true, "c": true, "cmd": true, "short": true, "src": true, "u": true}
	default:
		return fmt.Sprintf("Gentle ODD child safety blocked disallowed go subcommand %q.", "go "+sub), true
	}

	for j := 0; j < len(rest); j++ {
		a := rest[j]
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic go argument %q.", a.raw), true
		}
		if a.value == "--" {
			return "Gentle ODD child safety blocked go -- pass-through flags.", true
		}
		name, val, hasVal, isFlag, malformed := normalizeGoFlag(a.value)
		if malformed {
			return fmt.Sprintf("Gentle ODD child safety blocked malformed go flag %q.", a.value), true
		}
		if !isFlag {
			continue
		}
		if allowMod && name == "mod" {
			modVal := val
			if !hasVal {
				if j+1 >= len(rest) {
					return "Gentle ODD child safety blocked incomplete go -mod flag.", true
				}
				if rest[j+1].hasDynamic || rest[j+1].hasDollarQuote {
					return fmt.Sprintf("Gentle ODD child safety blocked dynamic go -mod value %q.", rest[j+1].raw), true
				}
				modVal = rest[j+1].value
				j++
			}
			if modVal != "readonly" {
				return fmt.Sprintf("Gentle ODD child safety blocked go -mod=%s (only readonly allowed).", modVal), true
			}
			continue
		}
		if boolFlags != nil && boolFlags[name] {
			if hasVal && val != "true" && val != "false" {
				return fmt.Sprintf("Gentle ODD child safety blocked invalid boolean value on go flag %q.", a.value), true
			}
			continue
		}
		if valFlags != nil && valFlags[name] {
			if !hasVal {
				if j+1 >= len(rest) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete go flag %q.", a.value), true
				}
				if rest[j+1].hasDynamic || rest[j+1].hasDollarQuote {
					return fmt.Sprintf("Gentle ODD child safety blocked dynamic value for go flag %q.", a.value), true
				}
				j++
			}
			continue
		}
		return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted go %s flag %q.", sub, a.value), true
	}
	return "", false
}

// strictDescendant compares already-resolved paths without prefix ambiguity.
func strictDescendant(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func tempDescendant(target string) bool {
	if !filepath.IsAbs(target) { return false }
	resolved, err := resolveDeepestSymlink(target)
	if err != nil { return false }
	roots := []string{"/tmp", "/var/tmp", "/private/tmp", "/private/var/tmp", os.TempDir()}
	for _, root := range roots {
		r, err := resolveDeepestSymlink(root)
		if err == nil && r != "" && r != "/" && resolved == r { return false }
	}
	for _, root := range roots {
		r, err := resolveDeepestSymlink(root)
		if err == nil && r != "" && r != "/" && strictDescendant(r, resolved) { return true }
	}
	return false
}

// IsTempSubdir reports whether target is strictly inside an OS temp root.
func IsTempSubdir(target string) bool { return tempDescendant(target) }

func pathsOverlap(a, b string) bool {
	if a == "" || b == "" { return false }
	return a == b || strictDescendant(a, b) || strictDescendant(b, a)
}

func resolveAbsForOverlap(p string) string {
	p = strings.TrimSpace(p)
	if p == "" { return "" }
	if !filepath.IsAbs(p) { return "" }
	if r, err := resolveDeepestSymlink(p); err == nil { return filepath.Clean(r) }
	if r, err := filepath.EvalSymlinks(p); err == nil { return filepath.Clean(r) }
	return filepath.Clean(p)
}

func literalSafePath(w parsedWord) bool {
	if w.hasDynamic || w.hasDollarQuote || w.hasGlob || w.hasTilde || strings.ContainsAny(w.value, "$`*?[{}") || strings.ContainsAny(w.raw, "{}") { return false }
	for _, part := range strings.Split(filepath.ToSlash(w.value), "/") { if part == ".." { return false } }
	return true
}

// IsSafeTempCleanup only exempts an isolated, literal recursive forced rm.
func IsSafeTempCleanup(command string) bool { return IsSafeTempCleanupForRepo(command, "", "") }

// IsSafeTempCleanupForRepo is IsSafeTempCleanup plus repo/cwd protection: a temp-hosted
// repoRoot (or cwd) can never be deleted via the exemption.
func IsSafeTempCleanupForRepo(command, repoRoot, cwd string) bool {
	// Keep brace syntax intact for literalSafePath instead of expanding it.
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) != 1 { return false }
	stmt := file.Stmts[0]
	if stmt.Background || stmt.Coprocess || stmt.Disown || len(stmt.Redirs) != 0 { return false }
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) != 0 || len(call.Args) < 3 { return false }
	head := parseWord(call.Args[0])
	if head.value != "rm" || !literalSafePath(head) { return false }
	recursive, force, targets, options := false, false, 0, true
	for _, arg := range call.Args[1:] {
		w := parseWord(arg)
		if !literalSafePath(w) { return false }
		if options && w.value == "--" { options = false; continue }
		if options && strings.HasPrefix(w.value, "-") {
			switch w.value { case "--recursive": recursive = true; case "--force": force = true; default:
				if len(w.value) < 2 || strings.HasPrefix(w.value, "--") { return false }
				for _, c := range w.value[1:] { switch c { case 'r', 'R': recursive = true; case 'f': force = true; default: return false } }
			}
			continue
		}
		targets++
		if !tempDescendant(w.value) { return false }
		for _, prot := range []string{resolveAbsForOverlap(repoRoot), resolveAbsForOverlap(cwd)} {
			if prot == "" { continue }
			if pathsOverlap(resolveAbsForOverlap(w.value), prot) { return false }
		}
	}
	return recursive && force && targets > 0
}

func resolveVerifierScratch(cwd, repoRoot string, requireRepoRoot bool) (string, string, bool) {
	if strings.TrimSpace(cwd) == "" || !tempDescendant(cwd) {
		return "", "", false
	}
	resolvedCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", "", false
	}
	resolvedCwd = filepath.Clean(resolvedCwd)
	info, err := os.Stat(resolvedCwd)
	if err != nil || !info.IsDir() {
		return "", "", false
	}
	var resolvedRepoRoot string
	if strings.TrimSpace(repoRoot) != "" {
		if !filepath.IsAbs(repoRoot) {
			return "", "", false
		}
		resolvedRepoRoot = resolveAbsForOverlap(repoRoot)
		if resolvedRepoRoot == "" || pathsOverlap(resolvedRepoRoot, resolvedCwd) {
			return "", "", false
		}
	} else if requireRepoRoot {
		return "", "", false
	}
	return resolvedCwd, resolvedRepoRoot, true
}

func isSafeVerifierGoRunTarget(w parsedWord, resolvedCwd, resolvedRepoRoot string) bool {
	if !literalSafePath(w) {
		return false
	}
	target := w.value
	if target == "" || strings.HasPrefix(target, "-") || filepath.IsAbs(target) {
		return false
	}
	if strings.ContainsAny(target, "*?[]@\\") {
		return false
	}
	isDot := target == "."
	isDotSlash := strings.HasPrefix(target, "./")
	isBareGoFile := !strings.ContainsRune(target, '/') && strings.HasSuffix(target, ".go") && len(target) > len(".go")
	if !isDot && !isDotSlash && !isBareGoFile {
		return false
	}
	if strings.Contains(target, "...") {
		return false
	}
	candidate := filepath.Join(resolvedCwd, target)
	cleaned := filepath.Clean(candidate)
	if cleaned != resolvedCwd && !strictDescendant(resolvedCwd, cleaned) {
		return false
	}
	resolvedTarget := resolveAbsForOverlap(candidate)
	if resolvedTarget == "" {
		return false
	}
	if resolvedTarget != resolvedCwd && !strictDescendant(resolvedCwd, resolvedTarget) {
		return false
	}
	if pathsOverlap(resolvedRepoRoot, resolvedTarget) {
		return false
	}
	evaled, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return false
	}
	evaled = filepath.Clean(evaled)
	if evaled != resolvedCwd && !strictDescendant(resolvedCwd, evaled) {
		return false
	}
	if pathsOverlap(resolvedRepoRoot, evaled) {
		return false
	}
	info, err := os.Stat(evaled)
	if err != nil {
		return false
	}
	if strings.HasSuffix(target, ".go") {
		if !info.Mode().IsRegular() {
			return false
		}
	} else if !info.IsDir() {
		return false
	}
	return true
}

func verifierGoRunScratch(args []parsedWord, cwd, repoRoot string) bool {
	resolvedCwd, resolvedRepoRoot, ok := resolveVerifierScratch(cwd, repoRoot, true)
	if !ok {
		return false
	}
	if len(args) < 2 || args[0].value != "run" || !literalSafePath(args[0]) {
		return false
	}

	boolFlags := map[string]bool{
		"race":     true,
		"v":        true,
		"trimpath": true,
	}

	i := 1
	targetIdx := -1
	for i < len(args) {
		a := args[i]
		if a.hasGlob || a.hasBrace || a.hasDynamic || a.hasDollarQuote {
			return false
		}
		if a.value == "--" || a.value == "-" {
			return false
		}
		name, val, hasVal, isFlag, malformed := normalizeGoFlag(a.value)
		if malformed {
			return false
		}
		if !isFlag {
			if !isSafeVerifierGoRunTarget(a, resolvedCwd, resolvedRepoRoot) {
				return false
			}
			targetIdx = i
			break
		}
		if name == "mod" {
			modVal := val
			if !hasVal {
				if i+1 >= len(args) {
					return false
				}
				if args[i+1].hasGlob || args[i+1].hasBrace || args[i+1].hasDynamic || args[i+1].hasDollarQuote {
					return false
				}
				modVal = args[i+1].value
				i++
			}
			if modVal != "readonly" && modVal != "vendor" {
				return false
			}
			i++
			continue
		}
		if name == "tags" {
			tagVal := val
			if !hasVal {
				if i+1 >= len(args) {
					return false
				}
				if args[i+1].hasGlob || args[i+1].hasBrace || args[i+1].hasDynamic || args[i+1].hasDollarQuote {
					return false
				}
				tagVal = args[i+1].value
				i++
			}
			if strings.TrimSpace(tagVal) == "" || strings.HasPrefix(tagVal, "-") {
				return false
			}
			i++
			continue
		}
		if boolFlags[name] {
			if hasVal && val != "true" && val != "false" {
				return false
			}
			i++
			continue
		}
		return false
	}
	if targetIdx < 0 {
		return false
	}

	inGoFileList := strings.HasSuffix(args[targetIdx].value, ".go")
	for j := targetIdx + 1; j < len(args); j++ {
		rest := args[j]
		if rest.hasGlob || rest.hasDynamic || rest.hasDollarQuote {
			return false
		}
		if rest.value == "--" {
			inGoFileList = false
			continue
		}
		if inGoFileList {
			if rest.hasTilde || rest.hasBrace || strings.HasPrefix(rest.raw, "~") || strings.HasPrefix(rest.value, "~") {
				return false
			}
			if strings.HasSuffix(rest.value, ".go") && !strings.HasPrefix(rest.value, "-") {
				if !isSafeVerifierGoRunTarget(rest, resolvedCwd, resolvedRepoRoot) {
					return false
				}
				continue
			}
			inGoFileList = false
		}
	}
	return true
}

func verifierNodeScratch(args []parsedWord, cwd, repoRoot string) bool {
	resolvedCwd, resolvedRepoRoot, ok := resolveVerifierScratch(cwd, repoRoot, false)
	if !ok {
		return false
	}
	for i, a := range args {
		if !literalSafePath(a) { return false }
		if a.value == "--no-warnings" { continue }
		if strings.HasPrefix(a.value, "-") || filepath.IsAbs(a.value) || a.value == "" { return false }
		candidate := filepath.Join(resolvedCwd, a.value)
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil { return false }
		st, err := os.Stat(resolved)
		if err != nil || !st.Mode().IsRegular() { return false }
		if !strictDescendant(resolvedCwd, resolved) { return false }
		if resolvedRepoRoot != "" && pathsOverlap(resolvedRepoRoot, resolved) { return false }
		for _, rest := range args[i+1:] { if rest.hasDynamic || rest.hasDollarQuote { return false } }
		return true
	}
	return false
}

func isSafeContainedNodeCheckFile(a parsedWord, baseDir, cwd, repoRoot string) bool {
	if !literalSafePath(a) || !hasSafeLiteralChildPathSyntax(a, a.value) {
		return false
	}
	if os.PathSeparator == '/' && strings.ContainsRune(a.value, '\\') {
		return false
	}
	clean := filepath.Clean(filepath.FromSlash(a.value))
	if clean == "." || strings.HasSuffix(a.value, "/") {
		return false
	}
	return isContainedChildPath(baseDir, a.value, cwd, repoRoot, false)
}

func checkChildNodeCheckCommand(args []parsedWord, baseDir, cwd, repoRoot string) (string, bool) {
	for _, a := range args {
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic node argument %q.", a.raw), true
		}
		if strings.HasPrefix(a.value, "-") && strings.ContainsRune(a.value, '_') {
			return fmt.Sprintf("Gentle ODD child safety blocked underscore node flag %q.", a.value), true
		}
	}
	idx := 0
	if idx < len(args) && args[idx].value == "--no-warnings" {
		idx++
	}
	if idx >= len(args) || (args[idx].value != "--check" && args[idx].value != "-c") {
		return "Gentle ODD child safety requires node [--no-warnings] (--check|-c) <contained-files...>.", true
	}
	fileArgs := args[idx+1:]
	if len(fileArgs) == 0 {
		return "Gentle ODD child safety requires at least one file path for node --check/-c.", true
	}
	for _, a := range fileArgs {
		if strings.HasPrefix(a.value, "-") {
			return fmt.Sprintf("Gentle ODD child safety blocked flag %q with node --check/-c.", a.value), true
		}
		if !isSafeContainedNodeCheckFile(a, baseDir, cwd, repoRoot) {
			return fmt.Sprintf("Gentle ODD child safety blocked non-contained or unsafe node --check/-c path %q.", a.raw), true
		}
	}
	return "", false
}

func checkChildNodeCommand(args []parsedWord, baseDir, cwd, repoRoot string) (string, bool) {
	if len(args) == 0 {
		return "Gentle ODD child safety requires node --test, --check, --version, or -v.", true
	}
	for _, a := range args {
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic node argument %q.", a.raw), true
		}
		if strings.HasPrefix(a.value, "-") && strings.ContainsRune(a.value, '_') {
			return fmt.Sprintf("Gentle ODD child safety blocked underscore node flag %q.", a.value), true
		}
	}

	if len(args) == 1 && (args[0].value == "--version" || args[0].value == "-v") {
		return "", false
	}
	if args[0].value == "--version" || args[0].value == "-v" {
		return "Gentle ODD child safety blocked extra arguments with node --version/-v.", true
	}

	if args[0].value == "--check" || args[0].value == "-c" ||
		(len(args) >= 2 && args[0].value == "--no-warnings" && (args[1].value == "--check" || args[1].value == "-c")) {
		return checkChildNodeCheckCommand(args, baseDir, cwd, repoRoot)
	}

	hasTestFlag := false
	seenPositional := false
	testBoolFlags := map[string]bool{
		"--test":      true,
		"--test-only": true,
	}
	testValFlags := map[string]bool{
		"--test-name-pattern": true,
		"--test-timeout":      true,
		"--test-concurrency":  true,
	}

	for i := 0; i < len(args); i++ {
		v := args[i].value
		if seenPositional {
			if strings.HasPrefix(v, "-") {
				return fmt.Sprintf("Gentle ODD child safety blocked flag %q after positional argument in node.", v), true
			}
			continue
		}
		if v == "--" {
			if !hasTestFlag {
				return "Gentle ODD child safety requires node --test, --check, --version, or -v.", true
			}
			seenPositional = true
			continue
		}
		if !strings.HasPrefix(v, "-") {
			if !hasTestFlag {
				return "Gentle ODD child safety requires node --test, --check, --version, or -v.", true
			}
			seenPositional = true
			continue
		}
		opt, _, hasEq := strings.Cut(v, "=")
		if testBoolFlags[opt] {
			if hasEq {
				return fmt.Sprintf("Gentle ODD child safety blocked unexpected value on node flag %q.", v), true
			}
			if opt == "--test" {
				hasTestFlag = true
			}
			continue
		}
		if testValFlags[opt] {
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete node flag %q.", v), true
				}
				i++
			}
			continue
		}
		return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted node flag %q.", v), true
	}

	if !hasTestFlag {
		return "Gentle ODD child safety requires node --test, --check, --version, or -v.", true
	}
	return "", false
}

func parsePkgMgrLeadingDirFlag(head string, args []parsedWord, idx int) (dirVal string, dirWord parsedWord, nextIdx int, matched bool, errMsg string) {
	v := args[idx].value
	takesNext := false
	attachedVal := ""
	hasAttached := false

	switch head {
	case "pnpm":
		switch {
		case v == "-C" || v == "--dir":
			takesNext = true
		case strings.HasPrefix(v, "-C="):
			hasAttached = true
			attachedVal = strings.TrimPrefix(v, "-C=")
		case strings.HasPrefix(v, "--dir="):
			hasAttached = true
			attachedVal = strings.TrimPrefix(v, "--dir=")
		}
	case "npm":
		switch {
		case v == "--prefix" || v == "-C":
			takesNext = true
		case strings.HasPrefix(v, "--prefix="):
			hasAttached = true
			attachedVal = strings.TrimPrefix(v, "--prefix=")
		case strings.HasPrefix(v, "-C="):
			hasAttached = true
			attachedVal = strings.TrimPrefix(v, "-C=")
		}
	case "yarn", "bun":
		switch {
		case v == "--cwd":
			takesNext = true
		case strings.HasPrefix(v, "--cwd="):
			hasAttached = true
			attachedVal = strings.TrimPrefix(v, "--cwd=")
		}
	}

	if !takesNext && !hasAttached {
		return "", parsedWord{}, idx, false, ""
	}
	if hasAttached {
		return attachedVal, args[idx], idx + 1, true, ""
	}
	if idx+1 >= len(args) {
		return "", parsedWord{}, idx, true, fmt.Sprintf("Gentle ODD child safety blocked incomplete %s directory flag %q.", head, v)
	}
	return args[idx+1].value, args[idx+1], idx + 2, true, ""
}

func hasSafeLiteralChildPathSyntax(w parsedWord, val string) bool {
	if w.hasDynamic || w.hasDollarQuote || w.hasGlob || w.hasTilde || w.hasBrace || strings.ContainsAny(w.raw, "{}") {
		return false
	}
	if strings.TrimSpace(val) == "" || strings.HasPrefix(val, "-") || strings.HasPrefix(val, "~") || strings.IndexByte(val, 0) >= 0 {
		return false
	}
	if strings.ContainsAny(val, "$`*?[{}\r\n") {
		return false
	}
	if os.PathSeparator == '/' && strings.ContainsRune(val, '\\') {
		return false
	}
	norm := strings.ReplaceAll(val, `\`, "/")
	for _, part := range strings.Split(norm, "/") {
		if part == ".." {
			return false
		}
	}
	return true
}

func isContainedChildPath(baseDir, rawVal, cwd, repoRoot string, allowAbs bool) bool {
	hasValidRepo := strings.TrimSpace(repoRoot) != "" && filepath.IsAbs(repoRoot)
	trimCwd := strings.TrimSpace(cwd)
	if trimCwd == "" || !filepath.IsAbs(trimCwd) {
		return false
	}
	trimBase := strings.TrimSpace(baseDir)
	if trimBase == "" {
		trimBase = trimCwd
	}
	if !filepath.IsAbs(trimBase) {
		return false
	}

	isDisjointScratchCwd := false
	if tempDescendant(trimCwd) {
		if !hasValidRepo || !pathsOverlap(resolveAbsForOverlap(repoRoot), resolveAbsForOverlap(trimCwd)) {
			isDisjointScratchCwd = true
		}
	}

	if os.PathSeparator == '/' && strings.ContainsRune(rawVal, '\\') {
		return false
	}
	normVal := strings.ReplaceAll(rawVal, `\`, "/")
	if filepath.IsAbs(rawVal) || filepath.IsAbs(normVal) || strings.HasPrefix(normVal, "/") {
		// Fail closed on non-absolute paths (e.g. leading backslash `\escape` on POSIX) so ResolveRepoRelative cannot reinterpret them as repoRoot-relative.
		if !allowAbs || !filepath.IsAbs(rawVal) {
			return false
		}
		if hasValidRepo {
			if _, err := ResolveRepoRelative(repoRoot, rawVal); err == nil {
				return true
			}
		}
		if isDisjointScratchCwd {
			if _, err := ResolveRepoRelative(trimCwd, rawVal); err == nil {
				return true
			}
		}
		return false
	}

	relVal := filepath.FromSlash(normVal)
	if hasValidRepo {
		if _, err := ResolveRepoRelative(repoRoot, trimBase); err == nil {
			resolvedBase, rerr := resolveDeepestSymlink(trimBase)
			if rerr != nil {
				return false
			}
			_, err := ResolveRepoRelative(repoRoot, filepath.Join(resolvedBase, relVal))
			return err == nil
		}
	}
	if isDisjointScratchCwd {
		if _, err := ResolveRepoRelative(trimCwd, trimBase); err != nil {
			return false
		}
		resolvedBase, rerr := resolveDeepestSymlink(trimBase)
		if rerr != nil {
			return false
		}
		_, err := ResolveRepoRelative(trimCwd, filepath.Join(resolvedBase, relVal))
		return err == nil
	}
	return false
}

func advanceContainedDir(effectiveDir, dirVal string) (string, bool) {
	if os.PathSeparator == '/' && strings.ContainsRune(dirVal, '\\') {
		return "", false
	}
	normDir := dirVal
	if os.PathSeparator != '/' {
		normDir = strings.ReplaceAll(dirVal, `\`, "/")
	}
	if filepath.IsAbs(dirVal) || filepath.IsAbs(normDir) || strings.HasPrefix(normDir, "/") {
		return filepath.Clean(dirVal), true
	}
	resolvedCwd, err := resolveDeepestSymlink(effectiveDir)
	if err != nil {
		return "", false
	}
	if os.PathSeparator == '/' {
		return filepath.Join(resolvedCwd, dirVal), true
	}
	return filepath.Join(resolvedCwd, filepath.FromSlash(normDir)), true
}

func isSafePkgMgrDir(dirWord parsedWord, rawVal, cwd, repoRoot string) bool {
	if !hasSafeLiteralChildPathSyntax(dirWord, rawVal) {
		return false
	}
	return isContainedChildPath(cwd, rawVal, cwd, repoRoot, true)
}

func canRunChildBuild(readOnly bool, role, effectiveDir, cwd, repoRoot string) bool {
	if !readOnly {
		trimCwd := strings.TrimSpace(cwd)
		trimEffective := strings.TrimSpace(effectiveDir)
		trimRepo := strings.TrimSpace(repoRoot)
		if trimRepo == "" || !filepath.IsAbs(trimRepo) ||
			trimCwd == "" || !filepath.IsAbs(trimCwd) ||
			trimEffective == "" || !filepath.IsAbs(trimEffective) {
			return false
		}
		if _, err := ResolveRepoRelative(trimRepo, trimCwd); err != nil {
			return false
		}
		if _, err := ResolveRepoRelative(trimRepo, trimEffective); err != nil {
			return false
		}
		return true
	}
	if role != "gentle-ai-verify" {
		return false
	}
	resolvedCwd, resolvedRepoRoot, ok := resolveVerifierScratch(cwd, repoRoot, true)
	if !ok {
		return false
	}
	if strings.TrimSpace(effectiveDir) == "" {
		return false
	}
	if _, err := ResolveRepoRelative(resolvedCwd, effectiveDir); err != nil {
		return false
	}
	resolvedEffective := resolveAbsForOverlap(effectiveDir)
	return resolvedEffective != "" && !pathsOverlap(resolvedRepoRoot, resolvedEffective)
}

func checkChildPkgMgrCommand(head string, args []parsedWord, readOnly bool, role, cwd, repoRoot string) (string, bool) {
	if len(args) == 0 {
		return fmt.Sprintf("Gentle ODD child safety blocked bare %s invocation.", head), true
	}
	for _, a := range args {
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic %s argument %q.", head, a.raw), true
		}
	}

	idx := 0
	seenDirFlag := false
	effectiveDir := strings.TrimSpace(cwd)
	for idx < len(args) {
		v := args[idx].value
		if !strings.HasPrefix(v, "-") || v == "--" || v == "--version" || v == "-v" {
			break
		}
		dirVal, dirWord, nextIdx, matched, errMsg := parsePkgMgrLeadingDirFlag(head, args, idx)
		if !matched {
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted %s leading flag %q.", head, v), true
		}
		if errMsg != "" {
			return errMsg, true
		}
		if seenDirFlag {
			return fmt.Sprintf("Gentle ODD child safety blocked conflicting %s directory flag %q.", head, v), true
		}
		if !isSafePkgMgrDir(dirWord, dirVal, cwd, repoRoot) {
			return fmt.Sprintf("Gentle ODD child safety blocked unsafe or escaping %s directory %q.", head, dirVal), true
		}
		seenDirFlag = true
		idx = nextIdx
		nextDir, ok := advanceContainedDir(effectiveDir, dirVal)
		if !ok {
			return fmt.Sprintf("Gentle ODD child safety blocked unsafe or escaping %s directory %q.", head, dirVal), true
		}
		effectiveDir = nextDir
	}

	subArgs := args[idx:]
	if len(subArgs) == 0 {
		return fmt.Sprintf("Gentle ODD child safety blocked %s without allowed subcommand.", head), true
	}
	if subArgs[0].hasDynamic || subArgs[0].hasDollarQuote || subArgs[0].hasGlob || subArgs[0].hasTilde || subArgs[0].hasBrace {
		return fmt.Sprintf("Gentle ODD child safety blocked dynamic %s subcommand %q.", head, subArgs[0].raw), true
	}
	sub := subArgs[0].value

	checkRemaining := func(rest []parsedWord, allowTestPassThrough bool) (string, bool) {
		afterDash := false
		for i := 0; i < len(rest); i++ {
			v := rest[i].value
			if !afterDash && v == "--" {
				if !allowTestPassThrough {
					return fmt.Sprintf("Gentle ODD child safety blocked -- pass-through on %s %s.", head, sub), true
				}
				afterDash = true
				continue
			}
			if !afterDash {
				if v == "-s" || v == "--silent" {
					continue
				}
				if strings.HasPrefix(v, "-") {
					return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted %s flag %q.", head, v), true
				}
				if !allowTestPassThrough {
					return fmt.Sprintf("Gentle ODD child safety blocked extra %s argument %q.", head, v), true
				}
				continue
			}
			if strings.HasPrefix(v, "-") {
				if reason, blocked := checkChildTestRunnerFlags(head, rest[i:]); blocked {
					return reason, true
				}
				break
			}
		}
		return "", false
	}

	switch sub {
	case "--version", "-v":
		if len(subArgs) != 1 {
			return fmt.Sprintf("Gentle ODD child safety blocked extra arguments on %s %s.", head, sub), true
		}
		return "", false
	case "ls", "list":
		return checkRemaining(subArgs[1:], false)
	case "test", "test:unit", "test:e2e":
		return checkRemaining(subArgs[1:], true)
	case "lint", "typecheck", "check":
		return checkRemaining(subArgs[1:], false)
	case "build":
		if !canRunChildBuild(readOnly, role, effectiveDir, cwd, repoRoot) {
			return fmt.Sprintf("Gentle ODD child safety blocked %s build for read-only/non-scratch child.", head), true
		}
		return checkRemaining(subArgs[1:], false)
	case "run":
		if len(subArgs) >= 2 {
			switch subArgs[1].value {
			case "test", "test:unit", "test:e2e":
				return checkRemaining(subArgs[2:], true)
			case "lint", "typecheck", "check":
				return checkRemaining(subArgs[2:], false)
			case "build":
				if !canRunChildBuild(readOnly, role, effectiveDir, cwd, repoRoot) {
					return fmt.Sprintf("Gentle ODD child safety blocked %s run build for read-only/non-scratch child.", head), true
				}
				return checkRemaining(subArgs[2:], false)
			}
		}
		return fmt.Sprintf("Gentle ODD child safety blocked disallowed %s run script (only test/test:unit/test:e2e/lint/typecheck/check/build allowed).", head), true
	case "exec":
		if head != "npm" && head != "pnpm" && head != "yarn" {
			return fmt.Sprintf("Gentle ODD child safety blocked disallowed %s subcommand %q.", head, sub), true
		}
		return checkChildPkgMgrExec(head, subArgs[1:], readOnly, role, effectiveDir, cwd, repoRoot)
	default:
		return fmt.Sprintf("Gentle ODD child safety blocked disallowed %s subcommand %q.", head, sub), true
	}
}

func checkChildPkgMgrExec(head string, args []parsedWord, readOnly bool, role, baseDir, cwd, repoRoot string) (string, bool) {
	if len(args) > 0 && args[0].value == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return fmt.Sprintf("Gentle ODD child safety blocked bare %s exec invocation.", head), true
	}
	toolWord := args[0]
	if !literalSafePath(toolWord) {
		return fmt.Sprintf("Gentle ODD child safety blocked unsafe %s exec tool %q.", head, toolWord.raw), true
	}
	tool := toolWord.value
	rest := args[1:]
	switch tool {
	case "tsc":
		return checkChildTscCommand(rest, baseDir, cwd, repoRoot)
	case "node":
		return checkChildNodeCheckCommand(rest, baseDir, cwd, repoRoot)
	case "next":
		return checkChildNextCommand(rest, readOnly, role, baseDir, cwd, repoRoot)
	case "vitest", "jest":
		return checkChildTestRunnerCommand(tool, rest)
	case "eslint":
		return checkChildEslintCommand(rest)
	case "playwright":
		return checkChildPlaywrightCommand(rest)
	default:
		return fmt.Sprintf("Gentle ODD child safety blocked disallowed %s exec tool %q.", head, tool), true
	}
}

func checkChildNextCommand(args []parsedWord, readOnly bool, role, baseDir, cwd, repoRoot string) (string, bool) {
	if !canRunChildBuild(readOnly, role, baseDir, cwd, repoRoot) {
		return "Gentle ODD child safety blocked next build for read-only/non-scratch child.", true
	}
	if len(args) == 0 {
		return "Gentle ODD child safety blocked bare next invocation (only next build allowed).", true
	}
	if args[0].hasDynamic || args[0].hasDollarQuote || !literalSafePath(args[0]) {
		return fmt.Sprintf("Gentle ODD child safety blocked dynamic next subcommand %q.", args[0].raw), true
	}
	if args[0].value != "build" {
		return fmt.Sprintf("Gentle ODD child safety blocked disallowed next subcommand %q (only next build allowed).", args[0].value), true
	}
	allowedBool := map[string]bool{
		"--no-lint":   true,
		"--debug":     true,
		"--webpack":   true,
		"--turbopack": true,
	}
	for _, a := range args[1:] {
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic next build argument %q.", a.raw), true
		}
		if !allowedBool[a.value] {
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted next build flag/argument %q.", a.value), true
		}
	}
	return "", false
}

func checkChildEslintCommand(args []parsedWord) (string, bool) {
	allowedBool := map[string]bool{
		"-v":                                true,
		"--version":                         true,
		"--quiet":                           true,
		"--no-error-on-unmatched-pattern":   true,
		"--no-ignore":                       true,
		"--no-warn-ignored":                 true,
		"--no-eslintrc":                     true,
		"--no-config-lookup":                true,
		"--color":                           true,
		"--no-color":                        true,
		"--debug":                           true,
		"--no-inline-config":                true,
		"--report-unused-disable-directives": true,
	}
	allowedVal := map[string]bool{
		"--max-warnings":                              true,
		"--ext":                                       true,
		"--ignore-pattern":                            true,
		"--concurrency":                               true,
		"--report-unused-disable-directives-severity": true,
	}
	safeFormats := map[string]bool{
		"stylish":            true,
		"compact":            true,
		"json":               true,
		"json-with-metadata": true,
		"unix":               true,
		"visualstudio":       true,
		"checkstyle":         true,
		"jslint-xml":         true,
		"junit":              true,
		"tap":                true,
		"html":               true,
	}

	afterDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDash && a.value == "--" {
			afterDash = true
			continue
		}
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic eslint argument %q.", a.raw), true
		}
		v := a.value
		if !strings.HasPrefix(v, "-") || v == "-" {
			continue
		}
		if afterDash {
			return fmt.Sprintf("Gentle ODD child safety blocked eslint flag %q after --.", v), true
		}
		opt, val, hasEq := strings.Cut(v, "=")
		if allowedBool[opt] {
			if hasEq {
				return fmt.Sprintf("Gentle ODD child safety blocked unexpected value on eslint flag %q.", v), true
			}
			continue
		}
		if opt == "-f" || opt == "--format" {
			fmtVal := val
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete eslint flag %q.", v), true
				}
				if args[i+1].hasDynamic || args[i+1].hasDollarQuote {
					return fmt.Sprintf("Gentle ODD child safety blocked dynamic value for eslint flag %q.", v), true
				}
				fmtVal = args[i+1].value
				i++
			}
			if !safeFormats[fmtVal] {
				return fmt.Sprintf("Gentle ODD child safety blocked unsafe eslint format %q.", fmtVal), true
			}
			continue
		}
		if allowedVal[opt] {
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete eslint flag %q.", v), true
				}
				if args[i+1].hasDynamic || args[i+1].hasDollarQuote || strings.HasPrefix(args[i+1].value, "-") {
					return fmt.Sprintf("Gentle ODD child safety blocked invalid value for eslint flag %q.", v), true
				}
				i++
			} else if strings.TrimSpace(val) == "" {
				return fmt.Sprintf("Gentle ODD child safety blocked empty value for eslint flag %q.", v), true
			}
			continue
		}
		return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted eslint flag %q.", v), true
	}
	return "", false
}

func checkChildPlaywrightCommand(args []parsedWord) (string, bool) {
	if len(args) == 0 || args[0].value != "test" {
		return "Gentle ODD child safety requires playwright test subcommand.", true
	}
	allowedBool := map[string]bool{
		"-v": true, "-q": true, "-x": true, "-s": true,
		"--verbose": true, "--quiet": true, "--bail": true,
		"--no-coverage": true, "--version": true, "--list": true,
		"--headed": true, "--forbid-only": true,
		"--fail-on-flaky-tests": true, "--last-failed": true,
		"--pass-with-no-tests": true, "--no-deps": true,
	}
	allowedVal := map[string]bool{
		"-g": true, "-j": true,
		"--grep": true, "--grep-invert": true,
		"--project": true, "--workers": true,
		"--retries": true, "--max-failures": true,
		"--timeout": true, "--shard": true,
	}
	safeReporters := map[string]bool{
		"list": true, "line": true, "dot": true, "null": true,
	}

	afterDash := false
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic playwright argument %q.", a.raw), true
		}
		v := a.value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if !strings.HasPrefix(v, "-") || v == "-" {
			continue
		}
		if afterDash {
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted playwright flag %q after --.", v), true
		}
		opt, val, hasEq := strings.Cut(v, "=")
		if allowedBool[opt] {
			if hasEq {
				return fmt.Sprintf("Gentle ODD child safety blocked unexpected value on playwright flag %q.", v), true
			}
			continue
		}
		if opt == "--reporter" {
			repVal := val
			if !hasEq {
				if i+1 >= len(args) {
					return "Gentle ODD child safety blocked incomplete playwright --reporter flag.", true
				}
				if args[i+1].hasDynamic || args[i+1].hasDollarQuote {
					return "Gentle ODD child safety blocked dynamic playwright --reporter value.", true
				}
				repVal = args[i+1].value
				i++
			}
			if !safeReporters[repVal] {
				return fmt.Sprintf("Gentle ODD child safety blocked unsafe playwright --reporter %q.", repVal), true
			}
			continue
		}
		if allowedVal[opt] {
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete playwright flag %q.", v), true
				}
				if args[i+1].hasDynamic || args[i+1].hasDollarQuote || strings.HasPrefix(args[i+1].value, "-") {
					return fmt.Sprintf("Gentle ODD child safety blocked invalid value for playwright flag %q.", v), true
				}
				i++
			} else if strings.TrimSpace(val) == "" {
				return fmt.Sprintf("Gentle ODD child safety blocked empty value for playwright flag %q.", v), true
			}
			continue
		}
		return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted playwright flag %q.", v), true
	}
	return "", false
}

func checkChildCargoCommand(args []parsedWord) (string, bool) {
	if len(args) == 0 {
		return "Gentle ODD child safety blocked bare cargo invocation.", true
	}
	for _, a := range args {
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic cargo argument %q.", a.raw), true
		}
	}
	switch args[0].value {
	case "--version":
		if len(args) != 1 {
			return "Gentle ODD child safety blocked extra arguments on cargo --version.", true
		}
		return "", false
	case "test", "check", "clippy", "metadata":
	default:
		return fmt.Sprintf("Gentle ODD child safety blocked disallowed cargo subcommand %q.", args[0].value), true
	}

	allowedBool := map[string]bool{
		"--all-targets":         true,
		"--workspace":           true,
		"--lib":                 true,
		"--bins":                true,
		"--tests":               true,
		"--quiet":               true,
		"-q":                    true,
		"--verbose":             true,
		"-v":                    true,
		"--release":             true,
		"--no-default-features": true,
		"--all-features":        true,
		"--locked":              true,
		"--offline":             true,
		"--frozen":              true,
		"--nocapture":           true,
	}
	allowedVal := map[string]bool{
		"--package":        true,
		"-p":               true,
		"--features":       true,
		"--format-version": true,
	}

	afterDash := false
	for i := 1; i < len(args); i++ {
		v := args[i].value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if afterDash {
			if strings.HasPrefix(v, "-") && v != "--nocapture" {
				return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted cargo pass-through flag %q.", v), true
			}
			continue
		}
		if !strings.HasPrefix(v, "-") {
			continue
		}
		opt, _, hasEq := strings.Cut(v, "=")
		if allowedBool[opt] {
			if hasEq {
				return fmt.Sprintf("Gentle ODD child safety blocked unexpected value on cargo flag %q.", v), true
			}
			continue
		}
		if allowedVal[opt] {
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete cargo flag %q.", v), true
				}
				i++
			}
			continue
		}
		return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted cargo flag %q.", v), true
	}
	return "", false
}

func checkChildTestRunnerFlags(head string, args []parsedWord) (string, bool) {
	allowedBool := map[string]bool{
		"-v": true, "-q": true, "-x": true, "-s": true,
		"--verbose": true, "--quiet": true, "--run": true,
		"--no-coverage": true, "--bail": true, "--version": true,
	}
	allowedVal := map[string]bool{
		"-k": true, "-g": true,
		"--tb": true, "--maxfail": true, "--grep": true,
	}

	afterDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic %s argument %q.", head, a.raw), true
		}
		v := a.value
		if !afterDash && v == "--" {
			afterDash = true
			continue
		}
		if !strings.HasPrefix(v, "-") {
			if head == "vitest" && (v == "init" || v == "dev" || v == "watch") {
				return fmt.Sprintf("Gentle ODD child safety blocked disallowed vitest subcommand %q.", v), true
			}
			continue
		}
		if afterDash {
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted %s flag %q after --.", head, v), true
		}
		opt, val, hasEq := strings.Cut(v, "=")
		if allowedBool[opt] {
			if hasEq {
				return fmt.Sprintf("Gentle ODD child safety blocked unexpected value on %s flag %q.", head, v), true
			}
			continue
		}
		if allowedVal[opt] {
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Sprintf("Gentle ODD child safety blocked incomplete %s flag %q.", head, v), true
				}
				if args[i+1].hasDynamic || args[i+1].hasDollarQuote || strings.HasPrefix(args[i+1].value, "-") {
					return fmt.Sprintf("Gentle ODD child safety blocked invalid value for %s flag %q.", head, v), true
				}
				i++
			} else if strings.TrimSpace(val) == "" || strings.HasPrefix(val, "-") {
				return fmt.Sprintf("Gentle ODD child safety blocked invalid value for %s flag %q.", head, v), true
			}
			continue
		}
		return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted %s flag %q.", head, v), true
	}
	return "", false
}

func checkChildTestRunnerCommand(head string, args []parsedWord) (string, bool) {
	return checkChildTestRunnerFlags(head, args)
}

func checkChildTscCommand(args []parsedWord, baseDir, cwd, repoRoot string) (string, bool) {
	hasNoEmit := false
	isValidTscProjectPath := func(w parsedWord, val string) bool {
		if !hasSafeLiteralChildPathSyntax(w, val) {
			return false
		}
		return isContainedChildPath(baseDir, val, cwd, repoRoot, false)
	}

	for i := 0; i < len(args); i++ {
		a := args[i]
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic tsc argument %q.", a.raw), true
		}
		v := a.value
		switch {
		case v == "--noEmit":
			hasNoEmit = true
		case v == "--incremental":
			if i+1 >= len(args) || args[i+1].hasDynamic || args[i+1].hasDollarQuote || args[i+1].value != "false" {
				return fmt.Sprintf("Gentle ODD child safety requires tsc --incremental=false (got %q).", v), true
			}
			i++
		case v == "--incremental=false":
		case v == "--pretty" || v == "--skipLibCheck":
			if i+1 < len(args) {
				if args[i+1].hasDynamic || args[i+1].hasDollarQuote {
					return fmt.Sprintf("Gentle ODD child safety blocked dynamic value for tsc flag %q.", v), true
				}
				if args[i+1].value == "true" || args[i+1].value == "false" {
					i++
				}
			}
		case v == "--pretty=true" || v == "--pretty=false" ||
			v == "--skipLibCheck=true" || v == "--skipLibCheck=false":
		case v == "-p" || v == "--project":
			if i+1 >= len(args) {
				return fmt.Sprintf("Gentle ODD child safety blocked incomplete tsc %s flag.", v), true
			}
			if !isValidTscProjectPath(args[i+1], args[i+1].value) {
				return fmt.Sprintf("Gentle ODD child safety blocked invalid tsc %s project path %q.", v, args[i+1].raw), true
			}
			i++
		case strings.HasPrefix(v, "--project="):
			proj := strings.TrimPrefix(v, "--project=")
			if !isValidTscProjectPath(a, proj) {
				return fmt.Sprintf("Gentle ODD child safety blocked invalid tsc --project path %q.", v), true
			}
		default:
			return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted tsc argument/flag %q.", v), true
		}
	}
	if !hasNoEmit {
		return "Gentle ODD child safety requires tsc --noEmit.", true
	}
	return "", false
}

func checkChildAgyCommand(args []parsedWord) (string, bool) {
	for _, a := range args {
		if a.hasDynamic || a.hasDollarQuote {
			return fmt.Sprintf("Gentle ODD child safety blocked dynamic agy argument %q.", a.raw), true
		}
	}
	if len(args) == 1 && (args[0].value == "version" || args[0].value == "--version") {
		return "", false
	}
	if len(args) >= 1 && args[0].value == "models" {
		if len(args) == 1 || (len(args) == 2 && args[1].value == "--json") {
			return "", false
		}
		return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted agy models argument %q.", args[1].value), true
	}
	if len(args) >= 2 && args[0].value == "plugin" && args[1].value == "validate" {
		posCount := 0
		for _, a := range args[2:] {
			v := a.value
			if v == "--strict" || v == "--json" {
				continue
			}
			if strings.HasPrefix(v, "-") {
				return fmt.Sprintf("Gentle ODD child safety blocked non-allowlisted agy plugin validate flag %q.", v), true
			}
			posCount++
			if posCount > 1 {
				return "Gentle ODD child safety blocked extra positional arguments in agy plugin validate.", true
			}
		}
		return "", false
	}
	return "Gentle ODD child safety blocked disallowed agy subcommand (only plugin validate, models, version, --version allowed).", true
}

// DeliveryMatch represents a detected delivery command segment.
type DeliveryMatch struct {
	Command string `json:"command"`
	Index   int    `json:"index"`
	// ChangeDirs holds raw -C values in order (each applies sequentially).
	// GitDir holds the --git-dir value normalized to the repo (parent) dir
	// (trailing ".git" segment stripped). WorkTree holds the --work-tree
	// value. The three are kept separate: flattening them into one ordered
	// slice lets a later --work-tree overwrite an earlier --git-dir (and
	// double-apply paired relative paths), missing the true target repo.
	ChangeDirs []string `json:"changeDirs,omitempty"`
	GitDir     string   `json:"gitDir,omitempty"`
	WorkTree   string   `json:"workTree,omitempty"`
}

// RecognizeDeliveryCommands parses shell syntax and detects delivery commands:
// git push, git merge, gh pr create, gh pr merge — including git -C <dir> forms,
// wrapper/env prefixes, sh -c / eval nesting, and compound commands.
// Comments and quoted strings are ignored (AST-based).
func RecognizeDeliveryCommands(command string) []DeliveryMatch {
	if strings.TrimSpace(command) == "" {
		return nil
	}
	file, err := parseShellAST(command)
	if err != nil {
		return fallbackRecognizeDeliveryCommands(command)
	}
	var matches []DeliveryMatch
	syntax.Walk(file, func(node syntax.Node) bool {
		stmt, isStmt := node.(*syntax.Stmt)
		if !isStmt {
			return true
		}
		call, ok := stmt.Cmd.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		perArg := expandCallArgsPerPos(call.Args)
		if !hasMultiVariantArg(perArg) {
			args := make([]parsedWord, len(perArg))
			for i, vs := range perArg {
				args[i] = vs[0]
			}
			matches = append(matches, inspectDeliveryCall(call, args)...)
			return true
		}
		matches = append(matches, inspectDeliveryCall(call, flattenUnionArgs(perArg, false))...)
		return true
	})
	return matches
}

func inspectDeliveryCall(call *syntax.CallExpr, args []parsedWord) []DeliveryMatch {
	var matches []DeliveryMatch
	for _, payload := range envSplitStringPayloads(args) {
		matches = append(matches, RecognizeDeliveryCommands(payload)...)
	}
	c := headCursor(args)
	if c >= len(args) {
		return matches
	}
	head := executableName(args[c].value)
	argPosIdx := args[c].argIdx
	if argPosIdx < 0 || argPosIdx >= len(call.Args) {
		argPosIdx = 0
	}
	headIdx := int(call.Args[argPosIdx].Pos().Offset())
	rest := args[c+1:]
	if head == "git" {
		if cmd, target, ok := gitDeliverySubcommand(rest); ok {
			m := DeliveryMatch{Command: cmd, Index: headIdx, ChangeDirs: target.changeDirs, GitDir: target.gitDir, WorkTree: target.workTree}
			matches = append(matches, m)
			return matches
		}
	}
	if head == "gh" {
		if cmd, ok := ghDeliverySubcommand(rest); ok {
			matches = append(matches, DeliveryMatch{Command: cmd, Index: headIdx})
			return matches
		}
	}
	if shellWrappers[head] {
		if payload, ok := shellDashCPayload(rest); ok {
			matches = append(matches, RecognizeDeliveryCommands(payload)...)
		}
	}
	if head == "eval" && len(rest) > 0 {
		joined := make([]string, len(rest))
		for i, a := range rest {
			joined[i] = a.value
		}
		matches = append(matches, RecognizeDeliveryCommands(strings.Join(joined, " "))...)
	}
	return matches
}

// gitDirTarget normalizes a --git-dir value to its repo (parent) dir: ALL
// trailing slashes are trimmed first, then a trailing ".git" segment
// (bare-repo layout) is stripped, so "/repo/.git", "/repo/.git///" and
// "/repo" all resolve to "/repo", and "/.git" resolves to "/".
func gitDirTarget(dir string) string {
	clean := strings.TrimRight(dir, "/")
	if clean == "" {
		return dir
	}
	if clean == ".git" {
		return "."
	}
	if strings.HasSuffix(clean, "/.git") {
		parent := strings.TrimSuffix(clean, "/.git")
		if parent == "" {
			return "/"
		}
		return parent
	}
	return clean
}

// deliveryTarget carries the separated git directory flags of one
// invocation: -C dirs (applied sequentially), --git-dir (normalized to the
// repo dir), and --work-tree. Keeping them separate preserves git's own
// precedence (--git-dir wins over --work-tree) in the resolver.
type deliveryTarget struct {
	changeDirs []string
	gitDir     string
	workTree   string
}

func gitDeliverySubcommand(rest []parsedWord) (string, deliveryTarget, bool) {
	var target deliveryTarget
	i := 0
subcommand:
	for i < len(rest) {
		v := rest[i].value
		switch {
		case v == "--no-pager" || v == "-P" || v == "--paginate" || v == "-p" ||
			v == "--bare" || v == "--no-replace-objects" ||
			v == "--literal-pathspecs" || v == "--glob-pathspecs" ||
			v == "--noglob-pathspecs" || v == "--icase-pathspecs" ||
			v == "--no-optional-locks":
			i++
		case v == "-C":
			if i+1 < len(rest) {
				target.changeDirs = append(target.changeDirs, rest[i+1].value)
			}
			i += 2
		case v == "--work-tree":
			if i+1 < len(rest) {
				target.workTree = rest[i+1].value
			}
			i += 2
		case v == "--git-dir":
			if i+1 < len(rest) {
				target.gitDir = gitDirTarget(rest[i+1].value)
			}
			i += 2
		case v == "--exec-path" || v == "--html-path" || v == "--man-path" || v == "--info-path":
			// Bare path flags take NO separate following argument (`=` form
			// is handled as a single token below); consuming the next token
			// would eat the subcommand (`git --exec-path push`).
			i++
		case v == "-c" || v == "--namespace" || v == "--super-prefix" || v == "--config-env":
			i += 2
		case strings.HasPrefix(v, "--work-tree="):
			target.workTree = strings.TrimPrefix(v, "--work-tree=")
			i++
		case strings.HasPrefix(v, "--git-dir="):
			target.gitDir = gitDirTarget(strings.TrimPrefix(v, "--git-dir="))
			i++
		case strings.HasPrefix(v, "--exec-path=") || strings.HasPrefix(v, "--namespace=") ||
			strings.HasPrefix(v, "--super-prefix=") || strings.HasPrefix(v, "--html-path=") ||
			strings.HasPrefix(v, "--man-path=") || strings.HasPrefix(v, "--info-path=") ||
			strings.HasPrefix(v, "--config-env="):
			i++
		case strings.HasPrefix(v, "-C") && len(v) > 2:
			target.changeDirs = append(target.changeDirs, v[2:])
			i++
		case strings.HasPrefix(v, "-c") && len(v) > 2:
			i++
		default:
			break subcommand
		}
	}
	if i >= len(rest) {
		return "", target, false
	}
	switch rest[i].value {
	case "push":
		return "git push", target, true
	case "merge":
		return "git merge", target, true
	}
	return "", target, false
}

func ghDeliverySubcommand(rest []parsedWord) (string, bool) {
	i := 0
sub:
	for i < len(rest) {
		v := rest[i].value
		switch {
		case v == "--repo" || v == "-R":
			i += 2
		case strings.HasPrefix(v, "--repo=") || (strings.HasPrefix(v, "-R") && len(v) > 2):
			i++
		case v == "--hostname":
			i += 2
		case strings.HasPrefix(v, "--hostname="):
			i++
		default:
			break sub
		}
	}
	if i >= len(rest) || rest[i].value != "pr" {
		return "", false
	}
	i++
	// gh pr persistent flags may appear between "pr" and create/merge.
prsub:
	for i < len(rest) {
		v := rest[i].value
		switch {
		case v == "--repo" || v == "-R" || v == "--hostname":
			i += 2
		case strings.HasPrefix(v, "--repo=") || strings.HasPrefix(v, "--hostname=") || (strings.HasPrefix(v, "-R") && len(v) > 2):
			i++
		default:
			break prsub
		}
	}
	if i >= len(rest) {
		return "", false
	}
	switch rest[i].value {
	case "create":
		return "gh pr create", true
	case "merge":
		return "gh pr merge", true
	}
	return "", false
}

func fallbackRecognizeDeliveryCommands(command string) []DeliveryMatch {
	var matches []DeliveryMatch
	replacer := strings.NewReplacer(";", "\n", "&&", "\n", "||", "\n", "|", "\n", "$(", "\n", "`", "\n")
	for _, line := range strings.Split(replacer.Replace(command), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		words := make([]parsedWord, len(fields))
		for i, f := range fields {
			words[i] = parsedWord{value: strings.Trim(f, `'"`)}
		}
		c := headCursor(words)
		if c >= len(words) {
			continue
		}
		head := executableName(words[c].value)
		rest := words[c+1:]
		if head == "git" {
			if cmd, target, ok := gitDeliverySubcommand(rest); ok {
				matches = append(matches, DeliveryMatch{Command: cmd, ChangeDirs: target.changeDirs, GitDir: target.gitDir, WorkTree: target.workTree})
			}
		} else if head == "gh" {
			if cmd, ok := ghDeliverySubcommand(rest); ok {
				matches = append(matches, DeliveryMatch{Command: cmd})
			}
		}
	}
	return matches
}
