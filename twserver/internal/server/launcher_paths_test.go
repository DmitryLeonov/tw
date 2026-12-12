package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunCmd_ClientPathsQuoted (audit #135): run.cmd launches clients via
// start "..." /I cmd.exe /c "cd /d %CLIENTS_DIR%\... && ...". Unquoted path
// expansions break as soon as the repo sits under a directory with spaces
// (the wt-mode lines already quote the same paths). Every %CLIENTS_DIR%
// expansion on a cmd.exe /c line must start right after a quote character.
func TestRunCmd_ClientPathsQuoted(t *testing.T) {
	// Package dir is twserver/internal/server; the launchers live in the
	// repository root.
	path := filepath.Join("..", "..", "..", "run.cmd")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	checked := 0
	for i, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, "cmd.exe /c") {
			continue
		}
		checked++
		for _, idx := range allIndices(line, "%CLIENTS_DIR%") {
			if idx == 0 || line[idx-1] != '"' {
				t.Errorf("run.cmd:%d: unquoted path expansion: %s", i+1, strings.TrimSpace(line))
				break
			}
		}
	}
	if checked == 0 {
		t.Fatal("run.cmd has no cmd.exe /c client launches — test lost its subject")
	}
}

func allIndices(s, sub string) []int {
	var out []int
	for i := 0; ; {
		j := strings.Index(s[i:], sub)
		if j < 0 {
			return out
		}
		out = append(out, i+j)
		i += j + 1
	}
}
