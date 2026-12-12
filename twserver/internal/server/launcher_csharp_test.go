package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunCmd_CSharpBuildFailureSkipsClients (audit #169): run.sh prints the
// C# build output, disables RUN_CSHARP when the build fails and refuses to
// launch a missing published DLL. run.cmd suppressed the build output
// (">nul 2>&1"), only warned on failure without disabling RUN_CSHARP and
// launched whatever stale (or absent) DLL was left — students debugging a
// broken client saw the previous build's behavior. The launcher must never
// run a stale or missing C# image.
func TestRunCmd_CSharpBuildFailureSkipsClients(t *testing.T) {
	path := filepath.Join("..", "..", "..", "run.cmd")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")

	publish := -1
	for i, l := range lines {
		tl := strings.TrimSpace(l)
		if strings.HasPrefix(tl, "REM") {
			continue
		}
		if strings.Contains(tl, "dotnet publish") {
			publish = i
			break
		}
	}
	if publish < 0 {
		t.Fatal("run.cmd: no dotnet publish call found")
	}
	if strings.Contains(lines[publish], ">nul") {
		t.Errorf("run.cmd line %d: C# build output must be visible, dotnet publish must not redirect to nul: %s",
			publish+1, strings.TrimSpace(lines[publish]))
	}

	// The build failure branch must disable RUN_CSHARP, not just warn.
	errBranch := -1
	for i := publish + 1; i < len(lines) && i <= publish+6; i++ {
		if strings.Contains(lines[i], "if errorlevel") {
			errBranch = i
			break
		}
	}
	if errBranch < 0 {
		t.Fatal("run.cmd: no 'if errorlevel' check after dotnet publish")
	}
	disabled := false
	for i := errBranch; i < len(lines) && i <= errBranch+5; i++ {
		if strings.Contains(lines[i], "set RUN_CSHARP=false") {
			disabled = true
			break
		}
	}
	if !disabled {
		t.Errorf("run.cmd line %d: C# build failure must set RUN_CSHARP=false so the stale DLL is never launched",
			errBranch+1)
	}

	// A guard must verify the published DLL exists before any client launch
	// (parity with run.sh's [ -f .../TerritoryWars.Client.dll ] check).
	guard, firstExec := -1, -1
	for i, l := range lines {
		tl := strings.TrimSpace(l)
		if strings.HasPrefix(tl, "REM") {
			continue
		}
		if guard < 0 && strings.Contains(tl, "if not exist") && strings.Contains(tl, "TerritoryWars.Client.dll") {
			guard = i
		}
		if strings.Contains(tl, "dotnet exec") && strings.Contains(tl, "TerritoryWars.Client.dll") {
			firstExec = i
			break
		}
	}
	if guard < 0 {
		t.Error("run.cmd: no 'if not exist ...TerritoryWars.Client.dll' launch guard before starting C# clients")
	} else if firstExec >= 0 && guard > firstExec {
		t.Errorf("run.cmd: DLL existence guard (line %d) must come before the client launches (line %d)",
			guard+1, firstExec+1)
	}
}
