package syncer

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// rsyncRuleLimit is the length in bytes from which rsync drops a rule: it
// prints a warning and still exits 0.
const rsyncRuleLimit = 1024

// rsyncDirective is a prefix rsync reads as an instruction: it turns the rest
// of the line into an exclude or an include.
var rsyncDirective = regexp.MustCompile(`^[-+][ _]`)

// refuseFilterRule refuses a rule that rsync would read as an instruction, with
// the locale of its machine, or not at all. sent is the rule as rsync gets it.
func refuseFilterRule(rule, sent string) error {
	if strings.Contains(rule, "\x00") {
		return fmt.Errorf("filter rule %q holds a NUL byte; remove it", rule)
	}
	if len(sent) >= rsyncRuleLimit {
		return fmt.Errorf("filter rule %.60q...: rsync gets it as %d bytes and ignores a rule of %d or more; shorten it or split it", rule, len(sent), rsyncRuleLimit)
	}
	if rule == "!" {
		return fmt.Errorf("filter rule %q: rsync would clear every earlier rule, built-in secret excludes included; remove the line", rule)
	}
	if rsyncDirective.MatchString(rule) {
		return fmt.Errorf("filter rule %q: dot reserves these first two characters, which rsync can read as an instruction; put a pattern to keep in allow.txt or include.txt and a pattern to leave out in ignore.txt, without them, or write [-] or [+] for a name that starts with that sign", rule)
	}
	if hasPosixClass(rule) {
		return fmt.Errorf("filter rule %q: a class like [:alpha:] can match different names on each machine; write the characters out, such as [a-zA-Z]", rule)
	}
	return nil
}

// hasPosixClass reports a named character class inside a bracket set,
// [[:alpha:]]. [:alpha:] alone is a set of ordinary characters.
func hasPosixClass(rule string) bool {
	for rule != "" {
		n := 1
		switch rule[0] {
		case '\\':
			n = min(2, len(rule))
		case '[':
			_, rest, _, class := matchBracket(rule[1:], 0)
			if class {
				return true
			}
			n = len(rule) - len(rest)
		}
		rule = rule[n:]
	}
	return false
}

// CheckFilterRules refuses the operator's rules that rsync would read
// differently from the Go filter. Both the Go filter and every rsync run go
// through it (#804).
func CheckFilterRules(cfg *Config) error {
	for _, path := range []string{cfg.ExcludesFile, cfg.IgnoreFile} {
		if _, err := cfg.excludeRules(path); err != nil {
			return err
		}
	}
	for _, layer := range filterRuleLayers(cfg) {
		if err := layer.check(); err != nil {
			return err
		}
	}
	return nil
}

// ruleLayer is a filter file whose rules the config already holds.
type ruleLayer struct {
	file  string
	rules []string
	fold  bool // rsync gets the rules through rsyncCaseFoldPattern
}

// filterRuleLayers returns allow.txt, then include.txt.
func filterRuleLayers(cfg *Config) []ruleLayer {
	return []ruleLayer{
		{cmp.Or(cfg.AllowFile, localAllowName), cfg.AllowPatterns, false},
		{cmp.Or(cfg.IncludeFile, localIncludeName), cfg.IncludePatterns, true},
	}
}

func (l ruleLayer) check() error {
	for _, rule := range l.rules {
		rule = strings.TrimSpace(rule)
		sent := rule
		if l.fold {
			sent = rsyncCaseFoldPattern(rule)
		}
		if err := refuseFilterRule(rule, sent); err != nil {
			return fmt.Errorf("%s: %w", l.file, err)
		}
	}
	return nil
}

type syncFilter struct {
	mode            FilterMode
	submodules      []string         // sorted relpaths — excluded wholesale, synced via Git
	worktrees       []string         // linked-worktree roots (peer profile only, sticky)
	shared          []string         // shared-exclude paths, literal (dot sync shared add)
	allowPatterns   []excludePattern // allow.txt + env-template builtins — win over the secrets layer
	allowParents    []excludePattern // parent-dir includes of anchored allow patterns
	secretPatterns  []excludePattern // overridable deny-by-default secrets layer
	excludePatterns []excludePattern
	tracked         map[string]bool // tracked ∪ baseline — include layer
	includePatterns []excludePattern
}

type excludePattern struct {
	raw  string
	base string
}

// newSyncFilter builds the Go-side twin of commonArgs' rsync filter chain.
// The two MUST agree layer for layer — PlanPush previews what rsync will do.
func newSyncFilter(cfg *Config, _ string) (*syncFilter, error) {
	if err := CheckFilterRules(cfg); err != nil {
		return nil, err
	}
	f := &syncFilter{mode: normalizeFilterMode(cfg.FilterMode)}

	local := strings.TrimRight(cfg.LocalPath, "/")
	f.submodules = gitSubmodulePaths(local)
	if cfg.IncludeSubmodules {
		f.submodules = nil
	}
	// The linked-worktree layer mirrors rf.WorktreesDyn in commonArgs: peer
	// profile only, ahead of the allow layer so a worktree path cannot be
	// re-included (same as submodules).
	if cfg.Profile == PeerProfile {
		f.worktrees = cfg.WorktreeExcludes
	}

	for _, p := range cfg.AllowPatterns {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "#") {
			continue
		}
		for _, dir := range allowParentDirs(p) {
			f.allowParents = append(f.allowParents, excludePattern{raw: dir})
		}
		f.allowPatterns = append(f.allowPatterns, excludePattern{raw: p})
	}
	for _, p := range secretAllowBuiltins {
		f.allowPatterns = append(f.allowPatterns, excludePattern{raw: p})
	}
	for _, p := range secretExcludePatterns {
		f.secretPatterns = append(f.secretPatterns, excludePattern{raw: p})
	}

	for _, path := range []string{cfg.ExcludesFile, cfg.IgnoreFile} {
		patterns, err := cfg.excludeRules(path)
		if err != nil {
			return nil, err
		}
		f.excludePatterns = append(f.excludePatterns, patterns...)
	}
	for _, p := range cfg.ExtraExcludes {
		f.excludePatterns = append(f.excludePatterns, excludePattern{raw: p})
	}

	if f.mode == FilterModeInclude {
		patterns := cfg.IncludePatterns
		if len(patterns) == 0 {
			var err error
			patterns, err = loadPatternFileOrDefault(cfg.IncludeFile, LoadDefaultIncludePatterns)
			if err != nil {
				return nil, err
			}
		}
		for _, p := range patterns {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			f.includePatterns = append(f.includePatterns, excludePattern{raw: rsyncCaseFoldPattern(p)})
		}
		// Tracked ∪ baseline include layer (mirrors tracked-includes.dyn.conf).
		f.tracked = trackedForSync(cfg)
		if cfg.LocalPaths != nil {
			if baseline, err := LoadBaselineManifest(cfg.LocalPaths.BaselineFile); err == nil {
				for rel := range baseline {
					f.tracked[rel] = true
				}
			}
		}
		// The include layer leaves out a name that cannot be one filter line
		// (MaterializeTrackedIncludesFile), so the plan does not admit it
		// through this layer either (#228).
		for rel := range f.tracked {
			if _, err := literalRsyncPattern(normalizeRel(rel)); err != nil {
				delete(f.tracked, rel)
			}
		}
	}

	shared, err := ScanShared(strings.TrimRight(cfg.MirrorPath, "/"), cfg.SharedExcludes)
	if err != nil {
		return nil, err
	}
	for _, e := range shared {
		if rel := normalizeRel(e.RelPath); rel != "" {
			f.shared = append(f.shared, rel)
		}
	}
	return f, nil
}

// excludeRules returns the rules of exclude.txt or ignore.txt as this run first
// read them. An edit during the run would otherwise reach rsync unchecked, or
// make the transfer differ from the plan (#810).
func (c *Config) excludeRules(path string) ([]excludePattern, error) {
	if rules, ok := c.excludeRead[path]; ok {
		return rules, nil
	}
	rules, err := loadExcludeFile(path, "")
	if err != nil {
		return nil, err
	}
	if c.excludeRead == nil {
		c.excludeRead = map[string][]excludePattern{}
	}
	c.excludeRead[path] = rules
	return rules, nil
}

// forgetExcludeRules ends the run that excludeRules serves. The next run on the
// same Config reads the files again.
func (c *Config) forgetExcludeRules() { c.excludeRead = nil }

// requireFilterFiles refuses a store that lost exclude.txt or ignore.txt. It
// names both when both are gone: the command that restores one writes a default
// for the other.
func requireFilterFiles(cfg *Config) error {
	var problems []error
	var missing []string
	for _, path := range []string{cfg.ExcludesFile, cfg.IgnoreFile} {
		rules, err := cfg.excludeRules(path)
		if err != nil {
			problems = append(problems, err)
		} else if path != "" && rules == nil {
			missing = append(missing, path)
		}
	}
	switch len(missing) {
	case 1:
		problems = append(problems, fmt.Errorf("filter file %s is missing; restore it, empty if it needs no rules, before the next sync writes a default one", missing[0]))
	case 2:
		problems = append(problems, fmt.Errorf("filter files %s and %s are missing; restore both, empty if they need no rules, before the next sync or `dot sync filters set` writes default ones", missing[0], missing[1]))
	}
	return errors.Join(problems...)
}

// materializeOperatorExcludes writes the checked rules of exclude.txt, then of
// ignore.txt, to one file under dir. rsync reads that file, not the originals.
// A preview can run before the store exists. It then gets a path in its own dir
// that holds no file, so an rsync that does run fails on it.
func materializeOperatorExcludes(cfg *Config, dir string, dryRun bool) (string, error) {
	if !dryRun {
		if err := requireFilterFiles(cfg); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	b.WriteString("# Auto-generated by `dot sync` — do not edit.\n")
	b.WriteString("# The rules of exclude.txt, then of ignore.txt, as this run read them.\n")
	for _, path := range []string{cfg.ExcludesFile, cfg.IgnoreFile} {
		rules, err := cfg.excludeRules(path)
		if err != nil {
			return "", err
		}
		if path != "" && rules == nil {
			return filepath.Join(dir, "missing-"+filepath.Base(path)), nil
		}
		for _, rule := range rules {
			b.WriteString(rule.raw + "\n")
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating store dir: %w", err)
	}
	out := filepath.Join(dir, localOperatorDynName)
	if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
		return "", fmt.Errorf("writing %s: %w", out, err)
	}
	return out, nil
}

// loadExcludeFile reads exclude.txt or ignore.txt the way rsync reads it from
// --exclude-from, and refuses a line the two would read differently. It returns
// nil only when there is no file to read.
func loadExcludeFile(path, base string) ([]excludePattern, error) {
	if path == "" {
		return nil, nil
	}
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w; make sure that it is a file this user can read and that this user can enter the directories above it, then retry", err)
	}

	out := []excludePattern{}
	for _, line := range strings.Split(string(content), "\n") {
		// One rsync ends a line at a carriage return, so a comment can hide a
		// rule behind it. Another takes it as part of the pattern.
		if strings.Contains(line, "\r") {
			return nil, fmt.Errorf("%s: line %q holds a carriage return; save the file with LF line endings", path, line)
		}
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if err := refuseFilterRule(line, line); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if line != strings.Trim(line, " \t") {
			return nil, fmt.Errorf("%s: filter rule %q: rsync takes a space or tab at the start or end of a line as part of the pattern; remove it", path, line)
		}
		out = append(out, excludePattern{raw: line, base: base})
	}
	return out, nil
}

// shouldSkip mirrors the rsync filter chain in commonArgs, layer for layer:
// always-excluded state paths and Drive metadata, submodules, linked worktrees (peer only),
// allow re-includes, secrets deny-by-default, static/shared excludes, then
// (include mode) directory traversal, tracked ∪ baseline includes, the
// binary allowlist, and the final catch-all.
func (f *syncFilter) shouldSkip(_ string, rel string, isDir bool) bool {
	rel = normalizeRel(rel)
	if rel == "" || rel == "." {
		return false
	}
	return isAlwaysExcluded(rel) || f.skipPastFixedNames(rel, isDir)
}

// skipPastFixedNames is shouldSkip without the always-excluded names. The named
// copy of a folder below a worktree folder asks it, since such a name in the
// path of the folder holds nothing below it back. rel is normalized.
func (f *syncFilter) skipPastFixedNames(rel string, isDir bool) bool {
	if isDriveMetadataPath(rel) {
		return true
	}
	for _, sub := range f.submodules {
		if rel == sub || strings.HasPrefix(rel, sub+"/") {
			return true
		}
	}
	for _, wt := range f.worktrees {
		if rel == wt || strings.HasPrefix(rel, wt+"/") {
			return true
		}
	}
	// Allow layer: explicit re-includes beat everything below, and their
	// literal parent dirs stay traversable even when a later layer would
	// exclude them (the parent-dir includes, matched as rsync gets them).
	for _, p := range f.allowParents {
		if p.matches(rel, isDir) {
			return false
		}
	}
	for _, p := range f.allowPatterns {
		if p.matches(rel, isDir) {
			return false
		}
	}
	for _, p := range f.secretPatterns {
		if p.matches(rel, isDir) {
			return true
		}
	}
	for _, p := range f.excludePatterns {
		if p.matches(rel, isDir) {
			return true
		}
	}
	// Shared entries are literal paths, matched the way rsync reads their
	// escaped `/path`, `/path/` and `/path/**` lines (#228). The last keeps
	// descendants out where an allow re-include above opened the folder.
	for _, s := range f.shared {
		if rel == s || strings.HasPrefix(rel, s+"/") {
			return true
		}
	}
	if f.mode == FilterModeExclude {
		return false
	}
	if isDir {
		return false
	}
	if f.tracked[rel] {
		return false
	}
	for _, p := range f.includePatterns {
		if p.matches(rel, false) {
			return false
		}
	}
	return true
}

// shouldSkipFileOrAncestor checks a file together with every directory rsync
// must traverse to reach it. A directory-only rule such as /archive/ does not
// match archive/old.bin when evaluated as a file, but rsync never visits that
// file because the parent directory was excluded first.
func (f *syncFilter) shouldSkipFileOrAncestor(rel string) bool {
	rel = normalizeRel(rel)
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		if f.shouldSkip("", strings.Join(parts[:i], "/"), true) {
			return true
		}
	}
	return f.shouldSkip("", rel, false)
}

func (p excludePattern) matches(rel string, isDir bool) bool {
	rel = normalizeRel(rel)
	base := normalizeRel(p.base)
	subRel := rel
	if base != "" {
		if rel == base {
			subRel = ""
		} else if strings.HasPrefix(rel, base+"/") {
			subRel = strings.TrimPrefix(rel, base+"/")
		} else {
			return false
		}
	}

	raw := filepath.ToSlash(p.raw)
	anchored := strings.HasPrefix(raw, "/")
	raw = strings.TrimPrefix(raw, "/")
	dirOnly := strings.HasSuffix(raw, "/")
	raw = strings.TrimSuffix(raw, "/")
	if raw == "" {
		return false
	}
	if dirOnly && !isDir {
		return false
	}
	// A rule read differently here than by rsync hides paths from one inventory
	// only, and the plan then reads them as deletions (#802, #804).
	if strings.Contains(raw, "**") {
		return matchStarStar(raw, subRel, anchored, isDir)
	}
	// rsync compares a rule without wildcards as plain text, backslash included.
	match := func(name string) bool { return name == raw }
	if strings.ContainsAny(raw, "*?[") {
		match = func(name string) bool { return wildmatch(raw, name) == wildYes }
	}
	if anchored {
		return match(subRel)
	}
	// Otherwise rsync compares as many components from the end of the path as
	// the rule has: x the last one, foo/*.log also a/foo/x.log (#233). It counts
	// a slash inside brackets too. What is below a matching directory is out
	// because nothing descends into it.
	start := len(subRel)
	for n := strings.Count(raw, "/"); n >= 0; n-- {
		if start < 0 {
			return false
		}
		start = strings.LastIndexByte(subRel[:start], '/')
	}
	return match(subRel[start+1:])
}

// matchStarStar matches a pattern holding ** the way rsync 3.x does
// (rule_matches in exclude.c). raw has its leading and trailing slash cut.
// P/** covers what is below P but not P itself: reporting P would prune it and
// skip a file below that an allow rule keeps.
func matchStarStar(raw, rel string, anchored, isDir bool) bool {
	if rel == "" {
		return false
	}
	// A leading **/ also matches at the root.
	leading := !anchored && strings.HasPrefix(raw, "**")
	if leading {
		rel = "/" + rel
	}
	// A trailing /*** matches the directory as well as its contents.
	if isDir && strings.HasSuffix(raw, "***") {
		rel += "/"
	}
	for {
		if wildmatch(raw, rel) == wildYes {
			return true
		}
		// An unanchored pattern may start at any path component.
		slash := strings.IndexByte(rel, '/')
		if anchored || leading || slash < 0 {
			return false
		}
		rel = rel[slash+1:]
	}
}

type wildResult int

const (
	wildNo wildResult = iota
	wildYes
	// wildAbort: the text ran out, so no later start can match either.
	wildAbort
	// wildAbortToStarStar: a * met a slash; only an enclosing ** can go on.
	wildAbortToStarStar
)

// wildmatch is rsync's dowild (lib/wildmatch.c): byte-wise, * and ? stop at a
// slash, ** does not. The abort results keep several stars from backtracking
// exponentially.
func wildmatch(pattern, text string) wildResult {
	for pattern != "" {
		if text == "" && pattern[0] != '*' {
			return wildAbort
		}
		switch pattern[0] {
		case '*':
			cross := strings.HasPrefix(pattern, "**")
			pattern = strings.TrimLeft(pattern, "*")
			if pattern == "" {
				if cross || !strings.Contains(text, "/") {
					return wildYes
				}
				return wildAbortToStarStar
			}
			for ; text != ""; text = text[1:] {
				got := wildmatch(pattern, text)
				if got != wildNo && (!cross || got != wildAbortToStarStar) {
					return got
				}
				if got == wildNo && !cross && text[0] == '/' {
					return wildAbortToStarStar
				}
			}
			return wildAbort
		case '?':
			if text[0] == '/' {
				return wildNo
			}
		case '[':
			ok, rest, closed, _ := matchBracket(pattern[1:], text[0])
			if !closed {
				return wildAbort
			}
			if !ok {
				return wildNo
			}
			pattern, text = rest, text[1:]
			continue
		case '\\':
			pattern = pattern[1:]
			if pattern == "" || pattern[0] != text[0] {
				return wildNo
			}
		default:
			if pattern[0] != text[0] {
				return wildNo
			}
		}
		pattern, text = pattern[1:], text[1:]
	}
	if text == "" {
		return wildYes
	}
	return wildNo
}

// matchBracket matches c against the bracket expression that p starts inside
// of, and returns the pattern after its closing bracket. A slash never
// matches. closed is false when the expression does not end or is not valid.
// class reports a [:name:] in it, of a known name or not.
func matchBracket(p string, c byte) (ok bool, rest string, closed, class bool) {
	negated := p != "" && (p[0] == '!' || p[0] == '^')
	if negated {
		p = p[1:]
	}
	matched := false
	var prev byte // start of a possible range, 0 when there is none
	for first := true; ; first = false {
		if p == "" {
			return false, "", false, class
		}
		if p[0] == ']' && !first {
			return matched != negated && c != '/', p[1:], true, class
		}
		// [:name:] ends at the first bracket; without a colon before it the
		// characters are ordinary members. rsync gives up on the whole
		// pattern at a name it does not know, even in a negated set.
		if strings.HasPrefix(p, "[:") {
			end := strings.IndexByte(p, ']')
			if end < 0 {
				return false, "", false, class
			}
			if end >= 3 && p[end-1] == ':' {
				class = true
				in, known := inPosixClass(p[2:end-1], c)
				if !known {
					return false, "", false, class
				}
				matched = matched || in
				p, prev = p[end+1:], 0
				continue
			}
		}
		isRange := p[0] == '-' && prev != 0 && len(p) > 1 && p[1] != ']'
		if isRange {
			p = p[1:]
		}
		if p[0] == '\\' {
			if p = p[1:]; p == "" {
				return false, "", false, class
			}
		}
		if isRange {
			matched = matched || (prev <= c && c <= p[0])
			prev = 0
		} else {
			matched = matched || c == p[0]
			prev = p[0]
		}
		p = p[1:]
	}
}

func inPosixClass(name string, c byte) (in, known bool) {
	lower, upper, digit := 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9'
	graph := '!' <= c && c <= '~'
	switch name {
	case "alnum":
		return lower || upper || digit, true
	case "alpha":
		return lower || upper, true
	case "blank":
		return c == ' ' || c == '\t', true
	case "cntrl":
		return c < ' ' || c == 0x7f, true
	case "digit":
		return digit, true
	case "graph":
		return graph, true
	case "lower":
		return lower, true
	case "print":
		return graph || c == ' ', true
	case "punct":
		return graph && !lower && !upper && !digit, true
	case "space":
		return c == ' ' || ('\t' <= c && c <= '\r'), true
	case "upper":
		return upper, true
	case "xdigit":
		return digit || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F'), true
	}
	return false, false
}

// normalizeRel canonicalizes a relative path's SHAPE - separators, a leading
// "./", surrounding slashes - and nothing else. It must not trim whitespace:
// a trailing space, and the CR that macOS Finder puts on the `Icon\r` file it
// creates for every custom-icon folder, are legal name bytes. Trimming them
// produced a path no stage could stat, so rsync exited 23 and took the whole
// peer transaction with it. Callers that parse lines or config strip their own
// framing before calling this.
func normalizeRel(rel string) string {
	rel = filepath.ToSlash(rel)
	rel = strings.TrimPrefix(rel, "./")
	rel = strings.Trim(rel, "/")
	if rel == "." {
		return ""
	}
	return rel
}
