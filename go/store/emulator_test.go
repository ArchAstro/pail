package store

import (
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"
)

// gcsEmulator is the base URL of a GCS emulator: PAIL_GCS_BASE_URL if set, else the
// pail-gcs-emulator binary PAIL_GCS_EMULATOR names, started for this test.
func gcsEmulator(t *testing.T) string {
	t.Helper()
	if base := os.Getenv("PAIL_GCS_BASE_URL"); base != "" {
		return base
	}
	bin := os.Getenv("PAIL_GCS_EMULATOR")
	if bin == "" {
		skipOrFail(t, "set PAIL_GCS_EMULATOR to a pail-gcs-emulator binary (cargo build --release --bin pail-gcs-emulator) or PAIL_GCS_BASE_URL")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	cmd := exec.Command(bin, addr)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for range 200 {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return "http://" + addr
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("emulator did not listen on %s", addr)
	return ""
}

func runName() string { return fmt.Sprintf("refine-%016x", rand.Uint64()) }
