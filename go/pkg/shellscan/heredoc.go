package shellscan

import "strings"

// heredoc describes one heredoc operator found on an opener line.
type heredoc struct {
	terminator string
	// quoted reports a quoted or backslash-escaped delimiter ('EOF', "EOF",
	// \EOF, E'O'F). The shell expands the body of an unquoted heredoc, so
	// command substitutions inside it still run; a quoted body is inert text.
	quoted bool
	// stripTabs reports the "<<-" operator, which strips leading tab
	// characters (not spaces) from the terminator line.
	stripTabs bool
}

// StripNonExecutableText removes line comments and document heredoc bodies.
// A heredoc body is retained when an interpreter command appears on its opener
// line, including a downstream pipeline such as "cat <<EOF | bash".
func StripNonExecutableText(command string) string {
	return StripDocumentText(command, openerRunsInterpreter)
}

// StripDocumentText removes line comments and heredoc bodies that keepBody
// declines to keep. keepBody receives the opener line (the line holding the
// "<<" operators) and reports whether the shell may execute the body, for
// example because a downstream command reads it as a program.
//
// Dropping is not blind. The body of a heredoc whose delimiter is unquoted is
// expanded by the shell, so each command substitution found in a dropped body
// is emitted as a line of its own. If such a body cannot be scanned it is kept
// whole. Here-strings (<<<) never open a heredoc, several heredocs may share
// one opener line, and their bodies are consumed in order. Malformed heredoc
// openers are left intact rather than dropping subsequent lines.
func StripDocumentText(command string, keepBody func(opener string) bool) string {
	lines := strings.Split(command, "\n")
	out := make([]string, 0, len(lines))
	var pending []heredoc
	var keep bool
	var body []string
	var outerSingle, outerDouble bool
	var bodySingle, bodyDouble bool

	for _, line := range lines {
		if len(pending) > 0 {
			if matchesHeredocTerminator(line, pending[0]) {
				if !keep && !pending[0].quoted {
					out = append(out, substitutionLines(body)...)
				}
				pending = pending[1:]
				body = nil
				bodySingle, bodyDouble = false, false
				continue
			}
			switch {
			case keep:
				stripped, nextSingle, nextDouble := stripLineComment(line, bodySingle, bodyDouble)
				bodySingle, bodyDouble = nextSingle, nextDouble
				out = append(out, stripped)
			case !pending[0].quoted:
				body = append(body, line)
			}
			continue
		}

		insideQuote := outerSingle || outerDouble
		stripped, nextSingle, nextDouble := stripLineComment(line, outerSingle, outerDouble)
		outerSingle, outerDouble = nextSingle, nextDouble
		// A line that starts inside a multi-line quoted string is text of that
		// string, so a "<<" on it opens nothing. Reading it as a heredoc would
		// swallow the real commands that follow the closing quote.
		if !insideQuote {
			if found, ok := findHeredocs(stripped); ok && len(found) > 0 {
				pending = found
				keep = keepBody(stripped)
			}
		}
		out = append(out, stripped)
	}
	// An unterminated heredoc runs to the end of the command.
	if len(pending) > 0 && !keep && !pending[0].quoted {
		out = append(out, substitutionLines(body)...)
	}
	return strings.Join(out, "\n")
}

// matchesHeredocTerminator reports whether line closes h according to POSIX /
// Bash rules: "<<" requires an exact line match (ignoring a trailing CR), while
// "<<-" strips leading tab characters only (never spaces).
func matchesHeredocTerminator(line string, h heredoc) bool {
	line = strings.TrimSuffix(line, "\r")
	if h.stripTabs {
		line = strings.TrimLeft(line, "\t")
	}
	return line == h.terminator
}

// substitutionLines returns what a dropped, unquoted heredoc body can still
// execute: its command substitutions. An unscannable body is returned whole.
func substitutionLines(body []string) []string {
	if len(body) == 0 {
		return nil
	}
	subs, ok := commandSubstitutions(strings.Join(body, "\n"), false)
	if !ok {
		return body
	}
	return subs
}

// findHeredocs returns the heredoc operators on one line, in order. A here
// string (<<<) is not a heredoc and is skipped whole. ok is false when a "<<"
// operator has a malformed or unclosed delimiter so callers stay conservative.
func findHeredocs(line string) ([]heredoc, bool) {
	var found []heredoc
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i+1 < len(line); i++ {
		char := line[i]
		if escaped {
			escaped = false
			continue
		}
		if char == '\\' && !inSingle {
			escaped = true
			continue
		}
		if char == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if char == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble || char != '<' || line[i+1] != '<' {
			continue
		}

		index := i + 2
		if index < len(line) && line[index] == '<' {
			i += 2
			continue
		}
		stripTabs := false
		if index < len(line) && line[index] == '-' {
			stripTabs = true
			index++
		}
		h, next, ok := parseHeredocDelimiter(line, index, stripTabs)
		if !ok {
			return nil, false
		}
		found = append(found, h)
		i = next - 1
	}
	return found, true
}

// parseHeredocDelimiter parses a full POSIX/Bash heredoc delimiter word
// starting at start (after "<<" or "<<-"), supporting arbitrary non-operator
// characters (e.g. END-DOC, END.DOC, 123), quoted strings ('END OF DOCUMENT'),
// backslash escapes (\EOF), and mixed quoting (E'O'F).
func parseHeredocDelimiter(line string, start int, stripTabs bool) (heredoc, int, bool) {
	i := start
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= len(line) {
		return heredoc{}, i, false
	}

	var word strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	quoted := false
	hasChars := false

	for ; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			word.WriteByte(ch)
			hasChars = true
			continue
		}
		if ch == '\\' && !inSingle {
			if inDouble {
				// Inside double quotes, backslash only escapes $, `, ", \, or newline.
				if i+1 < len(line) && strings.ContainsRune("$`\"\\", rune(line[i+1])) {
					escaped = true
					continue
				}
				word.WriteByte(ch)
				hasChars = true
				continue
			}
			escaped = true
			quoted = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			quoted = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			quoted = true
			continue
		}
		if !inSingle && !inDouble {
			if isHeredocWordBreak(ch) || (ch == '#' && !hasChars) {
				break
			}
		}
		word.WriteByte(ch)
		hasChars = true
	}

	if inSingle || inDouble || escaped || !hasChars {
		return heredoc{}, i, false
	}
	return heredoc{
		terminator: word.String(),
		quoted:     quoted,
		stripTabs:  stripTabs,
	}, i, true
}

func isHeredocWordBreak(ch byte) bool {
	switch ch {
	case ' ', '\t', '\r', '\n', ';', '&', '|', '<', '>', '(', ')':
		return true
	default:
		return false
	}
}
