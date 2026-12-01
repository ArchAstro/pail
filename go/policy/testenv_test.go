package policy

import (
	"os"
	"testing"
)

// skipOrFail skips a test whose prerequisite is missing, except in CI, where the job
// provides every prerequisite and a skip would hide a broken setup.
func skipOrFail(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatal(why)
	}
	t.Skip(why)
}
