package server

import (
	"fmt"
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

// TestRunCmd_EveryLineIsCmdSyntax: a comment continuation line that lost its
// REM prefix is parsed by cmd as a command. Two such lines were shipped:
// inside the server-tab block "keeps it active (audit #168 decision)." made
// cmd abort with ". was unexpected at this time." (regression of #168), and
// "item 1, exactly like run.sh." printed "item is not recognized..." (#170,
// present since bfdca23d). Every non-empty run.cmd line must start with a
// recognized cmd construct, a label, a block parenthesis, or a quoted
// executable.
func TestRunCmd_EveryLineIsCmdSyntax(t *testing.T) {
	path := filepath.Join("..", "..", "..", "run.cmd")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")

	allowed := map[string]bool{
		"@echo": true, "call": true, "cd": true, "curl": true, "dotnet": true,
		"echo": true, "echo.": true, "endlocal": true, "exit": true,
		"for": true, "go": true, "goto": true, "if": true, "mkdir": true,
		"pause": true, "powershell": true, "rem": true, "set": true,
		"setlocal": true, "start": true, "tasklist": true, "taskkill": true,
		"timeout": true, "where": true,
	}
	var bad []string
	for i, line := range lines {
		tline := strings.TrimSpace(line)
		if tline == "" {
			continue
		}
		first := strings.ToLower(strings.Fields(tline)[0])
		if allowed[first] {
			continue
		}
		if strings.HasPrefix(tline, ":") || strings.HasPrefix(tline, "(") ||
			strings.HasPrefix(tline, ")") || strings.HasPrefix(tline, `"`) {
			continue
		}
		bad = append(bad, fmt.Sprintf("line %d: %s", i+1, tline))
	}
	if len(bad) > 0 {
		t.Errorf("run.cmd lines are neither cmd commands nor REM comments, cmd would execute them:\n%s",
			strings.Join(bad, "\n"))
	}
}
