package shellscan

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSegments(t *testing.T) {
	cases := []struct {
		name    string
		command string
		want    []Segment
		ok      bool
	}{
		{"separators", "a; b && c || d\ne &", []Segment{{"a", false}, {"b", false}, {"c", false}, {"d", false}, {"e", false}}, true},
		{"pipeline", "a | b | c", []Segment{{"a", false}, {"b", true}, {"c", true}}, true},
		{"pipe then newline", "a |\n b", []Segment{{"a", false}, {"b", true}}, true},
		{"or is not a pipe", "a || b", []Segment{{"a", false}, {"b", false}}, true},
		{"quoted separators", `echo "a; b | c" 'd && e'`, []Segment{{`echo "a; b | c" 'd && e'`, false}}, true},
		{"substitution stays whole", `echo $(a; b | c) x; d`, []Segment{{`echo $(a; b | c) x`, false}, {"d", false}}, true},
		{"backtick stays whole", "echo `a; b` x", []Segment{{"echo `a; b` x", false}}, true},
		{"substitution in double quotes", `echo "$(a "b;c" d)" x`, []Segment{{`echo "$(a "b;c" d)" x`, false}}, true},
		{"heredoc in substitution", "echo \"$(cat <<'EOF'\n) ; x\nEOF\n)\"; d", []Segment{{"echo \"$(cat <<'EOF'\n) ; x\nEOF\n)\"", false}, {"d", false}}, true},
		{"redirect is not background", "a &> out; b", []Segment{{"a &> out", false}, {"b", false}}, true},
		{"open quote", `echo "a; b`, []Segment{{`echo "a; b`, false}}, false},
		{"open substitution", `echo $(a; b`, []Segment{{`echo $(a; b`, false}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Segments(tc.command)
			if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Segments(%q) = %+v, %v; want %+v, %v", tc.command, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestTokens(t *testing.T) {
	cases := []struct {
		name    string
		segment string
		want    []Token
		ok      bool
	}{
		{"plain", `a  b`, []Token{{"a", false, false}, {"b", false, false}}, true},
		{"quotes are removed and recorded", `echo "a b" 'c' d"e"`, []Token{{"echo", false, false}, {"a b", true, false}, {"c", true, false}, {"de", true, false}}, true},
		{"empty quoted word", `a "" b`, []Token{{"a", false, false}, {"", true, false}, {"b", false, false}}, true},
		{"variable is dynamic", `a $x "$y" '$z'`, []Token{{"a", false, false}, {"$x", false, true}, {"$y", true, true}, {"$z", true, false}}, true},
		{"escaped dollar is literal", `a \$x`, []Token{{"a", false, false}, {"$x", false, false}}, true},
		{"substitution is one dynamic word", `a $(b c) d`, []Token{{"a", false, false}, {"$(b c)", false, true}, {"d", false, false}}, true},
		{"backtick is one dynamic word", "a `b c` d", []Token{{"a", false, false}, {"`b c`", false, true}, {"d", false, false}}, true},
		{"operators", `a>b 2>&1 c&>d`, []Token{{"a", false, false}, {">", false, false}, {"b", false, false}, {"2", false, false}, {">&", false, false}, {"1", false, false}, {"c", false, false}, {"&>", false, false}, {"d", false, false}}, true},
		{"here-string", `cat <<< "x y"`, []Token{{"cat", false, false}, {"<<<", false, false}, {"x y", true, false}}, true},
		{"heredoc operator", `cat <<EOF`, []Token{{"cat", false, false}, {"<<", false, false}, {"EOF", false, false}}, true},
		{"open quote", `a "b`, []Token{{"a", false, false}, {"b", true, false}}, false},
		{"open substitution", `a $(b`, []Token{{"a", false, false}, {"$(b", false, true}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Tokens(tc.segment)
			if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Tokens(%q) = %+v, %v; want %+v, %v", tc.segment, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestCommandWord(t *testing.T) {
	cases := []struct {
		segment     string
		wantWord    string
		assignments bool
	}{
		{`echo hi`, "echo", false},
		{`A=1 B=2 echo hi`, "echo", true},
		{`> out echo hi`, "echo", false},
		{`2>/dev/null echo hi`, "echo", false},
		{`<<< text cat`, "cat", false},
		{`if echo hi`, "echo", false},
		{`! echo hi`, "echo", false},
		{`"echo" hi`, "echo", false},
		{`A=1 > out`, "", true},
		{``, "", false},
	}
	for _, tc := range cases {
		tokens, _ := Tokens(tc.segment)
		index, assignments := CommandWord(tokens)
		word := ""
		if index >= 0 {
			word = tokens[index].Value
		}
		if word != tc.wantWord || assignments != tc.assignments {
			t.Errorf("CommandWord(%q) = %q, %v; want %q, %v", tc.segment, word, assignments, tc.wantWord, tc.assignments)
		}
	}
}

func TestCommandSubstitutions(t *testing.T) {
	cases := []struct {
		name    string
		command string
		want    []string
		ok      bool
	}{
		{"none", `echo hi`, nil, true},
		{"dollar paren", `echo $(a b)`, []string{"a b"}, true},
		{"backtick", "echo `a b`", []string{"a b"}, true},
		{"inside double quotes", `echo "x $(a) y"`, []string{"a"}, true},
		{"inside single quotes is literal", `echo '$(a)'`, nil, true},
		{"escaped is literal", `echo \$(a)`, nil, true},
		{"nested stays in the body", `echo $(a $(b))`, []string{"a $(b)"}, true},
		{"several", `echo $(a) "$(b)"`, []string{"a", "b"}, true},
		{"quotes inside the body", `echo $(a ")" ')')`, []string{`a ")" ')'`}, true},
		{"heredoc inside the body", "echo \"$(cat <<'EOF'\nit's (odd)\nEOF\n)\"", []string{"cat <<'EOF'\nit's (odd)\nEOF\n"}, true},
		{"open substitution", `echo $(a`, nil, false},
		{"open backtick", "echo `a", nil, false},
		{"open quote", `echo "a`, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := CommandSubstitutions(tc.command)
			if ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("CommandSubstitutions(%q) = %q, %v; want %q, %v", tc.command, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestHasFunctionDefinition(t *testing.T) {
	yes := []string{`f() { :; }`, `f ( ) { :; }`, `echo hi; f(){ :; }`, `echo $(`}
	no := []string{`echo hi`, `a=(1 2)`, `a=()`, `echo "f()"`, `echo 'f()'`, `echo $(a)`, `cat <(a)`, `echo \(\)`}
	for _, command := range yes {
		if !HasFunctionDefinition(command) {
			t.Errorf("HasFunctionDefinition(%q) = false, want true", command)
		}
	}
	for _, command := range no {
		if HasFunctionDefinition(command) {
			t.Errorf("HasFunctionDefinition(%q) = true, want false", command)
		}
	}
}

func TestHasProcessSubstitution(t *testing.T) {
	for command, want := range map[string]bool{
		`cat <(a)`: true, `tee >(a)`: true, `echo "<(a)"`: false, `echo '>(a)'`: false, `a < b`: false, `echo $(a)`: false,
	} {
		if got := HasProcessSubstitution(command); got != want {
			t.Errorf("HasProcessSubstitution(%q) = %v, want %v", command, got, want)
		}
	}
}

func TestStripDocumentText_HereStringIsNotAHeredoc(t *testing.T) {
	for _, command := range []string{
		"cat <<< \"word\"\nrm -rf /outside\nword",
		"cat <<< word\nrm -rf /outside\nword",
		"grep x <<<EOF\nrm -rf /outside\nEOF",
	} {
		if got := StripNonExecutableText(command); !strings.Contains(got, "rm -rf /outside") {
			t.Errorf("here-string swallowed the following command: %q -> %q", command, got)
		}
	}
}

func TestStripDocumentText_MultipleHeredocs(t *testing.T) {
	command := "cat <<A <<'B'\nBODY_A\nA\nBODY_B\nB\nrm -rf /outside"
	got := StripNonExecutableText(command)
	for _, text := range []string{"BODY_A", "BODY_B"} {
		if strings.Contains(got, text) {
			t.Errorf("heredoc body %q survived: %q", text, got)
		}
	}
	if !strings.Contains(got, "rm -rf /outside") {
		t.Errorf("command after the heredocs was dropped: %q", got)
	}

	interpreted := StripNonExecutableText("bash <<A <<B\nBODY_A\nA\nBODY_B\nB")
	if !strings.Contains(interpreted, "BODY_A") || !strings.Contains(interpreted, "BODY_B") {
		t.Errorf("bodies read by an interpreter must be kept: %q", interpreted)
	}
}

func TestStripDocumentText_DashHeredocAndUnterminated(t *testing.T) {
	if got := StripNonExecutableText("cat <<-EOF\n\tBODY\n\tEOF\nnext"); strings.Contains(got, "BODY") || !strings.Contains(got, "next") {
		t.Errorf("<<- heredoc mishandled: %q", got)
	}
	if got := StripNonExecutableText("cat <<EOF\nBODY\nnever closed"); strings.Contains(got, "BODY") {
		t.Errorf("unterminated heredoc body must be dropped like any body: %q", got)
	}
}

func TestStripDocumentText_NonIdentifierDelimiters(t *testing.T) {
	cases := []struct {
		name    string
		command string
	}{
		{"hyphen", "cat <<END-DOC\nBODY\nEND-DOC\nAFTER_CMD"},
		{"dot", "cat <<END.DOC\nBODY\nEND.DOC\nAFTER_CMD"},
		{"numeric", "cat <<123\nBODY\n123\nAFTER_CMD"},
		{"quoted with spaces", "cat <<'END OF DOCUMENT'\nBODY\nEND OF DOCUMENT\nAFTER_CMD"},
		{"mixed quoting", "cat <<E'O'F\nBODY\nEOF\nAFTER_CMD"},
		{"dash with hyphen", "cat <<-END-DOC\n\tBODY\n\t\tEND-DOC\nAFTER_CMD"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripNonExecutableText(tc.command)
			if strings.Contains(got, "BODY") {
				t.Errorf("%q kept BODY: %q", tc.command, got)
			}
			if !strings.Contains(got, "AFTER_CMD") {
				t.Errorf("%q dropped AFTER_CMD: %q", tc.command, got)
			}
		})
	}
}

func TestStripDocumentText_ExactVsStripTabsTerminator(t *testing.T) {
	// "<<" must not accept leading tabs or spaces on the terminator line.
	if got := StripNonExecutableText("cat <<EOF\n\tEOF\nSTILL_BODY\nEOF\nAFTER"); strings.Contains(got, "STILL_BODY") || !strings.Contains(got, "AFTER") {
		t.Errorf("<< accepted leading tab as terminator: %q", got)
	}
	if got := StripNonExecutableText("cat <<EOF\n  EOF\nSTILL_BODY\nEOF\nAFTER"); strings.Contains(got, "STILL_BODY") || !strings.Contains(got, "AFTER") {
		t.Errorf("<< accepted leading spaces as terminator: %q", got)
	}
	// "<<-" strips leading tabs only, never spaces.
	if got := StripNonExecutableText("cat <<-EOF\n  EOF\nSTILL_BODY\n\tEOF\nAFTER"); strings.Contains(got, "STILL_BODY") || !strings.Contains(got, "AFTER") {
		t.Errorf("<<- accepted leading spaces as terminator: %q", got)
	}
	// Malformed opener (unclosed quote in delimiter) must not drop trailing lines.
	if got := StripNonExecutableText("cat <<'EOF\nAFTER_MALFORMED"); !strings.Contains(got, "AFTER_MALFORMED") {
		t.Errorf("malformed heredoc delimiter dropped subsequent line: %q", got)
	}
}

func TestStripDocumentText_UnquotedBodyKeepsItsSubstitutions(t *testing.T) {
	cases := []struct {
		name    string
		command string
		keeps   []string
		drops   []string
	}{
		{"dollar paren", "cat <<EOF\ntext $(rm -rf /outside) more\nEOF", []string{"rm -rf /outside"}, []string{"text", "more"}},
		{"backtick", "cat <<EOF\ntext `rm -rf /outside`\nEOF", []string{"rm -rf /outside"}, []string{"text"}},
		{"apostrophe does not hide it", "cat <<EOF\ndon't $(rm -rf /outside)\nEOF", []string{"rm -rf /outside"}, nil},
		{"multi-line substitution", "cat <<EOF\n$(rm -rf\n/outside)\nEOF", []string{"rm -rf\n/outside"}, nil},
		{"quoted delimiter is inert", "cat <<'EOF'\n$(rm -rf /outside)\nEOF", nil, []string{"rm -rf"}},
		{"escaped delimiter is inert", "cat <<\\EOF\n$(rm -rf /outside)\nEOF", nil, []string{"rm -rf"}},
		{"escaped dollar is inert", "cat <<EOF\n\\$(rm -rf /outside)\nEOF", nil, []string{"rm -rf"}},
		{"unscannable body is kept whole", "cat <<EOF\ntext $(never closed\nEOF", []string{"text $(never closed"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripNonExecutableText(tc.command)
			for _, want := range tc.keeps {
				if !strings.Contains(got, want) {
					t.Errorf("%q should keep %q: %q", tc.command, want, got)
				}
			}
			for _, drop := range tc.drops {
				if strings.Contains(got, drop) {
					t.Errorf("%q should drop %q: %q", tc.command, drop, got)
				}
			}
		})
	}
}

func TestStripDocumentText_HeredocLookalikeInsideQuotedStringOpensNothing(t *testing.T) {
	command := "git commit -m \"first\ncat <<EOF\nlast\"\nrm -rf /outside\nEOF"
	if got := StripNonExecutableText(command); !strings.Contains(got, "rm -rf /outside") {
		t.Errorf("a quoted line that looks like a heredoc opener hid the following command: %q", got)
	}
}

func TestStripDocumentText_CallerDecidesWhichBodiesRun(t *testing.T) {
	command := "tool <<EOF\nBODY\nEOF"
	if got := StripDocumentText(command, func(string) bool { return true }); !strings.Contains(got, "BODY") {
		t.Errorf("body kept by the caller was dropped: %q", got)
	}
	var opener string
	got := StripDocumentText(command, func(line string) bool { opener = line; return false })
	if strings.Contains(got, "BODY") || opener != "tool <<EOF" {
		t.Errorf("got %q, opener %q", got, opener)
	}
}

// The unexported legacy entry points keep their behaviour: they are the base
// of the removal and secret-read scanners.
func TestLegacySplitAndTokenizeAreUnchanged(t *testing.T) {
	if got, want := splitCommandSegments("a; b `c; d` | e &> f"), []string{"a", "b", "c", "d", "e &> f"}; !reflect.DeepEqual(got, want) {
		t.Errorf("splitCommandSegments = %q, want %q", got, want)
	}
	if got, want := tokenize(`rm -rf "a b" $(c d) <<< e`), []string{"rm", "-rf", "a b", "$(c", "d)", "<<", "<", "e"}; !reflect.DeepEqual(got, want) {
		t.Errorf("tokenize = %q, want %q", got, want)
	}
	if got := tokenize(`a "" b`); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("tokenize must still drop empty words: %q", got)
	}
}

func FuzzSyntax(f *testing.F) {
	for _, seed := range []string{
		"", "'", `"`, "`", "$(", "<<", "<<<", "<<-EOF\n", "$((1+2))", "a|b", "a&&b;c", "\\",
		"cat <<A <<B\nx\nA\ny\nB", "echo $(cat <<'EOF'\n)\nEOF\n)", "f(){ :; }", "a=(1)", "\x00", "\xff",
		"cat <<EOF\n$(x)\nEOF", "echo \"$(\"", "a <(b) >(c)",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, command string) {
		segments, ok := Segments(command)
		segmentsAgain, okAgain := Segments(command)
		if ok != okAgain || !reflect.DeepEqual(segments, segmentsAgain) {
			t.Fatalf("Segments is not deterministic for %q", command)
		}
		for _, segment := range segments {
			if segment.Text == "" || segment.Text != strings.TrimSpace(segment.Text) {
				t.Fatalf("Segments(%q) returned an untrimmed or empty segment %q", command, segment.Text)
			}
			tokens, _ := Tokens(segment.Text)
			CommandWord(tokens)
		}
		CommandSubstitutions(command)
		HasFunctionDefinition(command)
		HasProcessSubstitution(command)
		// Stripping never invents text: every line it keeps came from the
		// input, except the substitution bodies it surfaces.
		stripped := StripNonExecutableText(command)
		if StripNonExecutableText(command) != stripped {
			t.Fatalf("StripNonExecutableText is not deterministic for %q", command)
		}
		if utf8.ValidString(command) && !utf8.ValidString(stripped) {
			t.Fatalf("StripNonExecutableText produced invalid UTF-8 for %q", command)
		}
		// Whatever follows a heredoc-free command line is still seen.
		if !strings.ContainsAny(command, "<#'\"\\`$") && !strings.Contains(command, "\n") {
			if got := StripNonExecutableText(command + "\nMARKER_CMD"); !strings.Contains(got, "MARKER_CMD") {
				t.Fatalf("a trailing command was dropped after %q", command)
			}
		}
	})
}
