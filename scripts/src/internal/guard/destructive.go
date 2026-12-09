package guard

import (
	"path"
	"regexp"
	"strings"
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

type token struct {
	value    string
	raw      string
	operator bool
	index    int
}

var (
	separators = map[string]bool{
		";": true, "&&": true, "||": true, "|": true, "&": true, "\n": true, "(": true, ")": true,
	}

	reservedWords = map[string]bool{
		"then": true, "else": true, "elif": true, "do": true, "{": true, "!": true, "if": true, "while": true, "until": true,
	}

	wrappers = map[string]bool{
		"env": true, "sudo": true, "command": true, "exec": true, "nohup": true, "timeout": true, "xargs": true,
	}

	wrapperValueOptions = map[string]map[string]bool{
		"env":     {"-u": true, "--unset": true, "-C": true, "--chdir": true},
		"sudo":    {"-u": true, "-g": true, "-h": true, "-p": true, "-C": true, "-D": true, "--user": true, "--group": true, "--host": true, "--prompt": true, "--chdir": true},
		"timeout": {"-s": true, "--signal": true, "-k": true, "--kill-after": true},
		"xargs":   {"-n": true, "-I": true, "-P": true, "--max-args": true, "--replace": true, "--max-procs": true},
	}

	dataCommands = map[string]bool{
		"grep": true, "egrep": true, "fgrep": true, "rg": true, "ag": true, "ack": true,
		"echo": true, "printf": true, "cat": true, "head": true, "tail": true, "less": true, "more": true,
		"wc": true, "sort": true, "uniq": true, "cut": true, "tr": true, "jq": true, "diff": true,
		"ls": true, "file": true, "stat": true,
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

	envAssignRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*=`)
	heredocRe    = regexp.MustCompile(`<<-?\s*(?:'([A-Za-z_]\w*)'|"([A-Za-z_]\w*)"|([A-Za-z_]\w*))`)
	dbDropRe     = regexp.MustCompile(`(?i)\b(drop\s+(table|database|schema|index|view)|truncate\s+(table\s+)?\S+)`)
	dbDeleteNoWh = regexp.MustCompile(`(?i)\bdelete\s+from\s+\S+`)
	dbWhereRe    = regexp.MustCompile(`(?i)\bwhere\b`)
)

// blankHeredocs replaces literal heredoc bodies with spaces so prose inside heredocs is never parsed as shell commands.
func blankHeredocs(command string) string {
	lines := strings.Split(command, "\n")
	if len(lines) < 2 {
		return command
	}
	out := make([]string, len(lines))
	copy(out, lines)

	for i := 0; i < len(lines); i++ {
		m := heredocRe.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		delim := m[1]
		if delim == "" {
			delim = m[2]
		}
		if delim == "" {
			delim = m[3]
		}
		for j := i + 1; j < len(lines); j++ {
			trimmed := strings.TrimLeft(lines[j], "\t")
			if trimmed == delim {
				for k := i + 1; k < j; k++ {
					out[k] = strings.Repeat(" ", len(lines[k]))
				}
				i = j
				break
			}
		}
	}
	return strings.Join(out, "\n")
}

// tokenize splits a shell command into tokens while keeping quoted strings intact.
func tokenize(command string, blank bool) []token {
	if blank {
		command = blankHeredocs(command)
	}
	var tokens []token
	n := len(command)
	i := 0
	for i < n {
		c := command[i]
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if c == '\n' {
			tokens = append(tokens, token{value: "\n", raw: "\n", operator: true, index: i})
			i++
			continue
		}
		if (c == '&' && i+1 < n && command[i+1] == '&') || (c == '|' && i+1 < n && command[i+1] == '|') {
			op := command[i : i+2]
			tokens = append(tokens, token{value: op, raw: op, operator: true, index: i})
			i += 2
			continue
		}
		if c == ';' || c == '|' || c == '&' || c == '(' || c == ')' {
			op := command[i : i+1]
			tokens = append(tokens, token{value: op, raw: op, operator: true, index: i})
			i++
			continue
		}

		start := i
		var val strings.Builder
		for i < n {
			ch := command[i]
			if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == ';' || ch == '|' || ch == '&' || ch == '(' || ch == ')' {
				break
			}
			if ch == '\'' {
				i++
				for i < n && command[i] != '\'' {
					val.WriteByte(command[i])
					i++
				}
				if i < n {
					i++
				}
				continue
			}
			if ch == '"' {
				i++
				for i < n && command[i] != '"' {
					if command[i] == '\\' && i+1 < n {
						next := command[i+1]
						if next == '"' || next == '\\' || next == '$' || next == '`' {
							val.WriteByte(next)
							i += 2
							continue
						}
						if next == '\n' {
							i += 2
							continue
						}
					}
					val.WriteByte(command[i])
					i++
				}
				if i < n {
					i++
				}
				continue
			}
			if ch == '\\' && i+1 < n {
				val.WriteByte(command[i+1])
				i += 2
				continue
			}
			val.WriteByte(ch)
			i++
		}
		raw := command[start:i]
		tokens = append(tokens, token{value: val.String(), raw: raw, operator: false, index: start})
	}
	return tokens
}

func executableName(val string) string {
	return path.Base(strings.ReplaceAll(val, `\`, "/"))
}

func headCursor(seg []token) int {
	cursor := 0
	for cursor < len(seg) && seg[cursor].raw == seg[cursor].value && reservedWords[seg[cursor].value] {
		cursor++
	}
	for cursor < len(seg) {
		val := seg[cursor].value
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
		for cursor < len(seg) && strings.HasPrefix(seg[cursor].value, "-") {
			flag := seg[cursor].value
			cursor++
			if flag == "--" {
				break
			}
			if valOpts != nil && valOpts[flag] && cursor < len(seg) {
				cursor++
			}
		}
		if name == "timeout" && cursor < len(seg) {
			// Skip duration argument
			cursor++
		}
	}
	return cursor
}

func isReadOnlyVCSSegment(seg []token, cursor int, pipedInto bool) bool {
	if pipedInto || cursor != 0 || len(seg) == 0 {
		return false
	}
	name := seg[0].value
	if name != "git" && name != "gh" {
		return false
	}
	for _, t := range seg {
		if t.value != t.raw || strings.Contains(t.raw, "$") {
			return false
		}
	}
	if name == "gh" {
		if len(seg) < 3 {
			return false
		}
		sub, ok := readOnlyGH[seg[1].value]
		return ok && sub[seg[2].value]
	}
	idx := 1
	for idx < len(seg) {
		if seg[idx].value == "--no-pager" {
			idx++
		} else if seg[idx].value == "-C" && idx+1 < len(seg) {
			idx += 2
		} else {
			break
		}
	}
	if idx >= len(seg) {
		return false
	}
	return readOnlyGit[seg[idx].value]
}

// RecognizeDestructiveCommands parses a shell command into segments and detects
// recognizable destructive filesystem, git, and database operations.
func RecognizeDestructiveCommands(command string) []DestructiveMatch {
	tokens := tokenize(command, true)
	if len(tokens) == 0 {
		return nil
	}

	type segment struct {
		tokens    []token
		pipedInto bool
	}

	var segments []segment
	var cur []token
	pipedInto := false
	for _, tok := range tokens {
		if tok.operator {
			if len(cur) > 0 {
				segments = append(segments, segment{tokens: cur, pipedInto: pipedInto})
				cur = nil
			}
			pipedInto = tok.value == "|"
			continue
		}
		cur = append(cur, tok)
	}
	if len(cur) > 0 {
		segments = append(segments, segment{tokens: cur, pipedInto: pipedInto})
	}

	// If every segment head is a pure data/inert/read-only VCS command, exempt the line.
	allSafeData := len(segments) > 0
	for _, seg := range segments {
		c := headCursor(seg.tokens)
		if c >= len(seg.tokens) {
			continue
		}
		head := executableName(seg.tokens[c].value)
		if !dataCommands[head] && !inertCommands[head] && !isReadOnlyVCSSegment(seg.tokens, c, seg.pipedInto) {
			allSafeData = false
			break
		}
	}
	if allSafeData {
		return nil
	}

	var matches []DestructiveMatch
	for _, seg := range segments {
		c := headCursor(seg.tokens)
		if c >= len(seg.tokens) {
			continue
		}
		headTok := seg.tokens[c]
		head := executableName(headTok.value)
		args := seg.tokens[c+1:]

		if dataCommands[head] || inertCommands[head] || isReadOnlyVCSSegment(seg.tokens, c, seg.pipedInto) {
			continue
		}

		// 1. Filesystem destruction
		if m, ok := detectFilesystemDestruction(head, headTok.index, args); ok {
			matches = append(matches, m)
			continue
		}

		// 2. Git destruction
		if head == "git" {
			if m, ok := detectGitDestruction(headTok.index, args); ok {
				matches = append(matches, m)
				continue
			}
		}

		// 3. Database destruction (direct SQL CLI invocation or embedded SQL argument)
		if m, ok := detectDatabaseDestruction(head, headTok.index, args); ok {
			matches = append(matches, m)
			continue
		}

		// 4. Shell sub-invocations like `sh -c "..."` or `bash -c "..."`
		if head == "sh" || head == "bash" || head == "zsh" {
			for i := 0; i < len(args)-1; i++ {
				if args[i].value == "-c" || args[i].value == "-lc" {
					nested := RecognizeDestructiveCommands(args[i+1].value)
					matches = append(matches, nested...)
				}
			}
		}
	}

	return matches
}

func detectFilesystemDestruction(head string, idx int, args []token) (DestructiveMatch, bool) {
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

func detectGitDestruction(idx int, args []token) (DestructiveMatch, bool) {
	// Skip global git flags like -C <dir>, -c k=v, --no-pager, --git-dir=...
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

func detectDatabaseDestruction(head string, idx int, args []token) (DestructiveMatch, bool) {
	sqlClients := map[string]bool{
		"psql": true, "mysql": true, "mariadb": true, "sqlite3": true, "sqlcmd": true, "mongosh": true, "redis-cli": true,
	}
	if !sqlClients[head] {
		return DestructiveMatch{}, false
	}
	if head == "redis-cli" {
		for _, a := range args {
			upper := strings.ToUpper(a.value)
			if upper == "FLUSHALL" || upper == "FLUSHDB" {
				return DestructiveMatch{Kind: KindDatabase, Reason: "redis " + upper, Index: idx}, true
			}
		}
		return DestructiveMatch{}, false
	}
	joined := make([]string, 0, len(args))
	for _, a := range args {
		joined = append(joined, a.value)
	}
	full := strings.Join(joined, " ")
	if dbDropRe.MatchString(full) {
		return DestructiveMatch{Kind: KindDatabase, Reason: "destructive SQL DROP/TRUNCATE statement", Index: idx}, true
	}
	if dbDeleteNoWh.MatchString(full) && !dbWhereRe.MatchString(full) {
		return DestructiveMatch{Kind: KindDatabase, Reason: "unbounded SQL DELETE FROM without WHERE", Index: idx}, true
	}
	return DestructiveMatch{}, false
}
