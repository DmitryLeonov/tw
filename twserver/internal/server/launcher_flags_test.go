package server

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestClientLaunchers_FlagsMatchUsage (audit #193): the C# client's run.cmd
// parsed --name/--config/--strategy while its run.sh ignored argv entirely,
// so the same command line behaved differently on the two platforms
// (§17.1 requires parity of commands, flags and launch behaviour). The flag
// set is now declared in a Usage header of each script and pinned here:
// every flag the header advertises must be parsed by both scripts, and the
// two headers must advertise the same set. Since 13.12.2026 all three client
// launchers follow the same shape (Usage header, parsing, refusal of unknown
// flags), so the check runs for every client directory.
func TestClientLaunchers_FlagsMatchUsage(t *testing.T) {
	for _, dir := range []string{"twclients/csharp", "twclients/golang", "twclients/python"} {
		scripts := []struct {
			name string
			// how a parsed flag looks inside the script
			pattern func(flag string) string
		}{
			{"run.sh", func(f string) string { return f + ")" }},
			{"run.cmd", func(f string) string { return `"` + f + `"` }},
		}

		advertised := map[string][]string{}
		for _, s := range scripts {
			path := filepath.Join("..", "..", "..", dir, s.name)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			text := string(data)

			var flags []string
			for _, line := range strings.Split(text, "\n") {
				if !strings.Contains(line, "Usage:") {
					continue
				}
				for _, field := range strings.Fields(line) {
					field = strings.Trim(field, "[]")
					if strings.HasPrefix(field, "--") && !contains(flags, field) {
						flags = append(flags, field)
					}
				}
			}
			if len(flags) == 0 {
				t.Errorf("%s/%s: no Usage header with the accepted flags — test lost its subject", dir, s.name)
				continue
			}
			sort.Strings(flags)
			advertised[s.name] = flags

			for _, flag := range flags {
				if !strings.Contains(text, s.pattern(flag)) {
					t.Errorf("%s/%s: advertises %s but never parses it", dir, s.name, flag)
				}
			}
		}

		if len(advertised) < 2 {
			t.Fatalf("%s: both launchers must be readable", dir)
		}
		sh, cmd := advertised["run.sh"], advertised["run.cmd"]
		if strings.Join(sh, " ") != strings.Join(cmd, " ") {
			t.Errorf("%s: flag sets diverge: run.sh %v, run.cmd %v", dir, sh, cmd)
		}
	}
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// TestRootLauncher_UnknownFlagRefused (audit #257): §17.1 requires both root
// launchers to reject an unknown flag instead of silently running the full
// configuration — a typo like "run.cmd --no-bot" must not start bots.
func TestRootLauncher_UnknownFlagRefused(t *testing.T) {
	sh := readLauncher(t, "run.sh")
	cmd := readLauncher(t, "run.cmd")

	if !strings.Contains(sh, `*)             echo "Unknown: $arg"; exit 1`) &&
		!regexp.MustCompile(`\*\).*Unknown.*exit 1`).MatchString(sh) {
		t.Error("run.sh: unknown flags are not refused with Usage/exit")
	}
	if !strings.Contains(cmd, "Unknown option: %%a") {
		t.Error(`run.cmd: unknown flags are silently ignored (no "Unknown option" branch in the flag loop)`)
	}
	// The refusal must actually stop the script.
	idx := strings.Index(cmd, "Unknown option: %%a")
	if idx < 0 || !strings.Contains(cmd[idx:min(idx+400, len(cmd))], "exit /b 1") {
		t.Error("run.cmd: the unknown-flag branch does not exit with a failure code")
	}
}

// TestClientLaunchers_CSharpRunCmd_UnknownOptionRefused (audit #258): the
// C# run.cmd loop used an unconditional double shift, so an unknown token
// swallowed the following option too ("run.cmd foo --name X" kept the
// config name). Both READMEs advertise the refusal fixed in #193.
func TestClientLaunchers_CSharpRunCmd_UnknownOptionRefused(t *testing.T) {
	path := filepath.Join("..", "..", "..", "twclients", "csharp", "run.cmd")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read run.cmd: %v", err)
	}
	text := string(data)

	if !strings.Contains(text, "Unknown option: %~1") {
		t.Error("csharp/run.cmd: unknown options are not refused")
	}
	idx := strings.Index(text, "Unknown option: %~1")
	if idx < 0 || !strings.Contains(text[idx:min(idx+400, len(text))], "exit /b 1") {
		t.Error("csharp/run.cmd: the unknown-option branch does not exit with a failure code")
	}
	// The shift pair must sit inside the known-option branches only — an
	// unconditional pair is exactly the swallowing bug.
	for _, flag := range []string{"--name", "--config", "--strategy"} {
		if !strings.Contains(text, `"`+flag+`"`) {
			t.Errorf("csharp/run.cmd: option %s is no longer parsed", flag)
		}
	}
	if regexp.MustCompile(`(?m)^shift\r?\nshift\r?\n`).MatchString(text) {
		t.Error("csharp/run.cmd: the unconditional double shift is back — it swallows unknown tokens")
	}
}
