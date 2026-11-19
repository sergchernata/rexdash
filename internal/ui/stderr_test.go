package ui

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// While a pane is up, writes to stderr go to the log, not the terminal; afterwards they go
// back to wherever stderr pointed before.
func TestQuietStderrSendsStrayOutputToTheLog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "Library", "Logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Stand in for the terminal: point fd 2 at a file for the length of the test.
	term, err := os.Create(filepath.Join(home, "term"))
	if err != nil {
		t.Fatal(err)
	}
	orig, _ := syscall.Dup(2)
	_ = syscall.Dup2(int(term.Fd()), 2)
	t.Cleanup(func() { _ = syscall.Dup2(orig, 2); _ = syscall.Close(orig) })

	restore := quietStderr("Logs")
	os.Stderr.WriteString("SDK 2026/11/19 WARN stray warning\n")
	restore()
	restore() // a second call is harmless
	os.Stderr.WriteString("rexdash: real error\n")

	logged, _ := os.ReadFile(filepath.Join(home, "Library", "Logs", "rexdash-panes.log"))
	shown, _ := os.ReadFile(filepath.Join(home, "term"))
	if !strings.Contains(string(logged), "stray warning") || !strings.Contains(string(logged), "Logs: started") {
		t.Errorf("log has %q", logged)
	}
	if strings.Contains(string(shown), "stray warning") {
		t.Error("stray warning reached the terminal")
	}
	if !strings.Contains(string(shown), "real error") {
		t.Errorf("terminal after restore has %q, want the error", shown)
	}
}
