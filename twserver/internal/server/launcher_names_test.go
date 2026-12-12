package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLauncher_BinaryNames (audit #173): "server" and "client" are too
// generic binary names — pgrep/taskkill patterns over them can hit
// unrelated processes and console/log lines stay ambiguous. Every build
// and launch path uses bin/twserver(.exe) and bin/twclient(.exe); no
// launcher or build script may reference the old generic names.
func TestLauncher_BinaryNames(t *testing.T) {
	type spec struct {
		path      string
		must      []string
		forbidden []string
	}
	root := filepath.Join("..", "..", "..")
	specs := []spec{
		{"run.sh", []string{"bin/twserver", "bin/twclient"},
			[]string{"bin/server", "bin/client"}},
		{"run.cmd", []string{`bin\twserver`, `bin\twclient`, `/im twserver.exe`},
			[]string{`bin\server`, `bin\client`, `bin\\server`, `/im server.exe`, `|client\.`}},
		{"twserver/build.sh", []string{"bin/twserver"}, []string{"bin/server"}},
		{"twserver/build.cmd", []string{`bin\twserver`}, []string{`bin\server`}},
		{"twserver/run.sh", []string{"bin/twserver"}, []string{"bin/server"}},
		{"twserver/run.cmd", []string{`bin\twserver`}, []string{`bin\server`}},
		{"twclients/golang/build.sh", []string{"bin/twclient"}, []string{"bin/client"}},
		{"twclients/golang/build.cmd", []string{`bin\twclient`}, []string{`bin\client`}},
		{"twclients/golang/run.sh", []string{"bin/twclient"}, []string{"bin/client"}},
		{"twclients/golang/run.cmd", []string{`bin\twclient`}, []string{`bin\client`}},
	}
	for _, s := range specs {
		data, err := os.ReadFile(filepath.Join(root, s.path))
		if err != nil {
			t.Errorf("read %s: %v", s.path, err)
			continue
		}
		text := string(data)
		for _, m := range s.must {
			if !strings.Contains(text, m) {
				t.Errorf("%s: must reference %q", s.path, m)
			}
		}
		for _, f := range s.forbidden {
			if strings.Contains(text, f) {
				t.Errorf("%s: must not reference the generic binary name %q", s.path, f)
			}
		}
	}
}
