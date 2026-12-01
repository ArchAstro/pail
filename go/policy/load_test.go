package policy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	pail "github.com/ArchAstro/pail/go"
	"github.com/ArchAstro/pail/go/store"
)

// A policy the pail CLI sets is the policy Go loads and enforces. PAIL_BIN names a pail
// binary; without it the test skips.
func TestLoadReadsThePolicyPailSet(t *testing.T) {
	bin := os.Getenv("PAIL_BIN")
	if bin == "" {
		skipOrFail(t, "PAIL_BIN is not set")
	}
	dir := t.TempDir()
	url := "file://" + filepath.Join(dir, "bucket")
	run := func(args ...string) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PAIL_AUTHOR=Owner <o@example.com>", "PAIL_CONFIG_GLOBAL="+filepath.Join(dir, "global"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("pail %v: %v\n%s", args, err, out)
		}
	}
	run("init", url)
	ctx := context.Background()
	repo, err := pail.Open(ctx, url, store.Options{})
	if err != nil {
		t.Fatal(err)
	}

	// No policy yet.
	if p, err := Load(ctx, repo); err != nil || p != nil {
		t.Fatalf("before policy set: %v %v", p, err)
	}

	doc := `{"version":1,"admins":["role:admin"],"branches":{"_policy":{"writers":["role:admin"]},"main":{"writers":["lander"]},"alice/*":{"writers":["user:alice"]}}}`
	os.WriteFile(filepath.Join(dir, "policy.json"), []byte(doc), 0o644)
	run("--store", url, "policy", "set", filepath.Join(dir, "policy.json"))

	repo.MaxObject = 1 << 20
	p, err := Load(ctx, repo)
	if err != nil || p == nil {
		t.Fatalf("load: %v %v", p, err)
	}
	alice := Caller{Principal: "user:alice"}
	for _, c := range []struct {
		who  Caller
		key  string
		want bool
	}{
		{alice, "refs/alice/notes", true},
		{alice, "drafts/alice/notes/ws-1", true},
		{alice, "refs/main", false},
		{alice, "drafts/main/ws-1", false},
		{Caller{Principal: "lander"}, "refs/main", true},
		{alice, "HEAD", false},
		{Caller{Principal: "x", Groups: []string{"role:admin"}}, "HEAD", true},
	} {
		if got := p.Decide(c.who, Write, c.key).Allow; got != c.want {
			t.Errorf("%s writes %s: %v, want %v", c.who.Principal, c.key, got, c.want)
		}
	}
}

// Parse refuses what serde refuses, and reads a null approvals as absent.
func TestParseRefusesDuplicateFields(t *testing.T) {
	for _, doc := range []string{
		`{"version":1,"readers":["alice"],"readers":["*"]}`,
		`{"version":1,"version":1}`,
		`{"version":1,"branches":{"main":{"writers":["a"],"writers":["*"]}}}`,
		`{"version":1} {}`,
	} {
		if p, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s parsed: %+v", doc, p)
		}
	}
	p, err := Parse([]byte(`{"version":1,"branches":{"main":{"writers":["a"],"approvals":null}}}`))
	if err != nil || p.Branches["main"].Approvals != nil {
		t.Fatalf("null approvals: %+v %v", p, err)
	}
}
