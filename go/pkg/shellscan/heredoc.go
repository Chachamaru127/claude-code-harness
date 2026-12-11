package shellscan

import "strings"

// heredoc describes one heredoc operator found on an opener line.
type heredoc struct {
	terminator string
	// quoted reports a quoted or backslash-escaped delimiter ('EOF', "EOF",
	// \EOF). The shell expands the body of an unquoted heredoc, so command
	// substitutions inside it still run; a quoted body is inert text.
	quoted bool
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
// one opener line, and their bodies are consumed in order.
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
			if strings.TrimSpace(line) == pending[0].terminator {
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
		if found := findHeredocs(stripped); len(found) > 0 && !insideQuote {
			pending = found
			keep = keepBody(stripped)
		}
		out = append(out, stripped)
	}
	// An unterminated heredoc runs to the end of the command.
	if len(pending) > 0 && !keep && !pending[0].quoted {
		out = append(out, substitutionLines(body)...)
	}
	return strings.Join(out, "\n")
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
// string (<<<) is not a heredoc and is skipped whole.
func findHeredocs(line string) []heredoc {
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
		if index < len(line) && line[index] == '-' {
			index++
		}
		for index < len(line) && (line[index] == ' ' || line[index] == '\t') {
			index++
		}

		var quote byte
		quoted := false
		switch {
		case index < len(line) && (line[index] == '\'' || line[index] == '"'):
			quote = line[index]
			quoted = true
			index++
		case index < len(line) && line[index] == '\\':
			quoted = true
			index++
		}
		if index >= len(line) || !isIdentifierStart(line[index]) {
			continue
		}

		start := index
		index++
		for index < len(line) && isIdentifierPart(line[index]) {
			index++
		}
		if quote != 0 && (index >= len(line) || line[index] != quote) {
			continue
		}
		found = append(found, heredoc{terminator: line[start:index], quoted: quoted})
		i = index - 1
	}
	return found
}
