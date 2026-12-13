package server

import (
	"os"
	"path/filepath"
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
// two headers must advertise the same set.
func TestClientLaunchers_FlagsMatchUsage(t *testing.T) {
	const dir = "twclients/csharp"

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
			t.Errorf("%s: no Usage header with the accepted flags — test lost its subject", s.name)
			continue
		}
		sort.Strings(flags)
		advertised[s.name] = flags

		for _, flag := range flags {
			if !strings.Contains(text, s.pattern(flag)) {
				t.Errorf("%s: advertises %s but never parses it", s.name, flag)
			}
		}
	}

	if len(advertised) < 2 {
		t.Fatal("both launchers must be readable")
	}
	sh, cmd := advertised["run.sh"], advertised["run.cmd"]
	if strings.Join(sh, " ") != strings.Join(cmd, " ") {
		t.Errorf("flag sets diverge: run.sh %v, run.cmd %v", sh, cmd)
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
