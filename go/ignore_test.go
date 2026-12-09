package pail

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// ignoreCases is tests/ignore_conformance.json, which tests/cli.rs runs through the pail CLI.
type ignoreCases struct {
	Cases []struct {
		Name     string            `json:"name"`
		Files    map[string]string `json:"files"`
		Symlinks map[string]string `json:"symlinks"`
		Keep     []string          `json:"keep"`
	} `json:"cases"`
}

func writeTree(t *testing.T, dir string, files, links map[string]string) {
	t.Helper()
	for p, data := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for p, target := range links {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, full); err != nil {
			t.Fatal(err)
		}
	}
}

// keptFiles is every non-directory WalkWorkingCopy visits under dir, sorted.
func keptFiles(t *testing.T, dir string) []string {
	t.Helper()
	out := []string{}
	err := WalkWorkingCopy(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func TestWalkWorkingCopyKeepsWhatTheCLIKeeps(t *testing.T) {
	data, err := os.ReadFile("../tests/ignore_conformance.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases ignoreCases
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range cases.Cases {
		t.Run(c.Name, func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, c.Files, c.Symlinks)
			if got := keptFiles(t, dir); !reflect.DeepEqual(got, c.Keep) {
				t.Errorf("kept\n  %q\nwant\n  %q", got, c.Keep)
			}
		})
	}
}

// Random rules and trees, kept by the pail CLI (PAIL_BIN) and by WalkWorkingCopy: the two must
// keep the same files. The shared cases pin what each rule means; this finds what they miss.
func TestWalkWorkingCopyAgreesWithTheCLIOnRandomRules(t *testing.T) {
	bin := pailBin(t)
	top := t.TempDir()
	home := filepath.Join(top, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir
		// No global excludes file: WalkWorkingCopy reads none.
		cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+home,
			"GIT_CONFIG_GLOBAL="+filepath.Join(home, "gitconfig"),
			"PAIL_AUTHOR=Tester <t@example.com>", "PAIL_CONFIG_GLOBAL="+filepath.Join(home, "pailconfig"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("pail %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	store := "file://" + filepath.Join(top, "bucket")
	run(top, "init", store)

	r := rand.New(rand.NewPCG(1, 2))
	names := []string{"a", "b", "ab", "ba", ".a", "a.b", "b.a", "c", "aa"}
	atoms := []string{"a", "b", "c", "-", ".", "/", "*", "**", "?", "[ab]", "[!a]", "[a-c]", "{a,b}", "{,a}", "\\a", "[", "]"}
	kinds := []string{".gitignore", ".pailignore", ".ignore"}
	rules := func() string {
		var lines []string
		for range 1 + r.IntN(4) {
			var b strings.Builder
			if r.IntN(4) == 0 {
				b.WriteString("!")
			}
			if r.IntN(4) == 0 {
				b.WriteString("/")
			}
			for range 1 + r.IntN(4) {
				b.WriteString(atoms[r.IntN(len(atoms))])
			}
			if r.IntN(4) == 0 {
				b.WriteString("/")
			}
			lines = append(lines, b.String())
		}
		return strings.Join(lines, "\n") + "\n"
	}
	for i := range 200 {
		files := map[string]string{}
		for range 12 {
			var segs []string
			for range 1 + r.IntN(3) {
				segs = append(segs, names[r.IntN(len(names))])
			}
			files[strings.Join(segs, "/")] = ""
		}
		for range 1 + r.IntN(3) {
			dir := ""
			if r.IntN(2) == 0 {
				dir = names[r.IntN(len(names))] + "/"
			}
			files[dir+kinds[r.IntN(len(kinds))]] = rules()
		}
		// A path cannot be both a file and a directory.
		for p := range files {
			for q := range files {
				if strings.HasPrefix(q, p+"/") {
					delete(files, p)
					break
				}
			}
		}
		wc := filepath.Join(top, fmt.Sprintf("wc%d", i))
		run(top, "clone", store, wc)
		writeTree(t, wc, files, nil)
		run(wc, "add", "-A")
		cli := []string{}
		for _, l := range strings.Split(run(wc, "diff", "--staged", "--name-status"), "\n") {
			if p, ok := strings.CutPrefix(l, "A "); ok {
				cli = append(cli, p)
			}
		}
		sort.Strings(cli)
		if got := keptFiles(t, wc); !reflect.DeepEqual(got, cli) {
			var ig []string
			for p, d := range files {
				if strings.HasSuffix(p, "ignore") {
					ig = append(ig, fmt.Sprintf("%s: %q", p, d))
				}
			}
			sort.Strings(ig)
			t.Errorf("tree %d, rules %s\n  Go keeps  %q\n  CLI keeps %q", i, strings.Join(ig, "; "), got, cli)
		}
	}
}

func TestWalkWorkingCopyIgnoresRulesAboveTheRoot(t *testing.T) {
	top := t.TempDir()
	writeTree(t, top, map[string]string{".gitignore": "*\n", "wc/f": ""}, nil)
	if got, want := keptFiles(t, filepath.Join(top, "wc")), []string{"f"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("kept %q, want %q", got, want)
	}
}

func TestWalkWorkingCopySkipDirAndOrder(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"a.txt": "", "a/b": "", "skip/c": "", "z": ""}, nil)
	var seen []string
	err := WalkWorkingCopy(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		seen = append(seen, p)
		if p == "skip" {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Lexical within a directory, each directory before its contents.
	if want := []string{"a", "a/b", "a.txt", "skip", "z"}; !reflect.DeepEqual(seen, want) {
		t.Fatalf("visited %q, want %q", seen, want)
	}
	seen = nil
	if err := WalkWorkingCopy(dir, func(p string, d fs.DirEntry, err error) error {
		seen = append(seen, p)
		return fs.SkipAll
	}); err != nil || len(seen) != 1 {
		t.Fatalf("SkipAll: visited %q, err %v", seen, err)
	}
}

func TestWalkWorkingCopyReportsAnUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"locked/f": ""}, nil)
	locked := filepath.Join(dir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	var errs int
	err := WalkWorkingCopy(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			errs++
			return err
		}
		return nil
	})
	if err == nil || errs != 1 {
		t.Fatalf("err %v after %d errors, want the directory's error", err, errs)
	}
}

func TestIgnoreLineSyntax(t *testing.T) {
	for _, c := range []struct {
		line, path string
		dir        bool
		want       ignoreMatch
	}{
		{"*.log", "a/b.log", false, matchIgnore},
		{"/*.log", "a/b.log", false, matchNone},
		{"doc/", "doc", false, matchNone},
		{"doc/", "doc", true, matchIgnore},
		{"!doc", "x/doc", false, matchKeep},
		{"a/**/b", "a/b", false, matchIgnore},
		{"a/**/b", "a/x/y/b", false, matchIgnore},
		{"a/**", "a", true, matchNone},
		{"a/**", "a/x/y", false, matchIgnore},
		{"[!a]b", "cb", false, matchIgnore},
		{"[!a]b", "ab", false, matchNone},
		{"[a-]x", "-x", false, matchIgnore},
		{"[]]x", "]x", false, matchIgnore},
		{"{a,b/c}", "b/c", false, matchIgnore},
		{"\\*", "*", false, matchIgnore},
		{"\\*", "x", false, matchNone},
		// globset sets dot_matches_new_line: "**" crosses a newline in a name.
		{"build", "x\ny/build", true, matchIgnore},
		{"/**/z.log", "p\nq/r/z.log", false, matchIgnore},
		{"a/**", "a/x\ny", false, matchIgnore},
	} {
		f := parseIgnore([]byte(c.line + "\n"))
		if got := f.match(c.path, c.dir); got != c.want {
			t.Errorf("%q on %q (dir %v): %v, want %v", c.line, c.path, c.dir, got, c.want)
		}
	}
}
