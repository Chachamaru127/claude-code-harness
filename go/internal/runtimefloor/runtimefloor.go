// Package runtimefloor implements the RUNTIME ACTION HARD FLOOR — a non-overridable
// pre-action gate that pattern-matches Bash commands before a worker runs them.
// It is distinct from the PRE-MERGE POLICY GATE in go/internal/floor (floor.Gate),
// which evaluates changed files at integration time.
package runtimefloor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Chachamaru127/claude-code-harness/go/pkg/shellscan"
)

type Category string

const (
	CategoryMoneyBilling   Category = "money-billing"
	CategoryEgress         Category = "egress"
	CategorySecretRead     Category = "secret-read"
	CategoryProdDeploy     Category = "prod-deploy"
	CategoryWorktreeEscape Category = "worktree-escape"
)

type Context struct {
	WorktreeRoot string
}

type Decision struct {
	Stopped  bool
	Category Category
	Pattern  string
	Reason   string
}

var (
	moneyBillingPatterns = []struct {
		pattern string
		re      *regexp.Regexp
	}{
		{"stripe ", regexp.MustCompile(`(?i)\bstripe\s+`)},
		{"paypal", regexp.MustCompile(`(?i)\bpaypal\b`)},
		{"aws ce ", regexp.MustCompile(`(?i)\baws\s+ce\s+`)},
		{"gcloud billing", regexp.MustCompile(`(?i)\bgcloud\s+billing\b`)},
	}

	secretReadVerbs = regexp.MustCompile(`(?i)\b(?:cat|less|head|grep|cp|more|tail|sed)\b`)
	// cat is classified separately: write-only cat is not a read verb.
	secretReadVerbsExceptCat = regexp.MustCompile(`(?i)\b(?:less|head|grep|cp|more|tail|sed)\b`)

	ghReleaseDeletePattern = struct {
		pattern string
		re      *regexp.Regexp
	}{"gh release delete", regexp.MustCompile(`(?i)\bgh\s+release\s+delete\b`)}

	prodDeployPatterns = []struct {
		pattern string
		re      *regexp.Regexp
	}{
		{"gh release ", regexp.MustCompile(`(?i)\bgh\s+release\s+`)},
		{"npm publish", regexp.MustCompile(`(?i)\bnpm\s+publish\b`)},
		{"vercel --prod", regexp.MustCompile(`(?i)\bvercel\b.*--prod\b`)},
		{"kubectl apply", regexp.MustCompile(`(?i)\bkubectl\s+apply\b`)},
		{"terraform apply", regexp.MustCompile(`(?i)\bterraform\s+apply\b`)},
		{"git push --tags", regexp.MustCompile(`(?i)\bgit\s+push\b.*--tags\b`)},
		{"git push origin v*", regexp.MustCompile(`(?i)\bgit\s+push\b.*\borigin\s+v`)},
	}

	prodDeployReleaseAutoBypass = map[string]bool{
		"gh release ":        true,
		"git push --tags":    true,
		"git push origin v*": true,
	}

	egressToolPattern = regexp.MustCompile(`(?i)\b(?:curl|wget|nc|scp|rsync)\b`)
	urlPattern        = regexp.MustCompile(`(?i)(?:https?|ftp)://([^\s/]+)`)
	remoteHostPattern = regexp.MustCompile(`(?i)(?:^|\s)(?:[\w.-]+@)?([a-z0-9][\w.-]*\.[a-z]{2,})(?::|/|\s|$)`)
	// schemelessHostAuthority matches curl/wget args like example.com/path without a URL scheme.
	// The match alone is not enough to call something a host: the final label
	// must also be a registered TLD or a special-use name (see isHostLabel).
	// Otherwise a plain filename such as notes.txt or config.json looks
	// exactly like a host.
	schemelessHostAuthority = regexp.MustCompile(`(?i)^(?:[\w.-]+@)?([a-z0-9][\w.-]*\.[a-z]{2,})(?::\d+)?$`)

	// hostPinFlags make curl treat an arbitrary name as the destination by
	// pinning it to an address.
	hostPinFlags = map[string]bool{"--resolve": true, "--connect-to": true}

	// specialUseLabels are names that resolve without being in the IANA root
	// zone. The TLD list alone would clear them, so they are held as hosts
	// explicitly: RFC 6761/6762/7686 (.test .example .invalid .onion .local),
	// ICANN's .internal, and the private LAN and container suffixes that are
	// not delegated at all.
	specialUseLabels = map[string]struct{}{
		"alt": {}, "corp": {}, "example": {}, "home": {}, "internal": {},
		"intranet": {}, "invalid": {}, "lan": {}, "local": {}, "localdomain": {},
		"localhost": {}, "onion": {}, "private": {}, "test": {},
	}
)

func CheckCommand(cmd string, ctx Context) Decision {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return Decision{}
	}

	checks := []func(string, Context) Decision{
		checkMoneyBilling,
		checkEgress,
		checkSecretRead,
		checkProdDeploy,
		checkWorktreeEscape,
	}
	for _, check := range checks {
		if decision := check(cmd, ctx); decision.Stopped {
			return decision
		}
	}
	return Decision{}
}

func stop(category Category, pattern, detail string) Decision {
	return Decision{
		Stopped:  true,
		Category: category,
		Pattern:  pattern,
		Reason:   fmt.Sprintf("runtime action hard floor: %s (%s)", detail, pattern),
	}
}

func checkMoneyBilling(cmd string, _ Context) Decision {
	for _, item := range moneyBillingPatterns {
		if item.re.MatchString(cmd) {
			return stop(CategoryMoneyBilling, item.pattern,
				"money/billing command requires human approval")
		}
	}
	return Decision{}
}

// checkEgress stops commands that open a network connection to a destination
// other than loopback. The syntax-aware classification lives in egress.go; it
// separates text a command merely carries from commands that can run.
func checkEgress(cmd string, _ Context) Decision {
	if !egressToolPattern.MatchString(cmd) {
		return Decision{}
	}
	if egressFloorExempted() {
		return Decision{}
	}
	return scanEgress(cmd, 0)
}

// legacyCheckEgress is the egress heuristic as it was before issue #431. It
// matches network-tool names, URLs and remote-host shapes anywhere in the text
// it is given, with no notion of what that text does. It is neither a proof
// that the text is dangerous nor that it is safe. scanEgress applies it to the
// parts of a command that can execute, and to a command whose syntax it cannot
// delimit, where it gives exactly the decision the floor gave before.
func legacyCheckEgress(cmd string) Decision {
	if !egressToolPattern.MatchString(cmd) {
		return Decision{}
	}

	lower := strings.ToLower(cmd)

	for _, match := range urlPattern.FindAllStringSubmatch(cmd, -1) {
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

	if strings.Contains(lower, "scp ") || strings.Contains(lower, "rsync ") {
		for _, match := range remoteHostPattern.FindAllStringSubmatch(cmd, -1) {
			host := strings.ToLower(match[1])
			if !isAllowlistedHost(host) {
				return stop(CategoryEgress, match[0],
					"remote copy/sync requires human approval")
			}
		}
	}

	if strings.Contains(lower, "nc ") {
		fields := strings.Fields(cmd)
		for i, field := range fields {
			if strings.EqualFold(field, "nc") && i+1 < len(fields) {
				host := strings.ToLower(fields[i+1])
				if !isAllowlistedHost(host) {
					return stop(CategoryEgress, "nc "+host,
						"network connection to non-allowlisted host requires human approval")
				}
			}
		}
	}

	if decision := checkCurlWgetSchemelessHosts(cmd); decision.Stopped {
		return decision
	}

	return Decision{}
}

func egressFloorExempted() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("HARNESS_RUNTIME_FLOOR_EGRESS")), "off")
}

func checkCurlWgetSchemelessHosts(cmd string) Decision {
	fields := strings.Fields(cmd)
	// A --resolve or --connect-to argument pins a name to an address, which
	// makes that name a real destination however its final label looks. It is
	// checked first because the pinned name is not shaped like a URL token and
	// would otherwise slip past the scan below.
	if host := pinnedHost(fields); host != "" {
		return stop(CategoryEgress, host,
			"external network egress requires human approval")
	}
	for i, field := range fields {
		if !strings.EqualFold(field, "curl") && !strings.EqualFold(field, "wget") {
			continue
		}
		for j := i + 1; j < len(fields); j++ {
			token := fields[j]
			if strings.HasPrefix(token, "-") {
				continue
			}
			authority := extractHostAuthority(token)
			if authority == "" || isAllowlistedHost(authority) {
				continue
			}
			if schemelessHostAuthority.MatchString(authority) && isHostLabel(authorityTLD(authority)) {
				return stop(CategoryEgress, token,
					"external network egress requires human approval")
			}
		}
	}
	return Decision{}
}

// pinnedHost returns the hostname named by a --resolve or --connect-to
// argument, or "" when neither appears.
func pinnedHost(fields []string) string {
	for i, field := range fields {
		name, value := field, ""
		if eq := strings.Index(field, "="); eq >= 0 {
			name, value = field[:eq], field[eq+1:]
		}
		key := strings.ToLower(name)
		if !hostPinFlags[key] {
			continue
		}
		if value == "" && i+1 < len(fields) {
			value = fields[i+1]
		}
		value = strings.Trim(value, `"'`)
		parts := strings.Split(value, ":")
		// --connect-to HOST1:PORT1:HOST2:PORT2. An empty HOST1 matches every
		// host, and curl then connects to HOST2, so HOST2 is the destination
		// and is what has to be named here. Verified against curl 8.7.1:
		// `--connect-to ::<name>:<port>` resolves <name> and sends the request
		// there. For --resolve an empty host is accepted but matches nothing,
		// so curl connects to no one and there is nothing to catch.
		if key == "--connect-to" && parts[0] == "" && len(parts) > 2 && parts[2] != "" {
			return parts[2]
		}
		if parts[0] != "" {
			return parts[0]
		}
	}
	return ""
}

// authorityTLD returns the final label of a schemeless authority, ignoring a
// trailing port, or "" when there is no label to test.
func authorityTLD(authority string) string {
	host := authority
	if colon := strings.LastIndex(host, ":"); colon >= 0 {
		host = host[:colon]
	}
	if dot := strings.LastIndex(host, "."); dot >= 0 {
		return host[dot+1:]
	}
	return ""
}

// isHostLabel reports whether label is one that names a host: either a
// top-level domain in the IANA root zone, or a special-use name that resolves
// without being delegated.
//
// This is what separates a host from a filename. late.txt, config.json and
// http.server match the host shape but end in labels that are neither, so they
// are not hosts. evil.sh ends in a real ccTLD, and internal names like
// metadata.google.internal or printer.local resolve on their networks, so both
// stay denied. That matters because a schemeless curl defaults to http.
func isHostLabel(label string) bool {
	if label == "" {
		return false
	}
	label = strings.ToLower(label)
	if _, ok := specialUseLabels[label]; ok {
		return true
	}
	_, ok := registeredTLDs[label]
	return ok
}

func extractHostAuthority(token string) string {
	token = strings.Trim(token, `"'`)
	if slash := strings.Index(token, "/"); slash >= 0 {
		token = token[:slash]
	}
	return strings.ToLower(token)
}

func isAllowlistedHost(host string) bool {
	host = strings.Trim(host, `"'`)
	host = strings.TrimSuffix(host, ":")
	if host == "localhost" || host == "127.0.0.1" {
		return true
	}
	if strings.HasPrefix(host, "localhost:") || strings.HasPrefix(host, "127.0.0.1:") {
		return true
	}
	return false
}

func checkSecretRead(cmd string, ctx Context) Decision {
	// Scan only the executable portion of the command, not heredoc bodies or
	// comments. A secret filename that appears purely as document text (e.g.
	// inside a `<<'EOF' ... EOF` block, or after `#`) is not an actual read and
	// must not trip the floor. The read verb + indicator still fire on real
	// reads like `cat .env`.
	scannable := shellscan.StripNonExecutableText(cmd)
	if !secretReadVerbs.MatchString(scannable) {
		return Decision{}
	}
	if !hasSecretReadVerb(scannable) {
		return Decision{}
	}

	indicators := []struct {
		pattern string
		re      *regexp.Regexp
	}{
		{"~/.aws", regexp.MustCompile(`(?i)~/.aws|/\.aws/`)},
		{"~/.ssh", regexp.MustCompile(`(?i)~/.ssh|/\.ssh/`)},
		{".env", regexp.MustCompile(`(?i)(?:^|[\s/])\.env(?:\b|/)`)},
		{"*.pem", regexp.MustCompile(`(?i)\.pem\b`)},
		{"*.key", regexp.MustCompile(`(?i)\.key\b`)},
		{"credentials", regexp.MustCompile(`(?i)\bcredentials\b`)},
	}

	// Phase 108: an operator can pre-authorize known-safe secret paths so a
	// declared pipeline is not stalled mid-run. Deny unless EVERY matched secret
	// path is explicitly allowlisted; an unlisted secret still denies.
	allow := secretAllowPatterns(ctx)
	for _, item := range indicators {
		for _, loc := range item.re.FindAllStringIndex(scannable, -1) {
			token := enclosingToken(scannable, loc[0])
			if !isAllowlistedSecretPath(token, allow) {
				return stop(CategorySecretRead, item.pattern,
					"credential or secret read requires human approval")
			}
		}
	}
	return Decision{}
}

// hasSecretReadVerb reports whether scannable still contains a secret-read
// verb after write-only cat invocations are ignored. Write-only means that
// cat has zero positional file operands, no stdin redirect "<", and only
// stdout/heredoc redirects (">", ">>", "<<"). Ambiguous tokenization fails
// closed (treat cat as a read verb). cp/sed/grep/head/tail are unchanged.
func hasSecretReadVerb(scannable string) bool {
	if secretReadVerbsExceptCat.MatchString(scannable) {
		return true
	}
	invocations, ok := shellscan.InspectVerbInvocations(scannable, "cat")
	if !ok || len(invocations) == 0 {
		return true
	}
	for _, inv := range invocations {
		if !isWriteOnlyCat(inv) {
			return true
		}
	}
	return false
}

func isWriteOnlyCat(inv shellscan.VerbInvocation) bool {
	if len(inv.Positional) > 0 {
		return false
	}
	if len(inv.Redirects) == 0 {
		return false
	}
	for _, redir := range inv.Redirects {
		if redir != ">" && redir != ">>" && redir != "<<" && redir != "&>" && redir != "&>>" && redir != ">&" {
			return false
		}
	}
	return true
}

// secretAllowPatterns returns the operator-declared secret-read allowlist from
// HARNESS_RUNTIME_FLOOR_SECRET_ALLOW (comma-separated path prefixes / globs)
// plus project-local .claude-code-harness.config.json runtimefloor.secretAllow.
// Empty entries, blanket wildcards ("*" / "**"), and root-equivalent prefixes
// ("/" / "~" / "~/") are dropped: the allowlist only relaxes EXPLICITLY
// declared paths and never turns the whole category off.
// If a project config exists but cannot be parsed, fail safe by ignoring all
// declarations, including env, so secret-read stays deny-by-default.
func secretAllowPatterns(ctx Context) []string {
	if configAllow, found, ok := configSecretAllowPatterns(ctx); found {
		if !ok {
			return nil
		}
		return append(envSecretAllowPatterns(), configAllow...)
	}
	return envSecretAllowPatterns()
}

func envSecretAllowPatterns() []string {
	raw := os.Getenv("HARNESS_RUNTIME_FLOOR_SECRET_ALLOW")
	if raw == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(strings.Trim(strings.TrimSpace(p), `"'`))
		if invalidSecretAllowPattern(p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

type runtimeFloorConfig struct {
	RuntimeFloor struct {
		SecretAllow []string `json:"secretAllow"`
		ReleaseAuto bool     `json:"releaseAuto"`
	} `json:"runtimefloor"`
}

// releaseAutoEnabled reports whether the project declares autonomous release
// completion via .claude-code-harness.config.json runtimefloor.releaseAuto.
// Config absent, unparseable, or explicitly false → false (fail-safe).
func releaseAutoEnabled(ctx Context) bool {
	_, configPath, found := resolveProjectRoot(ctx)
	if !found {
		return false
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return false
	}
	var cfg runtimeFloorConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return false
	}
	return cfg.RuntimeFloor.ReleaseAuto
}

func configSecretAllowPatterns(ctx Context) ([]string, bool, bool) {
	projectRoot, configPath, found := resolveProjectRoot(ctx)
	if !found {
		return nil, false, true
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, true, false
	}
	var cfg runtimeFloorConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, true, false
	}
	rootAbs, err := filepath.Abs(projectRoot)
	if err != nil {
		rootAbs = filepath.Clean(projectRoot)
	}
	rootAbs = filepath.Clean(rootAbs)
	// The symlink-boundary check below compares an EvalSymlinks()-resolved
	// declaration path against the root. On macOS /var is itself a symlink to
	// /private/var, so resolving an ordinary in-worktree file (no declared
	// symlink at all) yields a path under /private/var while rootAbs is still
	// under /var — comparing that against the unresolved rootAbs would deny
	// every existing file. Resolve the root once with the same function so
	// both sides of the comparison are in the same coordinate space.
	rootResolved, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		rootResolved = rootAbs
	}
	rootResolved = filepath.Clean(rootResolved)

	var out []string
	for _, raw := range cfg.RuntimeFloor.SecretAllow {
		p := strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), `"'`))
		if invalidSecretAllowPattern(p) {
			continue
		}
		if filepath.IsAbs(p) {
			abs, err := filepath.Abs(p)
			if err != nil {
				abs = filepath.Clean(p)
			}
			abs = filepath.Clean(abs)
			if !pathUnderWorktree(abs, rootAbs) {
				continue
			}
			if !secretAllowSymlinkStaysInWorktree(abs, rootResolved) {
				continue
			}
			out = append(out, abs)
			continue
		}
		// Resolve relative declarations against the project root and enforce
		// the same worktree-boundary check as the absolute-path branch above.
		// A raw string check on p (e.g. rejecting a leading "..") is not
		// sufficient: multi-segment escapes ("a/../../etc") or platform
		// separator quirks can still resolve outside rootAbs after Join, so
		// the check must run on the resolved path, not the declaration text.
		joined := filepath.Clean(filepath.Join(rootAbs, filepath.Clean(p)))
		if !pathUnderWorktree(joined, rootAbs) {
			continue
		}
		if !secretAllowSymlinkStaysInWorktree(joined, rootResolved) {
			continue
		}
		out = append(out, joined)
	}
	return out, true, true
}

// secretAllowSymlinkStaysInWorktree reports whether a worktree-bound
// secretAllow declaration stays inside the worktree after symlinks are
// resolved. rootResolved must already be EvalSymlinks()-resolved (or its
// EvalSymlinks fallback) so both sides of the comparison are in the same
// coordinate space — see the comment in configSecretAllowPatterns about the
// macOS /var -> /private/var symlink. This closes an escape where a
// declaration names a path that is textually inside the worktree but is (or
// contains) a symlink pointing outside it (same class of escape as Phase
// 126.4's R05 use of EvalSymlinks). Symlink resolution is used ONLY to
// decide pass/deny here — the allowlist itself must keep storing the
// operator's DECLARED path (the caller appends its own `abs`/`joined` value,
// not this function's return), because isAllowlistedSecretPath() matches the
// token the command names against declared patterns via strings.HasPrefix.
// Substituting the resolved realpath into the allowlist would both (a) stop
// matching the operator's own declared path (regression) and (b) start
// matching the realpath even though the operator never declared it
// (widening) — the declaration and the allowlist entry must refer to the
// same path. If the symlink cannot be resolved (path does not exist yet,
// permission error, etc.) this reports true — fail-safe here means "do not
// widen the allowlist" for a resolved escape, not "silently drop a
// legitimate not-yet-created declaration".
func secretAllowSymlinkStaysInWorktree(path, rootResolved string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return true
	}
	return pathUnderWorktree(filepath.Clean(resolved), rootResolved)
}

func resolveProjectRoot(ctx Context) (string, string, bool) {
	start := strings.TrimSpace(ctx.WorktreeRoot)
	if start == "" {
		var err error
		start, err = os.Getwd()
		if err != nil {
			return "", "", false
		}
	}
	abs, err := filepath.Abs(start)
	if err != nil {
		abs = filepath.Clean(start)
	}
	info, err := os.Stat(abs)
	if err == nil && !info.IsDir() {
		abs = filepath.Dir(abs)
	}
	for {
		candidate := filepath.Join(abs, ".claude-code-harness.config.json")
		if _, err := os.Stat(candidate); err == nil {
			return abs, candidate, true
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return "", "", false
		}
		abs = parent
	}
}

func invalidSecretAllowPattern(p string) bool {
	return p == "" || p == "*" || p == "**" || p == "/" || p == "~" || p == "~/"
}

// isAllowlistedSecretPath reports whether a secret path token is covered by an
// operator-declared allowlist entry. ~/ is expanded on both the token and the
// pattern before prefix/glob matching. An empty allowlist never matches.
func isAllowlistedSecretPath(token string, patterns []string) bool {
	if token == "" || len(patterns) == 0 {
		return false
	}
	token = strings.Trim(token, `"'`)
	token = expandTildeSecretToken(token)
	for _, pat := range patterns {
		if invalidSecretAllowPattern(pat) {
			continue
		}
		expanded, drop := expandTildeSecretPattern(pat)
		if drop {
			continue
		}
		pat = expanded
		if strings.HasPrefix(token, pat) {
			return true
		}
		if ok, _ := filepath.Match(pat, token); ok {
			return true
		}
		if ok, _ := filepath.Match(pat, filepath.Base(token)); ok {
			return true
		}
	}
	return false
}

// expandTildeSecretToken expands a leading ~/ on a command token via
// expandPathTarget (Join-cleans . / ..) so ~/LocalWork/./app/.env still
// matches an allow prefix home/LocalWork/. Home resolution failure keeps
// the lexical form. $HOME, ~user, and os.ExpandEnv are not expanded.
func expandTildeSecretToken(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	expanded, ok := expandPathTarget(path)
	if !ok || expanded == "" {
		return path
	}
	if strings.HasSuffix(path, "/") && !strings.HasSuffix(expanded, string(filepath.Separator)) {
		expanded += string(filepath.Separator)
	}
	return expanded
}

// expandTildeSecretPattern expands a leading ~/ on an allowlist pattern by
// concatenating home + "/" + rest without Join-clean, so ~/. / ~/./ / ~// /
// ~/.. cannot collapse into $HOME or its parent. Trailing slash is kept.
// After expansion, a tilde pattern that is /, $HOME, $HOME/, or not strictly
// inside $HOME is dropped (all-open). Non-tilde patterns are unchanged.
// Home resolution failure keeps the lexical form (fail-closed).
func expandTildeSecretPattern(path string) (string, bool) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, false
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path, false
	}
	var expanded string
	if path == "~" {
		expanded = home
	} else {
		expanded = home + "/" + strings.TrimPrefix(path, "~/")
	}
	if tildePatternNotStrictlyInsideHome(expanded, home) {
		return path, true
	}
	return expanded, false
}

func tildePatternNotStrictlyInsideHome(expanded, home string) bool {
	home = filepath.Clean(home)
	cleaned := filepath.Clean(expanded)
	if cleaned == string(filepath.Separator) || cleaned == home {
		return true
	}
	if expanded == home || expanded == home+string(filepath.Separator) {
		return true
	}
	return !strings.HasPrefix(cleaned, home+string(filepath.Separator))
}

// enclosingToken extracts the whitespace-delimited token of s that contains byte
// position idx. Used to recover the concrete secret file path around an indicator
// match so it can be checked against the allowlist.
func enclosingToken(s string, idx int) string {
	if idx < 0 || idx >= len(s) {
		return ""
	}
	isSep := func(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '=' }
	start := idx
	for start > 0 && !isSep(s[start-1]) {
		start--
	}
	end := idx
	for end < len(s) && !isSep(s[end]) {
		end++
	}
	return s[start:end]
}

func checkProdDeploy(cmd string, ctx Context) Decision {
	if ghReleaseDeletePattern.re.MatchString(cmd) {
		return stop(CategoryProdDeploy, ghReleaseDeletePattern.pattern,
			"production deploy or publish requires human approval")
	}

	releaseAuto := releaseAutoEnabled(ctx)

	for _, item := range prodDeployPatterns {
		if releaseAuto && prodDeployReleaseAutoBypass[item.pattern] {
			continue
		}
		if item.re.MatchString(cmd) {
			return stop(CategoryProdDeploy, item.pattern,
				"production deploy or publish requires human approval")
		}
	}
	return Decision{}
}

func checkWorktreeEscape(cmd string, ctx Context) Decision {
	if ctx.WorktreeRoot == "" {
		return Decision{}
	}
	dangerous, targets := shellscan.DangerousRemoval(cmd)
	if !dangerous {
		return Decision{}
	}

	worktreeRoot, err := filepath.Abs(ctx.WorktreeRoot)
	if err != nil {
		worktreeRoot = filepath.Clean(ctx.WorktreeRoot)
	}

	for _, target := range targets {
		expanded, ok := expandPathTarget(target)
		if !ok {
			continue
		}
		abs, err := filepath.Abs(expanded)
		if err != nil {
			abs = filepath.Clean(expanded)
		}
		if pathUnderWorktree(abs, worktreeRoot) {
			continue
		}
		if shellscan.IsAllowlistedTempPath(abs) {
			continue
		}
		return stop(CategoryWorktreeEscape, "rm "+target,
			"destructive command outside task worktree requires human approval")
	}
	return Decision{}
}

func expandPathTarget(target string) (string, bool) {
	if strings.HasPrefix(target, "~/") || target == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		if target == "~" {
			return home, true
		}
		return filepath.Join(home, strings.TrimPrefix(target, "~/")), true
	}
	if strings.HasPrefix(target, "/") {
		return target, true
	}
	return "", false
}

func pathUnderWorktree(path, worktreeRoot string) bool {
	cleanPath := filepath.Clean(path)
	cleanRoot := filepath.Clean(worktreeRoot)
	if cleanPath == cleanRoot {
		return true
	}
	return strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator))
}
