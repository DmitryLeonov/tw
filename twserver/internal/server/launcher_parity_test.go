package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestLauncherParity_ReadinessAndMenu: run.sh and run.cmd are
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

// TestLauncherParity_MenuReportsHttpStatus: the start/stop/pause/resume
// menu items must report OK/FAIL by the HTTP status code. curl exits 0 on
// 4xx/5xx too, so run.sh's `curl ... && echo " OK"` printed "OK" right
// after a 409 "game already started" body, and run.cmd's
// `curl ... || echo FAIL` printed nothing at all on failure. Both now run
// the four control POSTs through one helper that captures %{http_code}.
// The run.cmd quit cleanup is pinned here too: it must stay anchored on the
// script directory, otherwise one launcher's "q" kills a second checkout's
// match running in another window.
func TestLauncherParity_MenuReportsHttpStatus(t *testing.T) {
	sh := readLauncher(t, "run.sh")
	cmd := readLauncher(t, "run.cmd")

	for _, endpoint := range []string{"start", "stop", "pause", "resume"} {
		if !strings.Contains(sh, `api_post "$SERVER_URL/api/v1/`+endpoint+`"`) {
			t.Errorf("run.sh: menu %s bypasses the status-checking helper", endpoint)
		}
		if !strings.Contains(cmd, `call :api_post !SERVER_URL!/api/v1/`+endpoint) {
			t.Errorf("run.cmd: menu %s bypasses the status-checking helper", endpoint)
		}
	}
	for _, s := range []struct{ name, text string }{{"run.sh", sh}, {"run.cmd", cmd}} {
		if !strings.Contains(s.text, `%{http_code}`) {
			t.Errorf("%s: menu helper does not capture the HTTP status", s.name)
		}
	}
	// The old success-by-exit-code pattern must stay gone from executable
	// lines (the helper's comment may still name it to explain the fix).
	for _, line := range strings.Split(sh, "\n") {
		if trimmed := strings.TrimSpace(line); strings.Contains(trimmed, `&& echo " OK"`) && !strings.HasPrefix(trimmed, "#") {
			t.Errorf(`run.sh: menu still reports success by curl's exit code: %s`, trimmed)
		}
	}
	if !strings.Contains(cmd, "[regex]::Escape('!SCRIPT_DIR!')") {
		t.Error("run.cmd: quit cleanup is not anchored on the script directory")
	}
	// The anchor only works while every launched command line carries an
	// absolute path under SCRIPT_DIR — the wt tabs must not regress to a
	// bare relative config.json.
	if n := strings.Count(cmd, `--config "!CLIENTS_DIR!\`); n < 3 {
		t.Errorf("run.cmd: %d wt tabs carry an absolute --config path, want 3 (go/python/csharp)", n)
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

// TestLauncherParity_NoBotsConfigKeepsLogs: the --no-bots branch generates
// server_nobots.json on the fly. Without logs_dir the server logs only to
// stdout — which both launchers redirect away — while their own
// startup-failure hint sends the operator to twserver/logs/server.log, a
// file the generated config made impossible to create. The generated config
// must carry logs_dir (resolved next to the config file, like results_dir)
// so the hint names a log the launcher actually produces. The bots branch
// uses twserver/config.json, which already has the key.
func TestLauncherParity_NoBotsConfigKeepsLogs(t *testing.T) {
	sh := readLauncher(t, "run.sh")
	cmd := readLauncher(t, "run.cmd")

	// run.sh writes the config through a <<EOF heredoc.
	shStart := strings.Index(sh, `server_nobots.json" <<EOF`)
	if shStart < 0 {
		t.Fatal("run.sh: no server_nobots.json heredoc — test lost its subject")
	}
	shEnd := strings.Index(sh[shStart:], "\nEOF")
	if shEnd < 0 {
		t.Fatal("run.sh: server_nobots.json heredoc is not closed — test lost its subject")
	}
	shJSON := sh[shStart : shStart+shEnd]
	if i := strings.Index(shJSON, "{"); i >= 0 {
		shJSON = shJSON[i:]
	}

	// run.cmd writes it with a single echo line.
	cmdJSON := ""
	for _, line := range strings.Split(cmd, "\n") {
		if i := strings.Index(line, `echo { "port"`); i >= 0 {
			cmdJSON = line[i+len("echo "):]
			if j := strings.Index(cmdJSON, " > "); j >= 0 {
				cmdJSON = cmdJSON[:j]
			}
		}
	}
	if cmdJSON == "" {
		t.Fatal(`run.cmd: no generated server_nobots.json echo line — test lost its subject`)
	}

	for _, s := range []struct{ name, body string }{{"run.sh", shJSON}, {"run.cmd", cmdJSON}} {
		var cfg map[string]any
		if err := json.Unmarshal([]byte(s.body), &cfg); err != nil {
			t.Errorf("%s: generated nobots config is not valid JSON (%v):\n%s", s.name, err, s.body)
			continue
		}
		if got, ok := cfg["logs_dir"]; !ok {
			t.Errorf("%s: generated nobots config has no logs_dir — the crash hint would point at a log the config disables:\n%s", s.name, s.body)
		} else if got != "logs" {
			t.Errorf("%s: nobots logs_dir is %v, want \"logs\" (twserver/logs/server.log)", s.name, got)
		}
	}

	// The hint the config must support: both launchers name server.log when
	// the server dies at once.
	if !strings.Contains(sh, "twserver/logs/server.log") {
		t.Error("run.sh: startup-fail hint no longer names twserver/logs/server.log — pairing test lost its subject")
	}
	if !strings.Contains(cmd, `twserver\logs\server.log`) {
		t.Error(`run.cmd: startup-fail hint no longer names twserver\logs\server.log — pairing test lost its subject`)
	}
}

// TestLauncherParity_WtRelaunchKeepsFlags: run.cmd reopens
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

// TestLauncherParity_SummaryReportsStartedClients: the final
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
