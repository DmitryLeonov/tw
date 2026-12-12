package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunCmd_WTServerTabActiveOnStartup (audit #168 decision): in wt mode
// run.cmd creates the console tab (tab 0), then the server tab, then the
// client tabs. After startup the ACTIVE tab must be the server tab (tab 1)
// so the operator sees the game-over prompt and can press Enter without
// switching tabs — the Enter-wait behavior itself is intentional. Every wt
// call that creates tabs must therefore end with "focus-tab -t 1", no tab
// creation may steal focus back to the console tab with "focus-tab -t 0",
// and the server tab must be created before the client tabs, otherwise
// tab 1 would not be the server.
func TestRunCmd_WTServerTabActiveOnStartup(t *testing.T) {
	path := filepath.Join("..", "..", "..", "run.cmd")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")

	serverTab, clientTabs := -1, -1
	for i, line := range lines {
		tline := strings.TrimSpace(line)
		if strings.HasPrefix(tline, "REM") {
			continue
		}
		if strings.Contains(tline, `new-tab --title "TW Server"`) {
			serverTab = i
		}
		if strings.Contains(tline, "!WT_TABS!") && strings.Contains(tline, "focus-tab") {
			clientTabs = i
		}
	}
	if serverTab < 0 {
		t.Fatal(`run.cmd: no wt call creating the "TW Server" tab found`)
	}
	if clientTabs < 0 {
		t.Fatal("run.cmd: no wt call creating the client tabs (!WT_TABS!) found")
	}
	if serverTab > clientTabs {
		t.Errorf("server tab call (line %d) must come before the client tabs call (line %d): tab 1 has to be the server tab",
			serverTab+1, clientTabs+1)
	}
	for _, tc := range []struct {
		name string
		idx  int
	}{
		{"server tab call", serverTab},
		{"client tabs call", clientTabs},
	} {
		tline := strings.TrimSpace(lines[tc.idx])
		if !strings.HasSuffix(tline, "focus-tab -t 1") {
			t.Errorf("run.cmd %s (line %d) must end with \"focus-tab -t 1\" to keep the server tab active, got: %s",
				tc.name, tc.idx+1, tline)
		}
	}
	for i, line := range lines {
		tline := strings.TrimSpace(line)
		if strings.HasPrefix(tline, "REM") {
			continue
		}
		if strings.Contains(tline, "focus-tab -t 0") {
			t.Errorf("run.cmd line %d returns focus to the console tab; the server tab (tab 1) must stay active: %s",
				i+1, tline)
		}
	}
}
