//go:build !windows

package sip

import (
	"bytes"
	"io"
	"os"
	"testing"
)

// TestImportAsksTheTerminalNothing runs this test binary, which imports sip, in
// a terminal that never answers. A question to the terminal at import holds up
// every program that uses the package, whether it serves anything or not.
func TestImportAsksTheTerminalNothing(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// termenv takes nothing for a terminal while CI is set.
	t.Setenv("CI", "")
	p, err := newCmdPlatformPty(exe, []string{"-test.run=^$"}, "", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// The read ends in EIO on Linux once the program exits.
	out, _ := io.ReadAll(p.OutputReader())
	if err := p.Wait(); err != nil {
		t.Fatalf("the program failed: %v\n%q", err, out)
	}
	if len(out) == 0 {
		t.Fatal("the program wrote nothing")
	}
	if i := bytes.IndexByte(out, 0x1b); i >= 0 {
		t.Fatalf("importing sip sent the terminal an escape sequence: %q", out[i:])
	}
}
