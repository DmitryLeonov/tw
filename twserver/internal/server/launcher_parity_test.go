package server

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestLauncherParity_ReadinessAndMenu (audit #194): run.sh and run.cmd are
// the same launcher on two platforms (§17.1 requires parity of commands,
// flags and launch behaviour), but they had drifted — the readiness wait
// was 10 s against 20 s, --force-start used curl -m 5 against -m 10, the
// menu printed the state and leaderboard pretty-formatted in run.sh and raw
// JSON in run.cmd, and only run.sh noticed a server that died at once.
// The parity is pinned here so the next edit to one script cannot quietly
// move one of these numbers.
func TestLauncherParity_ReadinessAndMenu(t *testing.T) {
	sh := readLauncher(t, "run.sh")
	cmd := readLauncher(t, "run.cmd")

	// 1. Same readiness budget, stated in the same words.
	for _, s := range []struct{ name, text string }{{"run.sh", sh}, {"run.cmd", cmd}} {
		m := regexp.MustCompile(`did not answer /health within (\d+)s`).FindStringSubmatch(s.text)
		if m == nil {
			t.Errorf("%s: no readiness warning — test lost its subject", s.name)
			continue
		}
		if m[1] != "10" {
			t.Errorf("%s: readiness budget is %ss, want 10s", s.name, m[1])
		}
	}

	// 2. Same curl timeouts per endpoint (the whole set: one endpoint can
	// be called with different budgets from different code paths).
	shTimeouts, cmdTimeouts := curlTimeouts(sh), curlTimeouts(cmd)
	if len(shTimeouts) < 4 {
		t.Fatalf("run.sh: only %d curl endpoints parsed — test lost its subject", len(shTimeouts))
	}
	for endpoint, want := range shTimeouts {
		got, ok := cmdTimeouts[endpoint]
		if !ok {
			t.Errorf("run.cmd never calls %s", endpoint)
			continue
		}
		if strings.Join(want, ",") != strings.Join(got, ",") {
			t.Errorf("%s: curl timeouts run.sh %v, run.cmd %v", endpoint, want, got)
		}
	}

	// 3. Both pretty-print the read-only menu views, both fall back to raw
	// JSON when no Python is available.
	for _, s := range []struct{ name, text string }{{"run.sh", sh}, {"run.cmd", cmd}} {
		if n := strings.Count(s.text, "json.tool"); n < 2 {
			t.Errorf("%s: %d json.tool uses, want at least 2 (state + leaderboard)", s.name, n)
		}
	}

	// 4. Both notice a server that exited immediately.
	if !strings.Contains(sh, "kill -0") {
		t.Error("run.sh: no server liveness guard")
	}
	if !strings.Contains(cmd, `tasklist /FI "IMAGENAME eq twserver.exe"`) {
		t.Error(`run.cmd: no server liveness guard (tasklist check of twserver.exe)`)
	}
}

func readLauncher(t *testing.T, name string) string {
	t.Helper()
	// Package dir is twserver/internal/server; the launchers live in the
	// repository root.
	path := filepath.Join("..", "..", "..", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

var curlFlagRE = regexp.MustCompile(`curl[^\n]*?-m\s+(\d+)`)
var curlPathRE = regexp.MustCompile(`/api/v1/[a-z/]+|/health`)

// curlTimeouts maps an endpoint to the sorted set of -m budgets used for it.
func curlTimeouts(script string) map[string][]string {
	out := map[string][]string{}
	for _, line := range strings.Split(script, "\n") {
		if !strings.Contains(line, "curl") {
			continue
		}
		m := curlFlagRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		endpoint := curlPathRE.FindString(line)
		if endpoint == "" {
			continue
		}
		out[endpoint] = append(out[endpoint], m[1])
	}
	for k, v := range out {
		sort.Strings(v)
		out[k] = dedup(v)
	}
	return out
}

func dedup(sorted []string) []string {
	var out []string
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// TestLauncherParity_WtRelaunchKeepsFlags (audit #249): run.cmd reopens
// itself in a Windows Terminal window when wt exists; the reopened command
// line must carry the user's flags (%*), otherwise every flag is silently
// lost on Windows 11 where wt is installed by default. run.sh has no such
// relaunch, so the pin is run.cmd-only.
func TestLauncherParity_WtRelaunchKeepsFlags(t *testing.T) {
	cmd := readLauncher(t, "run.cmd")

	relaunch := regexp.MustCompile(`(?m)^.*cmd /k call "%~f0".*$`)
	line := relaunch.FindString(cmd)
	if line == "" {
		t.Fatal("run.cmd: self-relaunch line not found — test lost its subject")
	}
	if !strings.Contains(line, "--in-wt") {
		t.Error(`run.cmd: relaunch line lost the "--in-wt" marker`)
	}
	if !strings.Contains(line, "%*") {
		t.Error("run.cmd: relaunch line does not pass the user flags (%*) to the reopened instance")
	}
}

// TestLauncherParity_SummaryReportsStartedClients (audit #259): the final
// summary must list only the client groups that actually started — run.sh
// prints one line per non-empty PID list, and run.cmd must gate its lines
// on the same RUN_* state (--no-* flags, uv guard, C# build failure).
func TestLauncherParity_SummaryReportsStartedClients(t *testing.T) {
	cmd := readLauncher(t, "run.cmd")

	for _, want := range []struct{ echo, gate string }{
		{"echo Go clients:", "RUN_GO"},
		{"echo Python clients:", "RUN_PYTHON"},
		{"echo C# clients:", "RUN_CSHARP"},
	} {
		found := false
		for _, line := range strings.Split(cmd, "\n") {
			if strings.Contains(line, want.echo) {
				found = true
				if !strings.Contains(line, want.gate) {
					t.Errorf("run.cmd: summary line %q is unconditional — it must be gated on %s", strings.TrimSpace(line), want.gate)
				}
			}
		}
		if !found {
			t.Errorf("run.cmd: summary lost its %q line", want.echo)
		}
	}

	// uv guard (run.sh:217 skips Python clients when uv is missing; run.cmd
	// must not spawn windows that die instantly).
	if !strings.Contains(cmd, "where uv") {
		t.Error("run.cmd: no uv availability check before starting Python clients")
	}
}
