package server

// run.cmd has no PID list for the children it detaches with start/wt, so
// the 'q' cleanup matches process command lines instead (twclients/AGENTS
// §17.1: the command-line filter is the only PID substitute). That filter
// must keep matching every command line the script itself launches, in
// BOTH launch modes: the separate-windows mode runs the Go client through
// cmd /c with a quoted program path ("...\twclient.exe" --name GoClient1),
// so a pattern demanding a single space after twclient.exe missed every Go
// client and 'q' left them connected to the dead server while announcing
// "All processes stopped." cmd/WMI semantics cannot be executed on Linux,
// so this is a static pin: the launch lines are taken from the script,
// turned into the process command lines they produce, and run through the
// cleanup regex — plus the self-match guard that keeps the cleanup line
// from killing its own PowerShell process.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestRunCmd_CleanupFilterMatchesEveryLaunch(t *testing.T) {
	path := filepath.Join("..", "..", "..", "run.cmd")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")

	// The cleanup pipeline: exactly one, anchored on SCRIPT_DIR.
	var cleanup string
	for _, line := range lines {
		if strings.Contains(line, "Get-CimInstance") && strings.Contains(line, "Stop-Process") {
			if cleanup != "" {
				t.Fatal("run.cmd has more than one process-cleanup pipeline")
			}
			cleanup = line
		}
	}
	if cleanup == "" {
		t.Fatal("run.cmd has no Get-CimInstance cleanup pipeline")
	}
	if !strings.Contains(cleanup, "-match $root") {
		t.Fatal("run.cmd cleanup pipeline lost its SCRIPT_DIR anchor")
	}

	// The command-line filter, taken verbatim from the pipeline.
	m := regexp.MustCompile(`-match '([^']+)'`).FindStringSubmatch(cleanup)
	if m == nil {
		t.Fatal("cleanup pipeline has no single-quoted command-line regex")
	}
	filter, err := regexp.Compile(m[1])
	if err != nil {
		t.Fatalf("cleanup regex %q does not compile: %v", m[1], err)
	}

	// Variables expanded the way cmd would expand them for a child.
	const root = `C:\tw`
	subst := strings.NewReplacer(
		`%CLIENTS_DIR%`, root+`\twclients`,
		`!CLIENTS_DIR!`, root+`\twclients`,
		`%SERVER_DIR%`, root+`\twserver`,
		`!SERVER_CONFIG!`, root+`\twserver\config.json`,
		`%SERVER_BIN%`, root+`\twserver\bin\twserver.exe`,
		`%%i`, `1`,
	)

	// processCmd rebuilds the Win32_Process.CommandLine of a child from the
	// launch line: everything from the program token to the end of the
	// line, keeping the quote that wraps a quoted program path.
	processCmd := func(line, token string) string {
		i := strings.Index(line, token)
		if i < 0 {
			return ""
		}
		if i > 0 && line[i-1] == '"' {
			i--
		}
		return subst.Replace(line[i:])
	}

	// Every launch line (start = separate windows, new-tab = wt) and the
	// token its process command line is anchored on.
	type launch struct {
		what  string
		token string
		want  string // a fragment the launch line must contain
	}
	launches := []launch{
		{`server window`, `%SERVER_BIN%`, `start "TW Server"`},
		{`server wt`, `bin\twserver.exe`, `new-tab --title "TW Server"`},
		{`go window`, `twclient.exe`, `start "GoClient%%i"`},
		{`go wt`, `bin\twclient.exe`, `new-tab --title GoClient%%i`},
		{`python window`, `main.py`, `start "PythonClient%%i"`},
		{`python wt`, `main.py`, `new-tab --title PythonClient%%i`},
		{`csharp window`, `TerritoryWars.Client.dll`, `start "CSharpClient%%i"`},
		{`csharp wt`, `TerritoryWars.Client.dll`, `new-tab --title CSharpClient%%i`},
	}
	for _, l := range launches {
		found := false
		for _, line := range lines {
			if !strings.Contains(line, l.want) {
				continue
			}
			found = true
			cmd := processCmd(line, l.token)
			if cmd == "" {
				t.Errorf("%s: launch line carries no %q token: %s", l.what, l.token, strings.TrimSpace(line))
				continue
			}
			if !strings.Contains(cmd, root) {
				t.Errorf("%s: process command line lacks the SCRIPT_DIR anchor the filter requires: %s", l.what, cmd)
			}
			if !filter.MatchString(cmd) {
				t.Errorf("%s: cleanup filter %q does not match the launched command line %q", l.what, m[1], cmd)
			}
		}
		if !found {
			t.Errorf("run.cmd lost its %s launch line (%q)", l.what, l.want)
		}
	}

	// The cleanup line must not match itself: the PowerShell process carries
	// the anchor, so a self-matching pattern would Stop-Process its own PID
	// mid-cleanup. The regex escapes in the pattern are what prevent it.
	if filter.MatchString(subst.Replace(cleanup)) {
		t.Errorf("cleanup filter %q matches its own command line — the cleanup would kill itself", m[1])
	}
}
