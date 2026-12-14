package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestClientLaunchers_FlagsMatchUsage: the C# client's run.cmd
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

// TestClientLaunchers_OptionWithoutValue_RefusedWithUsage: an option given
// without its value must be refused with the advertised Usage on both
// platforms. run.sh assigned "$2" and did "shift 2" under
// set -e: with no value left, bash died with "shift count out of range" —
// a raw shell error, no Usage, and the failure mode differed per script.
// run.cmd read the empty %~2 and started the client with an empty name.
//
// The bash half runs the real parser: the while/done block is extracted
// from run.sh, given default assignments and a success marker, and executed.
// A bare option must exit non-zero before the marker with a Usage line; the
// old code exited silently with bash's shift error, so this pin fails there.
// An empty value (--name with an empty string) must be refused alike —
// run.cmd already was; run.sh accepted it and started with the default
// name.
// Extraction stops at the first "done" — the launch line after the loop
// never runs, so no client process is started. The run.cmd half is static:
// cmd.exe cannot run here. It also pins the refusal shape: the
// requires-a-value path goes to its own :needvalue label (no false "Unknown
// option" on that path) and every refusal line answers on stderr, like
// run.sh does.
func TestClientLaunchers_OptionWithoutValue_RefusedWithUsage(t *testing.T) {
	for _, dir := range []string{"twclients/csharp", "twclients/golang", "twclients/python"} {
		shPath := filepath.Join("..", "..", "..", dir, "run.sh")
		data, err := os.ReadFile(shPath)
		if err != nil {
			t.Fatalf("read %s: %v", shPath, err)
		}
		text := string(data)

		var lines []string
		inLoop := false
		for _, line := range strings.Split(text, "\n") {
			if !inLoop && strings.HasPrefix(line, "while [ $# -gt 0 ]") {
				inLoop = true
			}
			if !inLoop {
				if strings.HasPrefix(line, "NAME=") || strings.HasPrefix(line, "CONFIG=") {
					lines = append(lines, strings.TrimSuffix(line, "\r"))
				}
				continue
			}
			lines = append(lines, strings.TrimSuffix(line, "\r"))
			if line == "done" {
				break
			}
		}
		if !inLoop {
			t.Errorf("%s/run.sh: no flag loop found — test lost its subject", dir)
			continue
		}

		script := filepath.Join(t.TempDir(), "parse.sh")
		body := append([]string{"#!/usr/bin/env bash", "set -e"}, lines...)
		body = append(body, "echo PARSE-OK", "")
		if err := os.WriteFile(script, []byte(strings.Join(body, "\n")), 0o755); err != nil {
			t.Fatalf("write %s: %v", script, err)
		}

		// Bare option: refused with Usage, and the parser never reports success.
		out, err := exec.Command("bash", script, "--name").CombinedOutput()
		got := string(out)
		if err == nil || !strings.Contains(got, "Usage:") || strings.Contains(got, "PARSE-OK") {
			t.Errorf("%s/run.sh: an option without a value is not refused with Usage "+
				"(exit %v, output: %q)", dir, err, strings.TrimSpace(got))
		}

		// An empty value is refused too: run.cmd has done it since the
		// earlier option fix, and run.sh must answer alike — "./run.sh
		// --name ''" must not start the client with the default name.
		// start the client with the default name.
		out, err = exec.Command("bash", script, "--name", "").CombinedOutput()
		got = string(out)
		if err == nil || !strings.Contains(got, "Usage:") || strings.Contains(got, "PARSE-OK") {
			t.Errorf("%s/run.sh: an option with an empty value is not refused with Usage "+
				"(exit %v, output: %q)", dir, err, strings.TrimSpace(got))
		}

		// The same parser still accepts a normal flag/value pair.
		out, err = exec.Command("bash", script, "--name", "Alice").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "PARSE-OK") {
			t.Errorf("%s/run.sh: a normal option/value pair no longer parses "+
				"(exit %v, output: %q)", dir, err, strings.TrimSpace(string(out)))
		}

		// run.cmd: the same refusal must exist, and the assigned values are
		// quoted so a trailing space cannot ride into the client's argv.
		cmdPath := filepath.Join("..", "..", "..", dir, "run.cmd")
		data, err = os.ReadFile(cmdPath)
		if err != nil {
			t.Fatalf("read %s: %v", cmdPath, err)
		}
		cmdText := string(data)
		if !strings.Contains(cmdText, `if "%~2"==""`) {
			t.Errorf("%s/run.cmd: an option without a value starts the client with an empty one", dir)
		}
		for _, name := range []string{"NAME", "CONFIG"} {
			if !strings.Contains(cmdText, `set "`+name+`=%~2"`) {
				t.Errorf(`%s/run.cmd: set %s=%%~2 is unquoted — trailing spaces ride into argv`, dir, name)
			}
		}
		// the requires-a-value path must not fall through the label
		// that prints "Unknown option" — it jumps to its own :needvalue.
		if strings.Contains(cmdText, "goto usage") {
			t.Errorf(`%s/run.cmd: a requires-a-value refusal still routes through the "Unknown option" label`, dir)
		}
		if !strings.Contains(cmdText, ":needvalue") || !strings.Contains(cmdText, "goto needvalue") {
			t.Errorf(`%s/run.cmd: no :needvalue label for the requires-a-value path`, dir)
		}
		// run.sh writes both refusal lines to stderr; run.cmd must not answer
		// on stdout.
		for _, line := range strings.Split(cmdText, "\n") {
			if (strings.Contains(line, "echo Option ") ||
				strings.Contains(line, "echo Unknown option:") ||
				strings.Contains(line, "echo Usage:")) &&
				!strings.Contains(line, "1>&2") {
				t.Errorf("%s/run.cmd: refusal line goes to stdout while run.sh uses stderr: %q", dir, strings.TrimSpace(line))
			}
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

// TestRootLauncher_UnknownFlagRefused: §17.1 requires both root
// launchers to reject an unknown flag instead of silently running the full
// configuration — a typo like "run.cmd --no-bot" must not start bots.
// The refusal also has to print the flag list: an operator who mistyped one
// flag needs the valid spellings, not only a rejection.
func TestRootLauncher_UnknownFlagRefused(t *testing.T) {
	sh := readLauncher(t, "run.sh")
	cmd := readLauncher(t, "run.cmd")

	if !strings.Contains(sh, `echo "Unknown: $arg"`) &&
		!regexp.MustCompile(`(?s)\*\).*?Unknown.*?exit 1`).MatchString(sh) {
		t.Error("run.sh: unknown flags are not refused with an exit")
	}
	if !strings.Contains(sh, "Usage: ./run.sh [--no-go]") {
		t.Error(`run.sh: the unknown-flag refusal prints no "Usage:" line`)
	}
	if !strings.Contains(cmd, "Unknown option: %%a") {
		t.Error(`run.cmd: unknown flags are silently ignored (no "Unknown option" branch in the flag loop)`)
	}
	// The refusal must actually stop the script.
	idx := strings.Index(cmd, "Unknown option: %%a")
	if idx < 0 || !strings.Contains(cmd[idx:min(idx+400, len(cmd))], "exit /b 1") {
		t.Error("run.cmd: the unknown-flag branch does not exit with a failure code")
	}
	if !strings.Contains(cmd, "Usage: run.cmd [--no-go") {
		t.Error(`run.cmd: the unknown-flag refusal prints no "Usage:" line`)
	}
}

// TestClientLaunchers_CSharpRunCmd_UnknownOptionRefused: the
// C# run.cmd loop used an unconditional double shift, so an unknown token
// swallowed the following option too ("run.cmd foo --name X" kept the
// config name). Both READMEs advertise the refusal they describe.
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

// TestClientLaunchers_NativeFlagIsPassThroughNotDefault: each per-client
// launcher seeded its native flag (log-level/strategy) with a non-empty
// default and appended it to the client command line unconditionally.
// §11.4 makes CLI flags beat config.json, so the launcher silently
// overrode the student's log_level/Strategy in config.json — while the
// root run.sh starts the same clients with only --name/--config and the
// file applies. The launcher must pass the flag only when the operator
// actually gave it.
//
// The bash half runs the real script with the client command replaced by a
// PATH stub that prints its argv; the run.cmd half is static (cmd.exe
// cannot run here): the default assignment must be empty and the launch
// line must not carry the flag literal.
func TestClientLaunchers_NativeFlagIsPassThroughNotDefault(t *testing.T) {
	type launcher struct {
		dir  string
		flag string // the native pass-through flag
		// the command the script launches, as the PATH stub will see it
		stubName string
		stubArgs []string
		value    string // sample value to pass
	}
	launchers := []launcher{
		{"twclients/golang", "--log-level", "twclient", nil, "DEBUG"},
		{"twclients/python", "--log-level", "uv", []string{"run", "python", "main.py"}, "DEBUG"},
		{"twclients/csharp", "--strategy", "dotnet", []string{"exec", "bin/Release/net10.0/publish/TerritoryWars.Client.dll"}, "Aggressive"},
	}

	for _, l := range launchers {
		// Stub standing in for the client command. Go launches
		// ./bin/twclient by relative path, so PATH cannot intercept it:
		// the built binary is swapped for an echo stub for the duration
		// of the test (bin/ is a build artifact, build.sh re-creates it).
		// uv/dotnet are resolved through PATH.
		binDir := t.TempDir()
		stub := filepath.Join(binDir, l.stubName)
		script := "#!/usr/bin/env bash\necho \"STUB: $0 $*\"\n"
		if l.stubArgs != nil {
			script = "#!/usr/bin/env bash\necho \"STUB: $0 " + strings.Join(l.stubArgs, " ") + " $*\"\n"
		}
		if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
			t.Fatalf("write stub: %v", err)
		}
		if l.stubName == "twclient" {
			real := filepath.Join("..", "..", "..", l.dir, "bin", "twclient")
			backup := real + ".test-orig"
			if err := os.Rename(real, backup); err != nil {
				t.Fatalf("%s: build the client first (build.sh): %v", l.dir, err)
			}
			t.Cleanup(func() { _ = os.Rename(backup, real) })
			if err := os.WriteFile(real, []byte(script), 0o755); err != nil {
				t.Fatalf("install stub: %v", err)
			}
		}

		runSh := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("bash", filepath.Join("..", "..", "..", l.dir, "run.sh"))
			cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			cmd.Args = append(cmd.Args, args...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s/run.sh %v: %v\n%s", l.dir, args, err, out)
			}
			return string(out)
		}

		if out := runSh(); strings.Contains(out, l.flag) {
			t.Errorf("%s/run.sh: started the client with %s although the operator never passed it — the launcher overrides config.json (§11.4). Output:\n%s", l.dir, l.flag, out)
		}
		if out := runSh(l.flag, l.value); !strings.Contains(out, l.flag+" "+l.value) {
			t.Errorf("%s/run.sh: %s %s did not reach the client. Output:\n%s", l.dir, l.flag, l.value, out)
		}

		// run.cmd: static half.
		data, err := os.ReadFile(filepath.Join("..", "..", "..", l.dir, "run.cmd"))
		if err != nil {
			t.Fatalf("read %s/run.cmd: %v", l.dir, err)
		}
		text := string(data)
		defaultVar := map[string]string{"--log-level": "LOGLEVEL", "--strategy": "STRATEGY"}[l.flag]
		if regexp.MustCompile(`(?mi)^set\s+` + defaultVar + `=[^%\r\n ]`).MatchString(text) {
			t.Errorf("%s/run.cmd: seeds %s with a non-empty default — the flag would always reach the client and override config.json", l.dir, defaultVar)
		}
		// A launch line carries the flag and %VAR% together; the parser
		// line carries both too but in the requires-a-value comparison
		// (==""). RE2 has no lookahead, so scan line by line.
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, l.flag) && strings.Contains(line, "%"+defaultVar+"%") && !strings.Contains(line, `==""`) {
				t.Errorf("%s/run.cmd: appends %s unconditionally to the launch line: %s", l.dir, l.flag, strings.TrimSpace(line))
			}
		}
		if !strings.Contains(text, "%"+defaultVar+"%") {
			t.Errorf("%s/run.cmd: %s is never used — the pass-through flag no longer reaches the client", l.dir, defaultVar)
		}
	}
}
