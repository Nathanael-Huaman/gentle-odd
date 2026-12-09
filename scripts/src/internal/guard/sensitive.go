package guard

import (
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Ported directly from Gentleman-Programming/gentle-shell lib/sensitive-paths.ts.
var (
	envPathPattern      = regexp.MustCompile(`(^|/)\.env($|[./_-])`)
	envFileNamePattern  = regexp.MustCompile(`(^|/)\.env([._-][^/]*)?$`)
	sshDirectoryPattern = regexp.MustCompile(`(^|/)\.ssh(/|$)`)

	sensitivePathPatterns = []*regexp.Regexp{
		sshDirectoryPattern,
		regexp.MustCompile(`(^|/)\.credentials(/|$)`),
		regexp.MustCompile(`(^|/)library/keychains(/|$)`),
		regexp.MustCompile(`(^|/)\.aws/credentials$`),
		regexp.MustCompile(`(^|/)\.config/gh/hosts\.ya?ml$`),
		regexp.MustCompile(`(^|/)secrets(/|$)`),
		envPathPattern,
		regexp.MustCompile(`(^|/)\.(envrc|netrc)($|/)`),
		regexp.MustCompile(`(^|/)auth\.json$`),
		regexp.MustCompile(`\.(pem|key|p12|pfx)$`),
	}
)

// NormalizePath normalizes a file path to lowercase with forward slashes.
func NormalizePath(p string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
}

// MatchesSensitivePathPattern checks a path already normalized to lowercase with forward slashes.
func MatchesSensitivePathPattern(normalized string) bool {
	for _, pat := range sensitivePathPatterns {
		if pat.MatchString(normalized) {
			return true
		}
	}
	return false
}

// IsSensitivePath returns true if a raw path matches any sensitive-path policy rule.
func IsSensitivePath(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	return MatchesSensitivePathPattern(NormalizePath(p))
}

// IsEnvFilePath returns true when the final component is an env file name and no other pattern denies it.
func IsEnvFilePath(normalized string) bool {
	if !envFileNamePattern.MatchString(normalized) {
		return false
	}
	for _, pat := range sensitivePathPatterns {
		if pat != envPathPattern && pat.MatchString(normalized) {
			return false
		}
	}
	return true
}

func checkSensitiveCandidate(rawVal string) (string, bool) {
	if rawVal == "" {
		return "", false
	}
	candidate := rawVal
	if idx := strings.IndexByte(candidate, '='); idx > 0 && strings.HasPrefix(candidate, "-") {
		candidate = candidate[idx+1:]
	}
	if strings.HasPrefix(candidate, "-") {
		return "", false
	}
	candidate = strings.TrimPrefix(candidate, "~")
	if IsSensitivePath(candidate) {
		return rawVal, true
	}
	return "", false
}

func partsHaveBraceExp(parts []syntax.WordPart) bool {
	for _, p := range parts {
		if b, ok := p.(*syntax.BraceExp); ok && !b.Sequence && len(b.Elems) > 0 {
			return true
		}
	}
	return false
}

func evalWordPartsFirst(parts []syntax.WordPart, quoted bool) string {
	var b strings.Builder
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if quoted {
				b.WriteString(unescapeDblQuotedLit(p.Value))
			} else {
				b.WriteString(unescapeUnquotedLit(p.Value))
			}
		case *syntax.SglQuoted:
			if p.Dollar {
				b.WriteString(unescapeANSIC(p.Value))
			} else {
				b.WriteString(p.Value)
			}
		case *syntax.DblQuoted:
			b.WriteString(evalWordPartsFirst(p.Parts, true))
		case *syntax.BraceExp:
			if !p.Sequence && len(p.Elems) > 0 {
				if p.Elems[0] != nil {
					b.WriteString(evalWordPartsFirst(p.Elems[0].Parts, quoted))
				}
			} else {
				b.WriteString(printNode(p))
			}
		default:
			b.WriteString(printNode(p))
		}
	}
	return b.String()
}

// checkWordSensitive inspects every brace-expanded variant of w in O(N) without a 64-item cap.
func checkWordSensitive(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	var found string
	budget := 4096
	var walk func(parts []syntax.WordPart, quoted bool, prefix string, suffix []syntax.WordPart, trailingFixed string)
	walk = func(parts []syntax.WordPart, quoted bool, prefix string, suffix []syntax.WordPart, trailingFixed string) {
		if found != "" {
			return
		}
		cur := prefix
		for idx, part := range parts {
			switch p := part.(type) {
			case *syntax.Lit:
				if quoted {
					cur += unescapeDblQuotedLit(p.Value)
				} else {
					cur += unescapeUnquotedLit(p.Value)
				}
			case *syntax.SglQuoted:
				if p.Dollar {
					cur += unescapeANSIC(p.Value)
				} else {
					cur += p.Value
				}
			case *syntax.DblQuoted:
				cur += evalWordPartsFirst(p.Parts, true)
			case *syntax.BraceExp:
				if !p.Sequence && len(p.Elems) > 0 {
					rest := make([]syntax.WordPart, 0, len(parts)-idx-1+len(suffix))
					rest = append(rest, parts[idx+1:]...)
					rest = append(rest, suffix...)
					restHasBrace := partsHaveBraceExp(rest)
					var repSuffix string
					if restHasBrace {
						repSuffix = evalWordPartsFirst(rest, quoted) + trailingFixed
					}
					for ei, elem := range p.Elems {
						if found != "" {
							return
						}
						var elemParts []syntax.WordPart
						if elem != nil {
							elemParts = elem.Parts
						}
						if restHasBrace && ei > 0 && budget <= 0 {
							walk(elemParts, quoted, cur, nil, repSuffix)
							continue
						}
						if restHasBrace {
							budget--
						}
						walk(elemParts, quoted, cur, rest, trailingFixed)
					}
					return
				}
				cur += printNode(p)
			default:
				cur += printNode(p)
			}
		}
		if len(suffix) > 0 {
			walk(suffix, quoted, cur, nil, trailingFixed)
			return
		}
		if sens, ok := checkSensitiveCandidate(cur + trailingFixed); ok {
			found = sens
		}
	}
	walk(w.Parts, false, "", nil, "")
	if found != "" {
		return found, true
	}
	return "", false
}

// FindSensitivePathInCommand walks the parsed POSIX/Bash AST (falling back to conservative
// token splitting on malformed syntax) and inspects command arguments, redirections,
// variable assignments, arrays, parameter-expansion defaults, loop items,
// executable heredocs, and command/process substitutions for sensitive paths.
func FindSensitivePathInCommand(command string) (string, bool) {
	if strings.TrimSpace(command) == "" {
		return "", false
	}
	file, err := parseShellAST(command)
	if err != nil {
		return fallbackFindSensitivePathInCommand(command)
	}

	var found string
	checkedHdocs := make(map[*syntax.Redirect]bool)
	hdocAnalysis := analyzeHdocFile(file)

	syntax.Walk(file, func(node syntax.Node) bool {
		if found != "" || node == nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.Redirect:
			if n.Op == syntax.Hdoc || n.Op == syntax.DashHdoc || n.Op == syntax.WordHdoc {
				if !checkedHdocs[n] {
					checkedHdocs[n] = true
					if !hdocAnalysis.shouldSkipRedirect(n) {
						for _, body := range redirectBodyTexts(n) {
							if sens, ok := FindSensitivePathInCommand(stripSQLLinePrefixes(body)); ok {
								found = sens
								return false
							}
						}
					}
				}
			} else if n.Word != nil {
				if sens, ok := checkWordSensitive(n.Word); ok {
					found = sens
					return false
				}
			}
		case *syntax.ParamExp:
			if n.Exp != nil && n.Exp.Word != nil {
				if sens, ok := checkWordSensitive(n.Exp.Word); ok {
					found = sens
					return false
				}
			}
			if n.Repl != nil {
				if n.Repl.Orig != nil {
					if sens, ok := checkWordSensitive(n.Repl.Orig); ok {
						found = sens
						return false
					}
				}
				if n.Repl.With != nil {
					if sens, ok := checkWordSensitive(n.Repl.With); ok {
						found = sens
						return false
					}
				}
			}
		case *syntax.Assign:
			if n.Value != nil {
				if sens, ok := checkWordSensitive(n.Value); ok {
					found = sens
					return false
				}
			}
			if n.Array != nil {
				for _, elem := range n.Array.Elems {
					if elem != nil && elem.Value != nil {
						if sens, ok := checkWordSensitive(elem.Value); ok {
							found = sens
							return false
						}
					}
				}
			}
		case *syntax.WordIter:
			for _, item := range n.Items {
				if sens, ok := checkWordSensitive(item); ok {
					found = sens
					return false
				}
			}
		case *syntax.CallExpr:
			for _, argWord := range n.Args {
				if sens, ok := checkWordSensitive(argWord); ok {
					found = sens
					return false
				}
			}
			perArg := expandCallArgsPerPos(n.Args)
			if !hasMultiVariantArg(perArg) {
				args := make([]parsedWord, len(perArg))
				for i, vs := range perArg {
					args[i] = vs[0]
				}
				for _, payload := range envSplitStringPayloads(args) {
					if sens, ok := FindSensitivePathInCommand(payload); ok {
						found = sens
						return false
					}
				}
				c := headCursor(args)
				if c < len(args) {
					head := executableName(args[c].value)
					rest := args[c+1:]
					if shellWrappers[head] {
						if payload, ok := shellDashCPayload(rest); ok {
							if sens, ok := FindSensitivePathInCommand(payload); ok {
								found = sens
								return false
							}
						}
					}
					if head == "eval" && len(rest) > 0 {
						joined := make([]string, len(rest))
						for i, a := range rest {
							joined[i] = a.value
						}
						if sens, ok := FindSensitivePathInCommand(strings.Join(joined, " ")); ok {
							found = sens
							return false
						}
					}
				}
			} else {
				for _, payload := range collectShellAndEvalPayloadsPerArg(perArg) {
					if sens, ok := FindSensitivePathInCommand(payload); ok {
						found = sens
						return false
					}
				}
			}
		}
		return true
	})

	if found != "" {
		return found, true
	}
	return "", false
}

func fallbackFindSensitivePathInCommand(command string) (string, bool) {
	replacer := strings.NewReplacer(
		"<", " ", ">", " ", ";", " ", "|", " ", "&", " ",
		"(", " ", ")", " ", "'", " ", "\"", " ", "`", " ", "\n", " ", "\t", " ",
	)
	for _, field := range strings.Fields(replacer.Replace(command)) {
		if sens, ok := checkSensitiveCandidate(field); ok {
			return sens, true
		}
	}
	return "", false
}
