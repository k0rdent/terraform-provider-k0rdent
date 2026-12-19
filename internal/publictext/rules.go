// Package publictext applies the repository's public text rules.
package publictext

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
)

const (
	DenyFile   = ".github/public-text/denylist.txt"
	hashedFile = ".github/public-text/hashed.txt"
	AllowFile  = ".github/public-text/allowlist.txt"
	maxParts   = 4

	// Private name rules are reported without the matched text.
	PrivateWordRule = "private-word"
	PrivateRepoRule = "private-repo"
)

func digest(word, flags string) string {
	if flags == "i" {
		word = strings.ToLower(word)
	}
	sum := sha256.Sum256([]byte(word))
	return hex.EncodeToString(sum[:])
}

var separator = regexp.MustCompile(`[-.]`)

// HashLine constructs an entry for the hashed denylist.
func HashLine(args []string) (string, error) {
	if len(args) != 3 || (args[1] != "i" && args[1] != "-") {
		return "", errors.New("usage: publictext --hash NAME i|- WORD")
	}
	if len(separator.Split(strings.Trim(args[2], "-."), -1)) > maxParts {
		return "", fmt.Errorf("publictext: a hashed name has at most %d parts split at \"-\" or \".\"", maxParts)
	}
	return fmt.Sprintf("%s:%s:%s", args[0], args[1], digest(args[2], args[1])), nil
}

// Rule is a named regular expression from the public text denylist.
type Rule struct {
	Name, Pattern string
	Regexp        *regexp.Regexp
}

type allow struct {
	path, match          *regexp.Regexp
	exactPath, exactLine string
}

// Only a case-sensitive literal delimited by text anchors can exempt a
// private-word hit. Existing token or pattern exceptions remain narrower in scope.
func anchoredLiteral(pattern string) string {
	expr, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil || expr.Op != syntax.OpConcat || len(expr.Sub) != 3 {
		return ""
	}
	start, literal, end := expr.Sub[0], expr.Sub[1], expr.Sub[2]
	if start.Op != syntax.OpBeginText || literal.Op != syntax.OpLiteral ||
		literal.Flags&syntax.FoldCase != 0 || end.Op != syntax.OpEndText {
		return ""
	}
	return string(literal.Rune)
}

// Rules holds the public text denylists and their scoped exceptions.
type Rules struct {
	Deny    []Rule
	hashed  map[string]map[string]string
	allows  []allow
	private *regexp.Regexp
}

// LoadPrivateWords adds case-insensitive, whole-word matches for literal entries.
func (r *Rules) LoadPrivateWords(list string) (bool, error) {
	var words []string
	for line := range strings.SplitSeq(list, "\n") {
		if word := strings.TrimSpace(line); word != "" {
			words = append(words, regexp.QuoteMeta(word))
		}
	}
	if len(words) == 0 {
		return false, nil
	}
	rx, err := regexp.Compile(`(?i)\b(?:` + strings.Join(words, "|") + `)\b`)
	if err != nil {
		return false, errors.New("can't compile the private word list")
	}
	r.private = rx
	return true, nil
}

func eachEntry(files fs.FS, path string, f func(where, line string) error) error {
	raw, err := fs.ReadFile(files, path)
	if err != nil {
		return fmt.Errorf("can't read %s: %w", path, err)
	}
	for n, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
			if err := f(fmt.Sprintf("%s:%d", path, n+1), line); err != nil {
				return err
			}
		}
	}
	return nil
}

func compile(where, pattern string) (*regexp.Regexp, error) {
	rx, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("%s: %q is not a valid regular expression: %v", where, pattern, err)
	}
	return rx, nil
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Load reads the public text configuration from the repository root.
func Load(files fs.FS) (Rules, error) {
	r := Rules{hashed: map[string]map[string]string{"i": {}, "-": {}}}
	err := eachEntry(files, DenyFile, func(where, line string) error {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 || (parts[1] != "i" && parts[1] != "-") || parts[2] == "" {
			return fmt.Errorf("%s is not NAME:FLAGS:REGEX", where)
		}
		rx, err := compile(where, map[string]string{"i": "(?i)", "-": ""}[parts[1]]+parts[2])
		r.Deny = append(r.Deny, Rule{Name: parts[0], Pattern: parts[2], Regexp: rx})
		return err
	})
	if err == nil {
		err = eachEntry(files, hashedFile, func(where, line string) error {
			parts := strings.SplitN(line, ":", 3)
			if len(parts) != 3 || r.hashed[parts[1]] == nil || !sha256Hex.MatchString(parts[2]) {
				return fmt.Errorf("%s is not NAME:FLAGS:SHA256", where)
			}
			r.hashed[parts[1]][parts[2]] = parts[0]
			return nil
		})
	}
	if err == nil {
		err = eachEntry(files, AllowFile, func(where, line string) error {
			pathRx, matchRx, ok := strings.Cut(line, ":")
			if !ok || pathRx == "" || matchRx == "" {
				return fmt.Errorf("%s is not PATH_REGEX:MATCH_REGEX", where)
			}
			p, perr := compile(where, pathRx)
			m, merr := compile(where, matchRx)
			r.allows = append(r.allows, allow{p, m, anchoredLiteral(pathRx), anchoredLiteral(matchRx)})
			return errors.Join(perr, merr)
		})
	}
	return r, err
}

func (r Rules) allowed(path, tok string) bool {
	for _, a := range r.allows {
		if a.path.MatchString(path) && a.match.MatchString(tok) {
			return true
		}
	}
	return false
}

func (r Rules) allowedPrivateLine(path, line string) bool {
	for _, a := range r.allows {
		if a.exactPath != "" && a.exactPath == path && a.exactLine == line {
			return true
		}
	}
	return false
}

var word = regexp.MustCompile(`#?[A-Za-z0-9][A-Za-z0-9._-]*`)

var slashToken = regexp.MustCompile(`[-/#A-Za-z0-9._]*/[-/#A-Za-z0-9._]*`)

type hashedHit struct{ rule, tok string }

func (r Rules) hashedHits(path, line string) []hashedHit {
	if strings.ContainsRune(line, '/') {
		// An exception can name the whole token that contains a hashed word.
		line = slashToken.ReplaceAllStringFunc(line, func(token string) string {
			if r.allowed(path, token) {
				return " "
			}
			return token
		})
	}
	var hits []hashedHit
	for _, w := range word.FindAllString(line, -1) {
		for _, t := range wordRuns(strings.TrimRight(w, ".-")) {
			for _, flags := range []string{"i", "-"} {
				if name, ok := r.hashed[flags][digest(t, flags)]; ok {
					hits = append(hits, hashedHit{name, t})
				}
			}
		}
	}
	return hits
}

func wordRuns(w string) []string {
	cuts, ends := []int{0}, []int{}
	for i := range len(w) {
		if w[i] == '-' || w[i] == '.' {
			cuts = append(cuts, i+1)
			ends = append(ends, i)
		}
	}
	ends = append(ends, len(w))
	var tries []string
	// A run is at most maxParts parts, so a long hyphenated or dotted word
	// costs a few tries per part rather than one per pair of parts.
	for n, a := range cuts {
		for _, b := range ends[n:min(n+maxParts, len(ends))] {
			tries = append(tries, w[a:b], w[a:min(b+1, len(w))])
		}
	}
	slices.Sort(tries)
	return slices.Compact(tries)
}

var pythonLineBoundaries = strings.NewReplacer(
	"\r\n", "\n",
	"\r", "\n",
	"\v", "\n",
	"\f", "\n",
	"\x1c", "\n",
	"\x1d", "\n",
	"\x1e", "\n",
	"\u0085", "\n",
	"\u2028", "\n",
	"\u2029", "\n",
)

// Scan reports matches in the order the public text command prints them.
func (r Rules) Scan(label, text string, selected []Rule, fullScan bool, match func(name, pattern string, line int, token string)) {
	for n, line := range strings.Split(pythonLineBoundaries.Replace(text), "\n") {
		matchLine := match
		if fullScan && r.private != nil && r.private.MatchString(line) {
			if !r.allowedPrivateLine(label, line) {
				match(PrivateWordRule, "", n+1, "")
			}
			matchLine = func(name, pattern string, line int, token string) {
				match(name, pattern, line, r.private.ReplaceAllString(token, "[redacted]"))
			}
		}
		r.scanLine(label, n+1, line, selected, matchLine)
		if !fullScan {
			continue
		}
		r.scanHashedLine(label, n+1, line, matchLine)
	}
}

func (r Rules) scanHashedLine(label string, n int, line string, match func(name, pattern string, line int, token string)) {
	for _, hit := range r.hashedHits(label, line) {
		if hit.rule == PrivateRepoRule && r.allowedPrivateLine(label, line) {
			continue
		}
		if !r.allowed(label, hit.tok) {
			match(hit.rule, "a word in "+hashedFile, n, hit.tok)
		}
	}
}

func (r Rules) scanLine(label string, n int, line string, selected []Rule, match func(name, pattern string, line int, token string)) {
	for _, rule := range selected {
		for _, token := range rule.Regexp.FindAllString(line, -1) {
			if !r.allowed(label, token) {
				match(rule.Name, rule.Pattern, n, token)
			}
		}
	}
}

// HasMatch checks a named text with the same rules as publictext --text.
func (r Rules) HasMatch(label, text string) bool {
	found := false
	r.Scan(label, text, r.Deny, true, func(string, string, int, string) { found = true })
	return found
}
