package server

import (
	"os"
	"path/filepath"
	"testing"
)

// The results record is named by the second it was written in, and two saves
// claiming the same name must both survive. uniqueResultsPath used to probe
// with os.Stat and the caller then truncated the name it picked, so two
// server processes sharing a results directory — or two saves racing inside
// the same second — could pick the same path and overwrite each other. The
// helper now creates the file itself with O_EXCL, so a name is claimed at the
// moment it is chosen.
func TestUniqueResultsFile_ClaimsNameWithOExcl(t *testing.T) {
	dir := t.TempDir()
	stamp := "20261213-120000"

	first, err := uniqueResultsFile(dir, stamp, "txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.WriteString("first match"); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second, err := uniqueResultsFile(dir, stamp, "txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.WriteString("second match"); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}

	if first.Name() == second.Name() {
		t.Fatalf("both saves claimed %s", first.Name())
	}
	for _, tc := range []struct{ path, want string }{
		{first.Name(), "first match"},
		{second.Name(), "second match"},
	} {
		data, err := os.ReadFile(tc.path)
		if err != nil {
			t.Errorf("read %s: %v", tc.path, err)
			continue
		}
		if string(data) != tc.want {
			t.Errorf("%s holds %q, want %q", tc.path, data, tc.want)
		}
	}
}

// A file that already carries the exact timestamped name must never be
// truncated — that is the whole difference from stat-then-write.
func TestUniqueResultsFile_NeverTruncatesExisting(t *testing.T) {
	dir := t.TempDir()
	stamp := "20261213-120001"
	taken := filepath.Join(dir, "results."+stamp+".txt")
	if err := os.WriteFile(taken, []byte("already recorded"), 0644); err != nil {
		t.Fatal(err)
	}

	f, err := uniqueResultsFile(dir, stamp, "txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if f.Name() == taken {
		t.Fatalf("the helper claimed the existing %s instead of a free name", taken)
	}
	data, err := os.ReadFile(taken)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "already recorded" {
		t.Errorf("%s was modified: %q", taken, data)
	}
}
