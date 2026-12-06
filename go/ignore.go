package pail

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The rules that keep files out of a working copy, as the pail CLI applies them (Rust's `ignore`
// crate, configured in src/worktree.rs `ignore_walker_builder`):
//
//   - Each directory may hold .pailignore, .ignore and .gitignore files, in gitignore syntax.
//     A directory that holds .git also reads .git/info/exclude. They apply to everything below
//     that directory. Nothing above the root applies, and no .git directory is needed.
//   - For each kind of file, the nearest directory whose file matches decides, and within a file
//     the last matching line decides; a "!" line keeps what an earlier line ignored.
//   - Kinds rank .pailignore, then .ignore, then .gitignore, then .git/info/exclude: the first
//     kind that matches at all decides. So "!x" in a .pailignore keeps x whatever .gitignore says.
//   - An ignored directory is not entered, so nothing can keep a file inside it.
//   - Entries named .git or .pail are skipped at any depth. Hidden files are not skipped.
//   - Symlinks are not followed.
//
// The CLI also reads the user's global Git excludes file (core.excludesFile); a Go host has no
// such user, so WalkWorkingCopy does not. And the CLI drops a whole ignore file whose patterns
// exceed its regex limits (more than 250 nested {…} groups, or about 10 MiB of compiled
// patterns), where Go applies it. tests/ignore_conformance.json holds cases that both
// languages check.

// ignoreKinds are the per-directory ignore files in the order they rank.
var ignoreKinds = [...]string{".pailignore", ".ignore", ".gitignore", ".git/info/exclude"}

// WalkWorkingCopy calls fn for every entry under root that a pail working copy keeps: not
// ignored, not .git or .pail. path is slash-separated and relative to root; root itself is not
// visited. Entries come in lexical order within a directory, and a directory before its
// contents. fn returning filepath.SkipDir skips a directory (or, for a file, the rest of its
// directory); fs.SkipAll stops the walk. A directory that cannot be read is passed to fn a second
// time with the error, as filepath.WalkDir does; reading root itself failing is returned.
func WalkWorkingCopy(root string, fn fs.WalkDirFunc) error {
	ents, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	if err := walkIgnoring(root, "", ents, nil, fn); err != nil && !errors.Is(err, fs.SkipAll) {
		return err
	}
	return nil
}

// walkIgnoring visits ents, the entries of the directory rel.
func walkIgnoring(root, rel string, ents []fs.DirEntry, parent *ignoreFrame, fn fs.WalkDirFunc) error {
	frame := &ignoreFrame{parent: parent, dir: rel}
	frame.load(root, ents)
	for _, e := range ents {
		name := e.Name()
		if name == ".git" || name == dotPail {
			continue
		}
		child := name
		if rel != "" {
			child = rel + "/" + name
		}
		isDir := e.IsDir()
		if frame.ignored(child, isDir) {
			continue
		}
		err := fn(child, e, nil)
		if !isDir {
			if err == filepath.SkipDir {
				return nil
			}
			if err != nil {
				return err
			}
			continue
		}
		if err == filepath.SkipDir {
			continue
		}
		if err != nil {
			return err
		}
		sub, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(child)))
		if err != nil {
			// As filepath.WalkDir does: fn sees the directory again, with the error.
			if err := fn(child, e, err); err != nil && err != filepath.SkipDir {
				return err
			}
			continue
		}
		if err := walkIgnoring(root, child, sub, frame, fn); err != nil {
			return err
		}
	}
	return nil
}

const dotPail = ".pail"

// ignoreFrame is one directory's ignore files, linked to its parent's.
type ignoreFrame struct {
	parent *ignoreFrame
	dir    string // slash path from the root, "" for the root
	kinds  [len(ignoreKinds)]*ignoreFile
}

func (f *ignoreFrame) load(root string, ents []fs.DirEntry) {
	present := map[string]bool{}
	for _, e := range ents {
		present[e.Name()] = true
	}
	dir := filepath.Join(root, filepath.FromSlash(f.dir))
	for i, name := range ignoreKinds {
		first, _, _ := strings.Cut(name, "/")
		if !present[first] {
			continue
		}
		// An ignore file that cannot be read applies nothing, as in the CLI.
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			continue
		}
		f.kinds[i] = parseIgnore(data)
	}
}

// ignored reports whether path (from the root) is ignored by this directory's rules and its
// ancestors'.
func (f *ignoreFrame) ignored(path string, isDir bool) bool {
	var m [len(ignoreKinds)]ignoreMatch
	for fr := f; fr != nil; fr = fr.parent {
		rel := path
		if fr.dir != "" {
			rel = strings.TrimPrefix(path, fr.dir+"/")
		}
		for k, file := range fr.kinds {
			if m[k] == matchNone && file != nil {
				m[k] = file.match(rel, isDir)
			}
		}
	}
	for _, x := range m {
		if x != matchNone {
			return x == matchIgnore
		}
	}
	return false
}

type ignoreMatch int

const (
	matchNone ignoreMatch = iota
	matchIgnore
	matchKeep
)

// ignoreFile is the lines of one ignore file, in order.
type ignoreFile struct {
	globs []ignoreGlob
}

type ignoreGlob struct {
	re      *regexp.Regexp
	keep    bool // a "!" line
	onlyDir bool // a line ending in "/"
}

// match is the last line that matches path (relative to the file's directory).
func (f *ignoreFile) match(path string, isDir bool) ignoreMatch {
	s := latin1(path)
	for i := len(f.globs) - 1; i >= 0; i-- {
		g := f.globs[i]
		if g.onlyDir && !isDir {
			continue
		}
		if g.re.MatchString(s) {
			if g.keep {
				return matchKeep
			}
			return matchIgnore
		}
	}
	return matchNone
}

// parseIgnore reads a file in gitignore syntax as the CLI does. A line that is not a valid
// pattern is skipped; reading stops at the first line that is not UTF-8.
func parseIgnore(data []byte) *ignoreFile {
	f := &ignoreFile{}
	for i, line := range splitLines(data) {
		if !utf8.ValidString(line) {
			break
		}
		if i == 0 {
			line = strings.TrimLeft(line, "\ufeff")
		}
		g, ok := parseIgnoreLine(line)
		if !ok {
			continue
		}
		re, err := regexp.Compile(g.pattern)
		if err != nil {
			// The CLI compiles a file's patterns together: one that does not compile voids them all.
			return &ignoreFile{}
		}
		f.globs = append(f.globs, ignoreGlob{re: re, keep: g.keep, onlyDir: g.onlyDir})
	}
	return f
}

// splitLines splits as Rust's BufRead::lines: at "\n", dropping a "\r" just before it.
func splitLines(data []byte) []string {
	var out []string
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			out = append(out, string(data))
			break
		}
		out = append(out, string(bytes.TrimSuffix(data[:i], []byte("\r"))))
		data = data[i+1:]
	}
	return out
}

type parsedLine struct {
	pattern       string // a regexp over latin1(path)
	keep, onlyDir bool
}

// parseIgnoreLine turns one gitignore line into a regexp, as the ignore crate's
// GitignoreBuilder::add_line does. ok is false for blank lines, comments and invalid patterns.
func parseIgnoreLine(line string) (parsedLine, bool) {
	var out parsedLine
	if strings.HasPrefix(line, "#") {
		return out, false
	}
	if !strings.HasSuffix(line, "\\ ") {
		line = strings.TrimRightFunc(line, unicode.IsSpace)
	}
	if line == "" {
		return out, false
	}
	absolute := false
	if strings.HasPrefix(line, "\\!") || strings.HasPrefix(line, "\\#") {
		line = line[1:]
		absolute = strings.HasPrefix(line, "/")
	} else {
		if strings.HasPrefix(line, "!") {
			out.keep = true
			line = line[1:]
		}
		if strings.HasPrefix(line, "/") {
			line = line[1:]
			absolute = true
		}
	}
	if strings.HasSuffix(line, "/") {
		out.onlyDir = true
		line = line[:len(line)-1]
		line = strings.TrimSuffix(line, "\\")
	}
	glob := line
	if !absolute && !strings.Contains(line, "/") {
		if !strings.HasPrefix(glob, "**/") && glob != "**" {
			glob = "**/" + glob
		}
	}
	if strings.HasSuffix(glob, "/**") {
		glob += "/*"
	}
	toks, err := parseGlob(glob)
	if err != nil {
		return out, false
	}
	out.pattern = globRegexp(toks)
	return out, true
}

// ---------- globs: a port of globset 0.4's parser, with literal_separator and backslash_escape on

type tokenKind int

const (
	tokLiteral         tokenKind = iota
	tokAny                       // ?
	tokZeroOrMore                // *
	tokRecursivePrefix           // **/ at the start
	tokRecursiveSuffix           // /** at the end
	tokRecursiveZeroOrMore
	tokClass
	tokAlternates
)

type globToken struct {
	kind    tokenKind
	lit     rune
	negated bool
	ranges  [][2]rune
	alts    [][]globToken
}

const noRune = rune(-1)

type globParser struct {
	chars         []rune
	pos           int
	prev, cur     rune
	branches      [][]globToken
	altStack      []int
	unclosedClass bool
}

var errGlob = errors.New("invalid glob")

func parseGlob(glob string) ([]globToken, error) {
	p := &globParser{chars: []rune(glob), prev: noRune, cur: noRune, branches: [][]globToken{nil}}
	if err := p.parse(); err != nil {
		return nil, err
	}
	if len(p.branches) > 1 {
		return nil, fmt.Errorf("%w: unclosed alternates", errGlob)
	}
	return p.branches[0], nil
}

func (p *globParser) bump() rune {
	p.prev = p.cur
	if p.pos < len(p.chars) {
		p.cur = p.chars[p.pos]
		p.pos++
	} else {
		p.cur = noRune
	}
	return p.cur
}

func (p *globParser) peek() rune {
	if p.pos < len(p.chars) {
		return p.chars[p.pos]
	}
	return noRune
}

func (p *globParser) push(t globToken) {
	p.branches[len(p.branches)-1] = append(p.branches[len(p.branches)-1], t)
}

func (p *globParser) pop() globToken {
	b := p.branches[len(p.branches)-1]
	t := b[len(b)-1]
	p.branches[len(p.branches)-1] = b[:len(b)-1]
	return t
}

func (p *globParser) parse() error {
	for c := p.bump(); c != noRune; c = p.bump() {
		var err error
		switch {
		case c == '?':
			p.push(globToken{kind: tokAny})
		case c == '*':
			p.parseStar()
		case c == '[' && !p.unclosedClass:
			err = p.parseClass()
		case c == '{':
			p.altStack = append(p.altStack, len(p.branches))
			p.branches = append(p.branches, nil)
		case c == '}':
			if len(p.altStack) == 0 {
				return fmt.Errorf("%w: unopened alternates", errGlob)
			}
			start := p.altStack[len(p.altStack)-1]
			p.altStack = p.altStack[:len(p.altStack)-1]
			alts := append([][]globToken(nil), p.branches[start:]...)
			p.branches = p.branches[:start]
			if len(p.branches) == 0 {
				return fmt.Errorf("%w: unopened alternates", errGlob)
			}
			p.push(globToken{kind: tokAlternates, alts: alts})
		case c == ',':
			if len(p.altStack) == 0 {
				p.push(globToken{kind: tokLiteral, lit: ','})
			} else {
				p.branches = append(p.branches, nil)
			}
		case c == '\\':
			n := p.bump()
			if n == noRune {
				return fmt.Errorf("%w: dangling escape", errGlob)
			}
			p.push(globToken{kind: tokLiteral, lit: n})
		default:
			p.push(globToken{kind: tokLiteral, lit: c})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *globParser) parseStar() {
	prev := p.prev
	star := globToken{kind: tokZeroOrMore}
	if p.peek() != '*' {
		p.push(star)
		return
	}
	p.bump()
	if len(p.branches[len(p.branches)-1]) == 0 {
		if n := p.peek(); n != noRune && n != '/' {
			p.push(star)
			p.push(star)
		} else {
			p.push(globToken{kind: tokRecursivePrefix})
			p.bump()
		}
		return
	}
	if prev != '/' {
		if len(p.branches) <= 1 || (prev != ',' && prev != '{') {
			p.push(star)
			p.push(star)
			return
		}
	}
	var suffix bool
	switch n := p.peek(); {
	case n == noRune:
		p.bump()
		suffix = true
	case (n == ',' || n == '}') && len(p.branches) >= 2:
		suffix = true
	case n == '/':
		p.bump()
	default:
		p.push(star)
		p.push(star)
		return
	}
	switch last := p.pop(); last.kind {
	case tokRecursivePrefix, tokRecursiveSuffix:
		p.push(last)
	default:
		if suffix {
			p.push(globToken{kind: tokRecursiveSuffix})
		} else {
			p.push(globToken{kind: tokRecursiveZeroOrMore})
		}
	}
}

func (p *globParser) parseClass() error {
	savedPos, savedPrev, savedCur := p.pos, p.prev, p.cur
	var ranges [][2]rune
	negated := false
	if n := p.peek(); n == '!' || n == '^' {
		p.bump()
		negated = true
	}
	first, inRange := true, false
	for {
		c := p.bump()
		if c == noRune {
			// An unclosed class is a literal "[", and so is every later "[".
			p.pos, p.prev, p.cur = savedPos, savedPrev, savedCur
			p.unclosedClass = true
			p.push(globToken{kind: tokLiteral, lit: '['})
			return nil
		}
		switch {
		case c == ']' && !first:
			if inRange {
				ranges = append(ranges, [2]rune{'-', '-'})
			}
			p.push(globToken{kind: tokClass, negated: negated, ranges: ranges})
			return nil
		case c == ']':
			ranges = append(ranges, [2]rune{']', ']'})
		case c == '-' && first:
			ranges = append(ranges, [2]rune{'-', '-'})
		case c == '-' && inRange:
			r := &ranges[len(ranges)-1]
			r[1] = '-'
			if r[1] < r[0] {
				return fmt.Errorf("%w: invalid range", errGlob)
			}
			inRange = false
		case c == '-':
			inRange = true
		default:
			if inRange {
				r := &ranges[len(ranges)-1]
				r[1] = c
				if r[1] < r[0] {
					return fmt.Errorf("%w: invalid range", errGlob)
				}
			} else {
				ranges = append(ranges, [2]rune{c, c})
			}
			inRange = false
		}
		first = false
	}
}

// globRegexp is globset's regex for the tokens with literal_separator: "*" and "?" stop at "/".
// globset matches bytes; this regexp runs over latin1(path), one rune per byte, so "?" matches
// one byte here too. globset compiles with dot_matches_new_line, hence (?s): "**" crosses a
// newline in a file name.
func globRegexp(toks []globToken) string {
	var b strings.Builder
	b.WriteString("(?s)^")
	if len(toks) == 1 && toks[0].kind == tokRecursivePrefix {
		b.WriteString(".*$")
		return b.String()
	}
	writeTokens(&b, toks)
	b.WriteString("$")
	return b.String()
}

func writeTokens(b *strings.Builder, toks []globToken) {
	for _, t := range toks {
		switch t.kind {
		case tokLiteral:
			writeLiteral(b, t.lit)
		case tokAny:
			b.WriteString("[^/]")
		case tokZeroOrMore:
			b.WriteString("[^/]*")
		case tokRecursivePrefix:
			b.WriteString("(?:/?|.*/)")
		case tokRecursiveSuffix:
			b.WriteString("/.*")
		case tokRecursiveZeroOrMore:
			b.WriteString("(?:/|/.*/)")
		case tokClass:
			b.WriteString("[")
			if t.negated {
				b.WriteString("^")
			}
			for _, r := range t.ranges {
				writeLiteral(b, r[0])
				if r[0] != r[1] {
					b.WriteString("-")
					writeLiteral(b, r[1])
				}
			}
			b.WriteString("]")
		case tokAlternates:
			var parts []string
			for _, alt := range t.alts {
				var ab strings.Builder
				writeTokens(&ab, alt)
				if ab.Len() > 0 {
					parts = append(parts, ab.String())
				}
			}
			if len(parts) > 0 {
				b.WriteString("(?:" + strings.Join(parts, "|") + ")")
			}
		}
	}
}

// writeLiteral writes r's UTF-8 bytes, each as one latin1 rune.
func writeLiteral(b *strings.Builder, r rune) {
	var buf [utf8.UTFMax]byte
	n := utf8.EncodeRune(buf[:], r)
	for _, c := range buf[:n] {
		if c < utf8.RuneSelf && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(b, `\x{%02x}`, c)
		}
	}
}

// latin1 maps each byte of s to the rune of the same value, so a regexp matches bytes.
func latin1(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			r := make([]rune, len(s))
			for j := 0; j < len(s); j++ {
				r[j] = rune(s[j])
			}
			return string(r)
		}
	}
	return s
}
