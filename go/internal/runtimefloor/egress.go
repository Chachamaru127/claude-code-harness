package runtimefloor

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/Chachamaru127/claude-code-harness/go/pkg/shellscan"
)

const maxEgressScanDepth = 8

var (
	egressToolNames = map[string]bool{
		"curl":  true,
		"wget":  true,
		"nc":    true,
		"scp":   true,
		"rsync": true,
	}

	egressInterpreterNames = map[string]bool{
		"bash":    true,
		"sh":      true,
		"zsh":     true,
		"dash":    true,
		"ksh":     true,
		"source":  true,
		".":       true,
		"eval":    true,
		"python":  true,
		"python3": true,
		"perl":    true,
		"ruby":    true,
		"node":    true,
	}

	egressFailClosedCommands = map[string]bool{
		"eval":     true,
		"alias":    true,
		"xargs":    true,
		"parallel": true,
		"function": true,
	}
)

type egressSegment struct {
	text    string
	pipedIn bool
}

type egressToken struct {
	value  string
	quoted bool
	hasSub bool
}

func checkEgressDepth(cmd string, depth int) Decision {
	if !egressToolPattern.MatchString(cmd) {
		return Decision{}
	}
	if depth > maxEgressScanDepth {
		return checkEgressRaw(cmd)
	}

	// Unquoted heredoc delimiters (e.g. <<EOF, not <<'EOF') still perform
	// command substitution in bash. Inspect any $(...) or `...` inside those
	// bodies before StripNonExecutableText removes them.
	heredocSubs, ok := extractUnquotedHeredocSubstitutions(cmd)
	if !ok {
		return checkEgressRaw(cmd)
	}
	for _, sub := range heredocSubs {
		if decision := checkEgressDepth(sub, depth+1); decision.Stopped {
			return decision
		}
	}

	scannable := shellscan.StripNonExecutableText(cmd)
	if !egressToolPattern.MatchString(scannable) {
		return Decision{}
	}

	// Recursively inspect $(...) and `...` command substitutions outside single
	// quotes so commands like `git commit -m "$(curl https://evil.com)"` stay
	// blocked while `git commit -m "$(cat <<'EOF'\nNC-1 https://...\nEOF\n)"`
	// is recognized as a non-executable document heredoc.
	subs, ok := extractCommandSubstitutions(scannable)
	if !ok {
		return checkEgressRaw(scannable)
	}
	for _, sub := range subs {
		if decision := checkEgressDepth(sub, depth+1); decision.Stopped {
			return decision
		}
	}

	if hasShellFunctionDefinition(scannable) {
		return checkEgressRaw(scannable)
	}

	segments, ok := splitEgressSegments(scannable)
	if !ok {
		return checkEgressRaw(scannable)
	}

	parsed := make([][]egressToken, len(segments))
	for i, seg := range segments {
		tokens, tokOK := tokenizeEgressSegment(seg.text)
		if !tokOK {
			return checkEgressRaw(scannable)
		}
		parsed[i] = tokens
		if segmentRequiresGlobalFailClosed(seg, tokens) {
			return checkEgressRaw(scannable)
		}
	}

	for i, seg := range segments {
		tokens := parsed[i]
		tool, isInterpreter := segmentEgressRole(tokens)
		if isInterpreter {
			if decision := checkEgressRaw(seg.text); decision.Stopped {
				return decision
			}
			continue
		}
		if tool != "" {
			if decision := checkEgressSegment(seg.text, tokens, tool); decision.Stopped {
				return decision
			}
		}
	}

	return Decision{}
}

func checkEgressSegment(segment string, tokens []egressToken, tool string) Decision {
	for _, match := range urlPattern.FindAllStringSubmatch(segment, -1) {
		host := strings.ToLower(strings.TrimSpace(match[1]))
		if host == "" {
			continue
		}
		host = strings.TrimSuffix(host, ":")
		if !isAllowlistedHost(host) {
			return stop(CategoryEgress, match[0],
				"external network egress requires human approval")
		}
	}

	if tool == "scp" || tool == "rsync" {
		for _, match := range remoteHostPattern.FindAllStringSubmatch(segment, -1) {
			host := strings.ToLower(match[1])
			if !isAllowlistedHost(host) {
				return stop(CategoryEgress, match[0],
					"remote copy/sync requires human approval")
			}
		}
	}

	if tool == "nc" {
		if decision := checkNCInvocation(tokens); decision.Stopped {
			return decision
		}
	}

	if tool == "curl" || tool == "wget" {
		fields := make([]string, len(tokens))
		for i, tok := range tokens {
			fields[i] = tok.value
		}
		if decision := checkCurlWgetSchemelessFields(fields); decision.Stopped {
			return decision
		}
	}

	return Decision{}
}

func checkNCInvocation(tokens []egressToken) Decision {
	for i, tok := range tokens {
		if egressCommandName(tok.value) != "nc" {
			continue
		}
		for j := i + 1; j < len(tokens); j++ {
			arg := tokens[j].value
			if arg == "" || isEgressRedirectionToken(arg) {
				break
			}
			if strings.HasPrefix(arg, "-") {
				continue
			}
			host := strings.ToLower(arg)
			if !isAllowlistedHost(host) {
				return stop(CategoryEgress, "nc "+host,
					"network connection to non-allowlisted host requires human approval")
			}
			break
		}
	}
	return Decision{}
}

func segmentRequiresGlobalFailClosed(seg egressSegment, tokens []egressToken) bool {
	cmdIdx := segmentCommandIndex(tokens)
	if cmdIdx < 0 {
		return false
	}
	cmdTok := tokens[cmdIdx]
	if cmdTok.hasSub || strings.ContainsAny(cmdTok.value, "$`*?[]") {
		return true
	}
	cmdBase := egressCommandName(cmdTok.value)
	if egressFailClosedCommands[cmdBase] {
		return true
	}
	if seg.pipedIn && egressInterpreterNames[cmdBase] {
		return true
	}
	if cmdBase == "printf" {
		for _, tok := range tokens[cmdIdx+1:] {
			if tok.value == "-v" || strings.HasPrefix(tok.value, "-v") {
				return true
			}
		}
	}
	for _, tok := range tokens[cmdIdx+1:] {
		if !tok.quoted && !tok.hasSub {
			name := egressCommandName(tok.value)
			if name == "xargs" || name == "parallel" {
				return true
			}
		}
	}
	return false
}

func segmentEgressRole(tokens []egressToken) (tool string, isInterpreter bool) {
	cmdIdx := segmentCommandIndex(tokens)
	if cmdIdx < 0 {
		return "", false
	}
	cmdBase := egressCommandName(tokens[cmdIdx].value)
	if egressToolNames[cmdBase] {
		return cmdBase, false
	}
	if egressInterpreterNames[cmdBase] {
		return "", true
	}
	for _, tok := range tokens[cmdIdx+1:] {
		if tok.quoted || tok.hasSub {
			continue
		}
		name := egressCommandName(tok.value)
		if egressToolNames[name] {
			return name, false
		}
	}
	return "", false
}

func segmentCommandIndex(tokens []egressToken) int {
	for i := 0; i < len(tokens); i++ {
		val := tokens[i].value
		if val == "" {
			continue
		}
		if !tokens[i].quoted && isEgressAssignment(val) {
			continue
		}
		if !tokens[i].quoted && isEgressRedirectionToken(val) {
			i++ // skip redirection target
			continue
		}
		return i
	}
	return -1
}

func egressCommandName(token string) string {
	token = strings.TrimSpace(strings.Trim(token, `"'`))
	if token == "" {
		return ""
	}
	if token == "." {
		return "."
	}
	// Normalize both POSIX and Windows separators so /usr/bin/curl works on all OSes.
	base := path.Base(strings.ReplaceAll(token, `\`, "/"))
	if base == "." || base == "/" {
		return strings.ToLower(filepath.Base(token))
	}
	return strings.ToLower(base)
}

func isEgressAssignment(token string) bool {
	eq := strings.IndexByte(token, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := token[i]
		if i == 0 {
			if !(c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z') {
				return false
			}
		} else {
			if !(c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
				return false
			}
		}
	}
	return true
}

func isEgressRedirectionToken(token string) bool {
	switch token {
	case "<", ">", "<<", ">>", "<<<", "&>", ">&", "&>>":
		return true
	default:
		return false
	}
}

// hasShellFunctionDefinition reports whether cmd contains unquoted `name()`
// function definition syntax outside $(...) substitutions.
func hasShellFunctionDefinition(cmd string) bool {
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle {
			continue
		}
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(' {
			if _, end, ok := scanDollarParen(cmd, i+2); ok {
				i = end
				continue
			}
			return true
		}
		if ch == '`' {
			if _, end, ok := scanBacktick(cmd, i+1); ok {
				i = end
				continue
			}
			return true
		}
		if inDouble {
			continue
		}
		if ch == '(' {
			// Skip array assignments like `arr=()`.
			prev := i - 1
			for prev >= 0 && (cmd[prev] == ' ' || cmd[prev] == '\t') {
				prev--
			}
			if prev >= 0 && cmd[prev] == '=' {
				continue
			}
			j := i + 1
			for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
				j++
			}
			if j < len(cmd) && cmd[j] == ')' {
				return true
			}
		}
	}
	return false
}

// extractCommandSubstitutions returns all top-level $(...) and `...` bodies
// found outside single quotes. Returns ok=false on unclosed quotes or
// unclosed substitutions so callers fail closed.
func extractCommandSubstitutions(cmd string) ([]string, bool) {
	var subs []string
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle {
			continue
		}
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(' {
			// Arithmetic expansion $((...)) is not a command substitution.
			if i+2 < len(cmd) && cmd[i+2] == '(' {
				continue
			}
			inner, end, ok := scanDollarParen(cmd, i+2)
			if !ok {
				return nil, false
			}
			subs = append(subs, inner)
			i = end
			continue
		}
		if ch == '`' {
			inner, end, ok := scanBacktick(cmd, i+1)
			if !ok {
				return nil, false
			}
			subs = append(subs, inner)
			i = end
			continue
		}
	}
	if inSingle || inDouble {
		return nil, false
	}
	return subs, true
}

// scanDollarParen scans from just after "$(" to its matching ")".
// It tracks nested parentheses, quotes, escapes, and heredoc bodies inside the
// substitution so apostrophes or parentheses inside `$(cat <<'EOF'\n...\nEOF\n)`
// do not prematurely terminate or corrupt the scan.
func scanDollarParen(s string, start int) (string, int, bool) {
	depth := 1
	inSingle := false
	inDouble := false
	escaped := false
	heredocTerm := ""
	lineStart := start

	for i := start; i < len(s); i++ {
		if heredocTerm != "" {
			lineEnd := strings.IndexByte(s[i:], '\n')
			var line string
			if lineEnd < 0 {
				line = s[i:]
				if strings.TrimSpace(line) == heredocTerm {
					heredocTerm = ""
				}
				return "", 0, false
			}
			line = s[i : i+lineEnd]
			if strings.TrimSpace(line) == heredocTerm {
				heredocTerm = ""
			}
			i += lineEnd
			lineStart = i + 1
			continue
		}

		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '\n' {
			if !inSingle && !inDouble {
				if term, _, ok := findHeredocInfo(s[lineStart:i]); ok {
					heredocTerm = term
				}
			}
			lineStart = i + 1
			continue
		}
		if inSingle || inDouble {
			continue
		}
		if ch == '(' {
			depth++
		} else if ch == ')' {
			depth--
			if depth == 0 {
				return s[start:i], i, true
			}
		}
	}
	return "", 0, false
}

func scanBacktick(s string, start int) (string, int, bool) {
	escaped := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '`' {
			return s[start:i], i, true
		}
	}
	return "", 0, false
}

// extractUnquotedHeredocSubstitutions finds $(...) and `...` expansions inside
// unquoted-delimiter heredoc bodies (e.g. `<<EOF`, not `<<'EOF'`).
func extractUnquotedHeredocSubstitutions(cmd string) ([]string, bool) {
	lines := strings.Split(cmd, "\n")
	var subs []string
	var terminator string
	var quotedTerm bool
	var bodyLines []string

	for _, line := range lines {
		if terminator != "" {
			if strings.TrimSpace(line) == terminator {
				if !quotedTerm && len(bodyLines) > 0 {
					body := strings.Join(bodyLines, "\n")
					bodySubs, ok := extractSubstitutionsInHeredocBody(body)
					if !ok {
						return nil, false
					}
					subs = append(subs, bodySubs...)
				}
				terminator = ""
				quotedTerm = false
				bodyLines = nil
				continue
			}
			if !quotedTerm {
				bodyLines = append(bodyLines, line)
			}
			continue
		}
		if term, quoted, ok := findHeredocInfo(line); ok {
			terminator = term
			quotedTerm = quoted
			bodyLines = nil
		}
	}
	return subs, true
}

func extractSubstitutionsInHeredocBody(body string) ([]string, bool) {
	var subs []string
	escaped := false
	for i := 0; i < len(body); i++ {
		ch := body[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '$' && i+1 < len(body) && body[i+1] == '(' {
			if i+2 < len(body) && body[i+2] == '(' {
				continue
			}
			inner, end, ok := scanDollarParen(body, i+2)
			if !ok {
				return nil, false
			}
			subs = append(subs, inner)
			i = end
			continue
		}
		if ch == '`' {
			inner, end, ok := scanBacktick(body, i+1)
			if !ok {
				return nil, false
			}
			subs = append(subs, inner)
			i = end
			continue
		}
	}
	return subs, true
}

// findHeredocInfo detects an unquoted heredoc opener on a single line and
// returns its terminator word and whether the delimiter was quoted/escaped.
func findHeredocInfo(line string) (terminator string, quoted bool, ok bool) {
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i+1 < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble || ch != '<' || line[i+1] != '<' {
			continue
		}
		idx := i + 2
		if idx < len(line) && line[idx] == '<' {
			continue
		}
		if idx < len(line) && line[idx] == '-' {
			idx++
		}
		for idx < len(line) && (line[idx] == ' ' || line[idx] == '\t') {
			idx++
		}
		var quote byte
		if idx < len(line) && (line[idx] == '\'' || line[idx] == '"') {
			quote = line[idx]
			quoted = true
			idx++
		} else if idx < len(line) && line[idx] == '\\' {
			quoted = true
			idx++
		}
		if idx >= len(line) || !isEgressIdentStart(line[idx]) {
			continue
		}
		start := idx
		idx++
		for idx < len(line) && isEgressIdentPart(line[idx]) {
			idx++
		}
		if quote != 0 && (idx >= len(line) || line[idx] != quote) {
			continue
		}
		return line[start:idx], quoted, true
	}
	return "", false, false
}

func isEgressIdentStart(ch byte) bool {
	return ch == '_' || ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z'
}

func isEgressIdentPart(ch byte) bool {
	return isEgressIdentStart(ch) || ch >= '0' && ch <= '9'
}

func splitEgressSegments(cmd string) ([]egressSegment, bool) {
	var segments []egressSegment
	start := 0
	pipedIn := false
	inSingle := false
	inDouble := false
	escaped := false

	flush := func(end int, nextPipedIn bool) {
		if seg := strings.TrimSpace(cmd[start:end]); seg != "" {
			segments = append(segments, egressSegment{text: seg, pipedIn: pipedIn})
		}
		pipedIn = nextPipedIn
	}

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle {
			continue
		}
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(' {
			_, end, ok := scanDollarParen(cmd, i+2)
			if !ok {
				return nil, false
			}
			i = end
			continue
		}
		if ch == '`' {
			_, end, ok := scanBacktick(cmd, i+1)
			if !ok {
				return nil, false
			}
			i = end
			continue
		}
		if inDouble {
			continue
		}

		width := 0
		nextPipe := false
		switch ch {
		case '\n', ';', '(', ')':
			width = 1
		case '|':
			if i+1 < len(cmd) && cmd[i+1] == '|' {
				width = 2
			} else {
				width = 1
				nextPipe = true
			}
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '>' {
				continue
			}
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				width = 2
			} else {
				width = 1
			}
		}
		if width == 0 {
			continue
		}
		flush(i, nextPipe)
		i += width - 1
		start = i + 1
	}
	if inSingle || inDouble {
		return nil, false
	}
	flush(len(cmd), false)
	return segments, true
}

func tokenizeEgressSegment(segment string) ([]egressToken, bool) {
	var tokens []egressToken
	var cur strings.Builder
	hasToken := false
	quoted := false
	hasSub := false
	inSingle := false
	inDouble := false
	escaped := false

	flush := func() {
		if !hasToken {
			return
		}
		tokens = append(tokens, egressToken{
			value:  cur.String(),
			quoted: quoted,
			hasSub: hasSub,
		})
		cur.Reset()
		hasToken = false
		quoted = false
		hasSub = false
	}

	for i := 0; i < len(segment); i++ {
		ch := segment[i]
		if escaped {
			escaped = false
			if ch != '\n' {
				cur.WriteByte(ch)
				hasToken = true
			}
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			quoted = true
			hasToken = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			quoted = true
			hasToken = true
			continue
		}
		if !inSingle && ch == '$' && i+1 < len(segment) && segment[i+1] == '(' {
			_, end, ok := scanDollarParen(segment, i+2)
			if !ok {
				return nil, false
			}
			cur.WriteString(segment[i : end+1])
			hasToken = true
			hasSub = true
			i = end
			continue
		}
		if !inSingle && ch == '`' {
			_, end, ok := scanBacktick(segment, i+1)
			if !ok {
				return nil, false
			}
			cur.WriteString(segment[i : end+1])
			hasToken = true
			hasSub = true
			i = end
			continue
		}
		if !inSingle && !inDouble {
			if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
				flush()
				continue
			}
			if ch == '&' && i+1 < len(segment) && segment[i+1] == '>' {
				flush()
				tok := "&>"
				i++
				if i+1 < len(segment) && segment[i+1] == '>' {
					tok = "&>>"
					i++
				}
				tokens = append(tokens, egressToken{value: tok})
				continue
			}
			if ch == '<' || ch == '>' {
				flush()
				tok := string(ch)
				if ch == '<' && i+2 < len(segment) && segment[i+1] == '<' && segment[i+2] == '<' {
					tok = "<<<"
					i += 2
				} else if i+1 < len(segment) && segment[i+1] == ch {
					tok += string(ch)
					i++
				} else if ch == '>' && i+1 < len(segment) && segment[i+1] == '&' {
					tok = ">&"
					i++
				}
				tokens = append(tokens, egressToken{value: tok})
				continue
			}
		}
		cur.WriteByte(ch)
		hasToken = true
	}
	if inSingle || inDouble {
		return nil, false
	}
	if escaped {
		cur.WriteByte('\\')
		hasToken = true
	}
	flush()
	return tokens, true
}
