package server

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The finding tracker lives outside the repository, so a source comment or a
// document that cites a finding number points the reader at something they
// cannot open, and the citation goes stale the moment the tracker is
// renumbered. What the reader needs — the reason for the behaviour — belongs
// in the sentence itself, so the repository carries no such citations.
//
// Two shapes are checked over every tracked text file:
//
//	the word "audit"/"аудит" with a "#"+number next to it;
//	a "#" glued to a number on a comment or prose line.
//
// The second shape ignores one- and two-digit numbers, which are ordinary
// ordinals in prose ("connection #1"), and six-digit ones, which are CSS
// colors in the viewer. It also ignores a number glued to a path, the shape
// of an external issue link: run.cmd cites one for Windows Terminal.
//
// Comment lines are found per language, so a CSS id selector such as
// "#cell-info" is not mistaken for a shell comment. TODO.md is the local
// working copy of the tracker itself and is not tracked by git; it is skipped
// so that having it on disk does not fail the build.
func TestRepoCarriesNoFindingNumbers(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "run.sh")); err != nil {
		t.Fatalf("%s is not the repository root: %v", root, err)
	}

	skipDirs := map[string]bool{
		".git": true, "bin": true, "obj": true, ".venv": true, "logs": true,
		"results": true, "node_modules": true, ".idea": true, ".vs": true,
	}
	commentPrefixes := map[string][]string{
		".go":   {"//", "/*", "*"},
		".cs":   {"//", "///", "/*", "*"},
		".js":   {"//", "/*", "*"},
		".py":   {"#"},
		".sh":   {"#"},
		".cmd":  {"REM", "rem", "@REM", "::"},
		".bat":  {"REM", "rem", "@REM", "::"},
		".html": {"<!--", "//", "/*", "*"},
		".css":  {"/*", "*", "//"},
		".yml":  {"#"},
		".yaml": {"#"},
		".toml": {"#"},
		".md":   nil, // prose: every line counts
	}

	auditWord := regexp.MustCompile(`(?i)(аудит|audit)[^\w]{0,3}#\d{1,}`)
	numberToken := regexp.MustCompile(`#[0-9]{3,5}(?:[^0-9]|$)`)
	issueLink := regexp.MustCompile(`[\w.\-]+/[\w.\-]*#[0-9]+`)

	var offenders []string
	err = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if path != root && skipDirs[info.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		ext := filepath.Ext(path)
		prefixes, tracked := commentPrefixes[ext]
		if !tracked || rel == "TODO.md" || info.Size() > 1<<20 {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		prose := prefixes == nil
		for i, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimLeft(line, " \t")
			isComment := prose
			for _, p := range prefixes {
				if strings.HasPrefix(trimmed, p) {
					isComment = true
					break
				}
			}
			where := rel + ":" + strconv.Itoa(i+1)
			if m := auditWord.FindString(line); m != "" {
				offenders = append(offenders, where+": "+m)
			} else if isComment && citesNumber(numberToken, issueLink, line) {
				offenders = append(offenders, where+": "+numberToken.FindString(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan of %s: %v", root, err)
	}
	if len(offenders) > 0 {
		t.Errorf("repository cites finding numbers (%d places):\n\t%s",
			len(offenders), strings.Join(offenders, "\n\t"))
	}
}

// citesNumber reports whether the line holds a "#" glued to a three- to
// five-digit number. Matches covered by an external issue link are not
// citations of this project's tracker, so a line made only of those is clean.
func citesNumber(number, issueLink *regexp.Regexp, line string) bool {
	linked := make(map[int]bool)
	for _, m := range issueLink.FindAllStringIndex(line, -1) {
		for pos := m[0]; pos < m[1]; pos++ {
			linked[pos] = true
		}
	}
	for _, m := range number.FindAllStringIndex(line, -1) {
		if !linked[m[0]] {
			return true
		}
	}
	return false
}
