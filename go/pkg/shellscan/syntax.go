package shellscan

import "strings"

// This file holds the shell syntax scanner shared by every consumer in this
// package: command segmentation, tokenization, command substitutions and
// function definitions. It is a conservative static scanner, not a shell:
// whatever it cannot delimit with certainty is reported through an ok=false
// result so the caller can fall back to its own conservative policy.
//
// Two modes share one implementation. The legacy mode (used by the removal
// and secret-read scanners) treats "$(", backticks and quotes exactly as it
// always has. The precise mode (the exported API below) additionally keeps a
// command substitution inside the word or segment that contains it, records
// whether a token was quoted or dynamic, and recognises here-strings.

// Segment is one simple command of a command line. PipedIn reports that its
// standard input comes from a preceding command in a pipeline.
type Segment struct {
	Text    string
	PipedIn bool
}

// Token is one shell word of a segment, with quotes removed. Quoted reports
// that any part of the word was quoted. Dynamic reports that the word
// contains a variable expansion or command substitution outside single
// quotes, so its final value is unknown statically.
type Token struct {
	Value   string
	Quoted  bool
	Dynamic bool
}

// shellKeywords are reserved words that precede a command without being one.
var shellKeywords = map[string]struct{}{
	"if": {}, "then": {}, "elif": {}, "else": {}, "do": {}, "while": {},
	"until": {}, "time": {}, "!": {}, "{": {}, "}": {},
}

// Segments splits a command line into simple commands at newlines, ";", "&",
// "&&", "|", "||" and grouping parentheses. A command substitution stays inside
// the segment that contains it. ok is false when a quote or substitution is
// left open; the segments returned in that case are partial.
func Segments(command string) ([]Segment, bool) {
	return scanSegments(command, true)
}

// Tokens splits one segment into words. See Token. ok is false when a quote
// or substitution is left open.
func Tokens(segment string) ([]Token, bool) {
	return scanTokens(segment, true)
}

// CommandWord returns the index of the word that names the command run by a
// segment, skipping variable assignments, redirections and their targets,
// descriptor prefixes and reserved words. It returns -1 when the segment runs
// no command. assignments reports whether variable assignments preceded the
// command word, which can change what that word resolves to.
func CommandWord(tokens []Token) (index int, assignments bool) {
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Quoted {
			return i, assignments
		}
		switch {
		case isAssignment(tok.Value):
			assignments = true
		case isRedirectionToken(tok.Value):
			i++
		case isDescriptorPrefix(tokens, i):
		default:
			if _, keyword := shellKeywords[tok.Value]; !keyword {
				return i, assignments
			}
		}
	}
	return -1, assignments
}

func isDescriptorPrefix(tokens []Token, i int) bool {
	if i+1 >= len(tokens) || !isRedirectionToken(tokens[i+1].Value) || tokens[i].Value == "" {
		return false
	}
	for _, char := range tokens[i].Value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

// CommandSubstitutions returns the body of every "$(...)" and backtick
// substitution that the shell would perform, including those inside double
// quotes and excluding those inside single quotes. Nested substitutions are
// inside the returned bodies. ok is false when a quote or substitution is left
// open.
func CommandSubstitutions(command string) ([]string, bool) {
	return commandSubstitutions(command, true)
}

// HasProcessSubstitution reports whether command contains "<(" or ">("
// outside quotes. The enclosed command runs with its output or input attached
// to the surrounding command.
func HasProcessSubstitution(command string) bool {
	inSingle, inDouble, escaped := false, false, false
	for i := 0; i+1 < len(command); i++ {
		char := command[i]
		switch {
		case escaped:
			escaped = false
		case char == '\\' && !inSingle:
			escaped = true
		case char == '\'' && !inDouble:
			inSingle = !inSingle
		case char == '"' && !inSingle:
			inDouble = !inDouble
		case !inSingle && !inDouble && (char == '<' || char == '>') && command[i+1] == '(':
			return true
		}
	}
	return false
}

// HasFunctionDefinition reports whether command contains an unquoted
// "name()" function definition, which can redefine any command name that
// follows. An unscannable substitution counts as a definition.
func HasFunctionDefinition(command string) bool {
	inSingle, inDouble, escaped := false, false, false
	for i := 0; i < len(command); i++ {
		char := command[i]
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
		if inSingle {
			continue
		}
		if end, ok := skipSubstitution(command, i); ok {
			if end < 0 {
				return true
			}
			i = end
			continue
		}
		if inDouble || char != '(' {
			continue
		}
		prev := i - 1
		for prev >= 0 && (command[prev] == ' ' || command[prev] == '\t') {
			prev--
		}
		if prev >= 0 && (command[prev] == '=' || command[prev] == '<' || command[prev] == '>') {
			continue
		}
		next := i + 1
		for next < len(command) && (command[next] == ' ' || command[next] == '\t') {
			next++
		}
		if next < len(command) && command[next] == ')' {
			return true
		}
	}
	return false
}

// skipSubstitution recognises a "$(" or backtick substitution starting at
// command[i]. It returns the index of the closing delimiter, or -1 when the
// substitution is not closed. found is false when none starts at i.
func skipSubstitution(command string, i int) (end int, found bool) {
	switch {
	case command[i] == '$' && i+1 < len(command) && command[i+1] == '(':
		_, closeAt, ok := scanDollarParen(command, i+2)
		if !ok {
			return -1, true
		}
		return closeAt, true
	case command[i] == '`':
		_, closeAt, ok := scanBacktick(command, i+1)
		if !ok {
			return -1, true
		}
		return closeAt, true
	}
	return 0, false
}

func splitCommandSegments(command string) []string {
	segments, _ := scanSegments(command, false)
	texts := make([]string, len(segments))
	for i, segment := range segments {
		texts[i] = segment.Text
	}
	return texts
}

func tokenize(segment string) []string {
	tokens, _ := scanTokens(segment, false)
	values := make([]string, len(tokens))
	for i, token := range tokens {
		values[i] = token.Value
	}
	return values
}

func scanSegments(command string, precise bool) ([]Segment, bool) {
	var segments []Segment
	start := 0
	pipedIn := false
	inSingle := false
	inDouble := false
	escaped := false
	ok := true

	flush := func(end int, nextPiped bool) {
		if text := strings.TrimSpace(command[start:end]); text != "" {
			segments = append(segments, Segment{Text: text, PipedIn: pipedIn})
			pipedIn = nextPiped
			return
		}
		pipedIn = pipedIn || nextPiped
	}

	for i := 0; i < len(command); i++ {
		char := command[i]
		if escaped {
			escaped = false
			continue
		}
		if char == '\\' && !inSingle {
			escaped = true
			continue
		}
		if precise && !inSingle {
			if end, found := skipSubstitution(command, i); found {
				if end < 0 {
					ok = false
					break
				}
				i = end
				continue
			}
		}
		if char == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if char == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if inSingle || inDouble {
			continue
		}

		width := 0
		nextPiped := false
		switch char {
		case '\n', ';', '|', '(', ')', '`':
			width = 1
			if i+1 < len(command) && command[i+1] == char {
				width = 2
			} else if char == '|' {
				nextPiped = true
			}
		case '&':
			// `&>` / `&>>` are redirections, not background or `&&`.
			if i+1 < len(command) && command[i+1] == '>' {
				continue
			}
			width = 1
			if i+1 < len(command) && command[i+1] == '&' {
				width = 2
			}
		}
		if width == 0 {
			continue
		}
		flush(i, nextPiped)
		i += width - 1
		start = i + 1
	}
	flush(len(command), false)
	return segments, ok && !inSingle && !inDouble
}

func scanTokens(segment string, precise bool) ([]Token, bool) {
	var tokens []Token
	var current strings.Builder
	var quoted, dynamic, started bool
	inSingle := false
	inDouble := false
	escaped := false
	ok := true

	flush := func() {
		if current.Len() == 0 && !started {
			return
		}
		tokens = append(tokens, Token{Value: current.String(), Quoted: quoted, Dynamic: dynamic})
		current.Reset()
		quoted, dynamic, started = false, false, false
	}
	operator := func(value string) {
		flush()
		tokens = append(tokens, Token{Value: value})
	}

	for i := 0; i < len(segment); i++ {
		char := segment[i]
		if escaped {
			escaped = false
			if char != '\n' {
				current.WriteByte(char)
			}
			continue
		}
		if char == '\\' && !inSingle {
			escaped = true
			continue
		}
		if precise && !inSingle {
			if end, found := skipSubstitution(segment, i); found {
				if end < 0 {
					ok = false
					end = len(segment) - 1
				}
				current.WriteString(segment[i : end+1])
				dynamic, started = true, true
				i = end
				continue
			}
			if char == '$' {
				dynamic = true
			}
		}
		if char == '\'' && !inDouble {
			inSingle = !inSingle
			quoted, started = quoted || precise, started || precise
			continue
		}
		if char == '"' && !inSingle {
			inDouble = !inDouble
			quoted, started = quoted || precise, started || precise
			continue
		}
		if !inSingle && !inDouble {
			if char == ' ' || char == '\t' || char == '\r' || char == '\n' {
				flush()
				continue
			}
			if char == '&' && i+1 < len(segment) && segment[i+1] == '>' {
				token := "&>"
				i++
				if i+1 < len(segment) && segment[i+1] == '>' {
					token = "&>>"
					i++
				}
				operator(token)
				continue
			}
			if char == '<' || char == '>' {
				token := string(char)
				switch {
				case precise && char == '<' && strings.HasPrefix(segment[i:], "<<<"):
					token = "<<<"
					i += 2
				case i+1 < len(segment) && segment[i+1] == char:
					token += string(char)
					i++
				case char == '>' && i+1 < len(segment) && segment[i+1] == '&':
					token = ">&"
					i++
				}
				operator(token)
				continue
			}
		}
		current.WriteByte(char)
	}
	if escaped {
		current.WriteByte('\\')
	}
	flush()
	return tokens, ok && !inSingle && !inDouble
}

// commandSubstitutions scans text for substitutions. With quoting, quote
// characters group words as in a command line. Without it the text is a
// heredoc body, where quotes are literal and only a backslash escapes.
func commandSubstitutions(text string, quoting bool) ([]string, bool) {
	var subs []string
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(text); i++ {
		char := text[i]
		if escaped {
			escaped = false
			continue
		}
		if char == '\\' && !inSingle {
			escaped = true
			continue
		}
		if quoting {
			if char == '\'' && !inDouble {
				inSingle = !inSingle
				continue
			}
			if char == '"' && !inSingle {
				inDouble = !inDouble
				continue
			}
		}
		if inSingle {
			continue
		}
		switch {
		case char == '$' && i+1 < len(text) && text[i+1] == '(':
			inner, end, ok := scanDollarParen(text, i+2)
			if !ok {
				return nil, false
			}
			subs = append(subs, inner)
			i = end
		case char == '`':
			inner, end, ok := scanBacktick(text, i+1)
			if !ok {
				return nil, false
			}
			subs = append(subs, inner)
			i = end
		}
	}
	return subs, !inSingle && !inDouble
}

// scanDollarParen scans from just after "$(" to the matching ")" and returns
// the body and the index of that ")". It follows nested parentheses, quotes
// and heredoc bodies, so a quote or parenthesis inside a heredoc does not end
// the substitution early.
func scanDollarParen(s string, start int) (string, int, bool) {
	depth := 1
	inSingle := false
	inDouble := false
	escaped := false
	lineStart := start
	var pending []heredoc

	for i := start; i < len(s); i++ {
		if len(pending) > 0 {
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				return "", 0, false
			}
			if matchesHeredocTerminator(s[i:i+end], pending[0]) {
				pending = pending[1:]
			}
			i += end
			lineStart = i + 1
			continue
		}

		char := s[i]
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
		if char == '\n' {
			if !inSingle && !inDouble {
				if found, ok := findHeredocs(s[lineStart:i]); ok {
					pending = found
				} else {
					return "", 0, false
				}
			}
			lineStart = i + 1
			continue
		}
		if inSingle || inDouble {
			continue
		}
		switch char {
		case '(':
			depth++
		case ')':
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
		char := s[i]
		if escaped {
			escaped = false
			continue
		}
		if char == '\\' {
			escaped = true
			continue
		}
		if char == '`' {
			return s[start:i], i, true
		}
	}
	return "", 0, false
}
