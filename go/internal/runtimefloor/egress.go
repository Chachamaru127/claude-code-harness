package runtimefloor

import (
	"path"
	"strings"

	"github.com/Chachamaru127/claude-code-harness/go/pkg/shellscan"
)

// Egress classification (issue #431).
//
// The floor used to match network-tool names and URLs against the raw command
// text, so a commit message or an echo that merely mentioned curl and a URL was
// refused. Parsing the command is the shellscan package's job; this file only
// decides what the parsed pieces mean for the egress floor.
//
// Every segment of a command is one of three things:
//
//   - inert: a command that only reads or prints text and cannot run its
//     arguments (echo, cat, grep, local git read/commit forms, ...). Network
//     words inside it are data and are not scanned.
//   - executable: anything else. Its text is given to legacyCheckEgress, which
//     is the pre-#431 heuristic, so the floor decides exactly as before.
//   - indeterminate: syntax this scanner will not reason about (open quotes,
//     eval, xargs, function definitions, a computed command name, ...). The
//     whole original command is given to legacyCheckEgress. This is a fallback
//     to the previous heuristic, not an unconditional deny, and it is only as
//     strict as that heuristic.
//
// Assumptions for local git commands: git hooks, filters, and pagers configured
// inside .git/config or ~/.gitconfig are outside static command-line analysis.
// isTextGit restricts CLI forms to local read/commit subcommands and rejects
// flags that inject external commands or config overrides (-c, --config-env,
// --exec-path, --ext-diff, --textconv, git grep -O/--open-files-in-pager, and
// dynamic flag tokens).
//
// The scan can therefore only relax the previous decision for segments proven
// inert under these assumptions. It never adds a new way to be stopped except
// when isolating an executable segment or command substitution reveals a
// network tool invocation that raw-text matching missed.

const maxEgressDepth = 8

type segmentKind int

const (
	segmentInert segmentKind = iota
	segmentExecutable
	segmentIndeterminate
)

// indeterminateCommands run, define or build commands from their arguments in
// ways that cannot be followed statically.
var indeterminateCommands = map[string]bool{
	"alias": true, "coproc": true, "eval": true, "function": true,
	"parallel": true, "xargs": true,
}

// textGitSubcommands only read or record repository state. Global options
// such as -c can attach a command to any of them, so those are not accepted.
var textGitSubcommands = map[string]bool{
	"add": true, "branch": true, "commit": true, "diff": true, "grep": true,
	"log": true, "show": true, "status": true, "tag": true,
}

// scriptExtensions mark a redirect target that is meant to be run later. Text
// written there is staged code, not a document.
var scriptExtensions = []string{
	".sh", ".bash", ".zsh", ".ksh", ".dash", ".py", ".pl", ".rb", ".js",
	".mjs", ".cjs", ".ts", ".ps1", ".bat", ".cmd",
}

func scanEgress(cmd string, depth int) Decision {
	if !egressToolPattern.MatchString(cmd) {
		return Decision{}
	}
	if depth > maxEgressDepth {
		return legacyCheckEgress(cmd)
	}

	scannable := shellscan.StripDocumentText(cmd, keepHeredocBody)

	// Do not return early when scannable no longer matches egressToolPattern:
	// an inert segment may have written a heredoc body to a file (for example
	// `cat > /tmp/run <<'EOF'\ncurl ...\nEOF\nbash /tmp/run`) that a later
	// executable segment reads or runs. Segment relationships must be analysed
	// before stripped document bodies can be treated as discarded.
	subs, ok := shellscan.CommandSubstitutions(scannable)
	if !ok || shellscan.HasFunctionDefinition(scannable) {
		return legacyCheckEgress(cmd)
	}
	for _, sub := range subs {
		if decision := scanEgress(sub, depth+1); decision.Stopped {
			return decision
		}
	}

	segments, ok := shellscan.Segments(scannable)
	if !ok {
		return legacyCheckEgress(cmd)
	}
	// Data can reach a command it is not written next to: through a pipe, a
	// process substitution, a variable assigned in another segment, or a file
	// written by an inert segment and read or executed by a later segment. An
	// executable segment fed that way falls back to legacyCheckEgress on the
	// original command (including any heredoc bodies).
	fed := shellscan.HasProcessSubstitution(scannable)
	writesOutput := false
	var executable []string
	for _, segment := range segments {
		kind, redirectsOut := classifySegmentDetail(segment.Text)
		if redirectsOut {
			writesOutput = true
		}
		switch kind {
		case segmentIndeterminate:
			return legacyCheckEgress(cmd)
		case segmentExecutable:
			executable = append(executable, segment.Text)
			fed = fed || segment.PipedIn
		}
	}
	if fed || (writesOutput && len(executable) > 0) {
		return legacyCheckEgress(cmd)
	}
	if len(executable) == 0 {
		return Decision{}
	}
	return legacyCheckEgress(strings.Join(executable, "\n"))
}

// keepHeredocBody reports whether the body of a heredoc may execute. It may
// unless every command on the opener line is inert.
func keepHeredocBody(opener string) bool {
	segments, ok := shellscan.Segments(opener)
	if !ok {
		return true
	}
	for _, segment := range segments {
		if classifySegment(segment.Text) != segmentInert {
			return true
		}
	}
	return false
}

func classifySegment(text string) segmentKind {
	kind, _ := classifySegmentDetail(text)
	return kind
}

func classifySegmentDetail(text string) (segmentKind, bool) {
	tokens, ok := shellscan.Tokens(text)
	if !ok {
		return segmentIndeterminate, false
	}
	redirectsOut := hasOutputRedirect(tokens)
	index, assignments := shellscan.CommandWord(tokens)
	if index < 0 {
		// Assignments and redirections only. Not a command, but a value
		// assigned here can name the destination of a later segment.
		return segmentExecutable, redirectsOut
	}
	word := tokens[index]
	if word.Dynamic || indeterminateCommands[baseName(word.Value)] {
		return segmentIndeterminate, redirectsOut
	}
	// An assignment before the command can change which program it resolves to
	// (PATH=...), so the command name no longer says what runs. Redirecting to
	// a script stages code, and bash opens a socket for /dev/tcp and /dev/udp
	// paths, so neither is a plain document write.
	if assignments || !isTextCommand(word.Value, tokens[index+1:]) || writesScript(tokens) || opensSocket(text) {
		return segmentExecutable, redirectsOut
	}
	return segmentInert, redirectsOut
}

func opensSocket(text string) bool {
	return strings.Contains(text, "/dev/tcp/") || strings.Contains(text, "/dev/udp/")
}

func hasOutputRedirect(tokens []shellscan.Token) bool {
	for i := 0; i < len(tokens); i++ {
		if tokens[i].Quoted {
			continue
		}
		switch tokens[i].Value {
		case ">", ">>", "&>", "&>>", ">&":
			return true
		}
	}
	return false
}

// isTextCommand reports whether word, called with args, only reads or prints
// text. A command is accepted only when it cannot execute its arguments, and
// options (including clustered short flags or dynamic flag tokens) that could
// turn it into command execution or variable assignment are refused.
func isTextCommand(word string, args []shellscan.Token) bool {
	if strings.ContainsAny(word, `/\`) {
		return false // a path can name any program, whatever its last element is
	}
	switch strings.ToLower(strings.TrimSuffix(word, ".exe")) {
	case "echo", "cat", "head", "tail", "wc", "cut", "tr", "uniq", "grep", "egrep", "fgrep":
		return true
	case "printf":
		return isSafePrintf(args)
	case "rg":
		return isSafeRipgrep(args)
	case "sort":
		return isSafeSort(args)
	case "git":
		return isTextGit(args)
	}
	return false
}

// isSafePrintf rejects -v (including clustered forms like -xv) and any dynamic
// token in option position before the format operand.
func isSafePrintf(args []shellscan.Token) bool {
	for _, arg := range args {
		if arg.Value == "--" && !arg.Quoted {
			return true
		}
		if arg.Dynamic {
			return false
		}
		if strings.HasPrefix(arg.Value, "-") && len(arg.Value) > 1 {
			if strings.ContainsRune(arg.Value[1:], 'v') {
				return false
			}
			continue
		}
		// First non-option token is the format string; remaining tokens are data.
		return true
	}
	return true
}

// isSafeRipgrep rejects preprocessor/binary execution flags and dynamic tokens
// before "--" that could expand into them.
func isSafeRipgrep(args []shellscan.Token) bool {
	for _, arg := range args {
		if arg.Value == "--" && !arg.Quoted {
			return true
		}
		if arg.Dynamic {
			return false
		}
		if hasPrefixAny(arg.Value, "--pre", "--hostname-bin") {
			return false
		}
	}
	return true
}

// isSafeSort rejects --compress-program (including GNU unique long-option
// abbreviations such as --compress) and dynamic tokens before "--".
func isSafeSort(args []shellscan.Token) bool {
	for _, arg := range args {
		if arg.Value == "--" && !arg.Quoted {
			return true
		}
		if arg.Dynamic {
			return false
		}
		if strings.HasPrefix(arg.Value, "--comp") {
			return false
		}
	}
	return true
}

func isTextGit(args []shellscan.Token) bool {
	for i := 0; i < len(args); i++ {
		if args[i].Dynamic {
			return false
		}
		switch arg := args[i].Value; {
		case arg == "-C":
			if i+1 >= len(args) || args[i+1].Dynamic {
				return false
			}
			i++
		case arg == "--no-pager" || arg == "-P" || arg == "--no-optional-locks":
		case strings.HasPrefix(arg, "-"):
			return false
		default:
			if !textGitSubcommands[arg] {
				return false
			}
			return isSafeGitSubcommandArgs(arg, args[i+1:])
		}
	}
	return false
}

func isSafeGitSubcommandArgs(subcmd string, args []shellscan.Token) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg.Value == "--" && !arg.Quoted {
			return true
		}
		switch subcmd {
		case "commit":
			// Allow dynamic message payloads such as `git commit -m "$(cat <<'EOF'...)"`
			// (command substitutions are scanned recursively by scanEgress).
			if arg.Value == "-m" || arg.Value == "--message" {
				i++
				continue
			}
			if strings.HasPrefix(arg.Value, "-m") || strings.HasPrefix(arg.Value, "--message=") {
				continue
			}
			if arg.Dynamic {
				return false
			}
		case "grep":
			if arg.Dynamic {
				return false
			}
			if hasPrefixAny(arg.Value, "--open-files-in-pager", "--ext-grep") {
				return false
			}
			if isShortFlagWith(arg.Value, 'O') {
				return false
			}
		case "diff", "log", "show":
			if arg.Dynamic {
				return false
			}
			if hasPrefixAny(arg.Value, "--ext-diff", "--textconv") {
				return false
			}
		default:
			if arg.Dynamic {
				return false
			}
		}
	}
	return true
}

func isShortFlagWith(val string, flag rune) bool {
	return len(val) > 1 && val[0] == '-' && val[1] != '-' && strings.ContainsRune(val[1:], flag)
}

func hasPrefixAny(val string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(val, prefix) {
			return true
		}
	}
	return false
}

// writesScript reports an output redirect whose target looks like a script.
func writesScript(tokens []shellscan.Token) bool {
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i].Quoted {
			continue
		}
		switch tokens[i].Value {
		case ">", ">>", "&>", "&>>", ">&":
			target := strings.ToLower(tokens[i+1].Value)
			for _, ext := range scriptExtensions {
				if strings.HasSuffix(target, ext) {
					return true
				}
			}
		}
	}
	return false
}

func baseName(word string) string {
	return strings.ToLower(path.Base(strings.ReplaceAll(word, `\`, "/")))
}
