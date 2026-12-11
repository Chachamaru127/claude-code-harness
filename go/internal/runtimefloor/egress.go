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
//     arguments (echo, cat, grep, git commit, ...). Network words inside it
//     are data and are not scanned.
//   - executable: anything else. Its text is given to legacyCheckEgress, which
//     is the pre-#431 heuristic, so the floor decides exactly as before.
//   - indeterminate: syntax this scanner will not reason about (open quotes,
//     eval, xargs, function definitions, a computed command name, ...). The
//     whole original command is given to legacyCheckEgress. This is a fallback
//     to the previous heuristic, not an unconditional deny, and it is only as
//     strict as that heuristic.
//
// The scan can therefore only relax the previous decision for segments proven
// inert. It never adds a new way to be stopped, and it is not a shell: the
// command names below are an allowlist of programs that cannot execute their
// arguments, and anything not on it keeps the previous behaviour.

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
	if !egressToolPattern.MatchString(scannable) {
		return Decision{}
	}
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
	// executable segment fed that way makes the whole command executable text.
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

func opensSocket(text string) bool {
	return strings.Contains(text, "/dev/tcp/") || strings.Contains(text, "/dev/udp/")
}

// isTextCommand reports whether word, called with args, only reads or prints
// text. A command is accepted only when it cannot execute its arguments, and
// the options that would let it (printf -v, rg --pre, sort --compress-program,
// git grep -O, git -c) are refused.
func isTextCommand(word string, args []shellscan.Token) bool {
	if strings.ContainsAny(word, `/\`) {
		return false // a path can name any program, whatever its last element is
	}
	switch strings.ToLower(strings.TrimSuffix(word, ".exe")) {
	case "echo", "cat", "head", "tail", "wc", "cut", "tr", "uniq", "grep", "egrep", "fgrep":
		return true
	case "printf":
		return !hasArgPrefix(args, "-v")
	case "rg":
		return !hasArgPrefix(args, "--pre", "--hostname-bin")
	case "sort":
		return !hasArgPrefix(args, "--compress-program")
	case "git":
		return isTextGit(args)
	}
	return false
}

func isTextGit(args []shellscan.Token) bool {
	for i := 0; i < len(args); i++ {
		switch arg := args[i].Value; {
		case arg == "-C":
			i++
		case arg == "--no-pager" || arg == "-P" || arg == "--no-optional-locks":
		case strings.HasPrefix(arg, "-"):
			return false
		default:
			if !textGitSubcommands[arg] {
				return false
			}
			return arg != "grep" || !hasArgPrefix(args[i+1:], "-O", "--open-files-in-pager")
		}
	}
	return false
}

func hasArgPrefix(args []shellscan.Token, prefixes ...string) bool {
	for _, arg := range args {
		for _, prefix := range prefixes {
			if strings.HasPrefix(arg.Value, prefix) {
				return true
			}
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
