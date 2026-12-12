package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRunSh_ConsoleLoopExitsOnEOF (audit #133): the interactive console of
// run.sh is an unguarded "while true" loop. On EOF read returns non-zero and
// leaves cmd empty, so the case falls to "Unknown command" and the loop
// spins at full CPU printing the menu forever — reachable whenever stdin is
// not a terminal (redirected input, CI, background run). The loop must
// terminate on EOF. The loop body is extracted verbatim from run.sh and
// executed with stdin closed.
func TestRunSh_ConsoleLoopExitsOnEOF(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	path := filepath.Join("..", "..", "..", "run.sh")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	lines := strings.Split(string(data), "\n")
	start, end := -1, -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "while true; do" {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatal("run.sh has no 'while true; do' console loop — test lost its subject")
	}
	for i := start + 1; i < len(lines); i++ {
		if lines[i] == "done" { // unindented: the loop terminator
			end = i
			break
		}
	}
	if end < 0 {
		t.Fatal("console loop in run.sh is not closed by an unindented 'done'")
	}
	loop := strings.Join(lines[start:end+1], "\n")

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "-c", loop)
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("console loop did not terminate on EOF (busy loop); first %d bytes of output:\n%s",
			len(out), firstLines(string(out), 10))
	}
	if err != nil {
		t.Fatalf("console loop failed: %v\n%s", err, firstLines(string(out), 10))
	}
	if n := strings.Count(string(out), "Server Console"); n > 1 {
		t.Errorf("console loop printed the menu %d times on EOF, want at most 1", n)
	}
}

func firstLines(s string, n int) string {
	parts := strings.Split(strings.TrimSpace(s), "\n")
	if len(parts) > n {
		parts = parts[:n]
	}
	return strings.Join(parts, "\n")
}
