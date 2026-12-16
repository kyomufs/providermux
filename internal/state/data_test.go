package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadLogFiltersLevelSearchAndLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	var lines []string
	lines = append(lines, "2026-12-16 10:00:00.000 INFO old daemon line")
	for i := 0; i < 4; i++ {
		lines = append(lines, "2026-12-16 10:00:0"+string(rune('1'+i))+".000 WARN provider reset "+string(rune('a'+i)))
	}
	lines = append(lines, "2026-12-16 10:00:09.000 ERROR provider failed")
	lines = append(lines, "garbage line")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	page, err := ReadLog(path, "warn", "Provider", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(page.Entries))
	}
	if page.Entries[0].Message != "provider reset c" || page.Entries[1].Message != "provider reset d" {
		t.Fatalf("newest matches not kept oldest-first: %+v", page.Entries)
	}
	if !page.Truncated {
		t.Fatal("limit must mark the page truncated")
	}
	if strings.ToUpper(page.Entries[0].Level) != "WARN" {
		t.Fatalf("level = %q", page.Entries[0].Level)
	}

	raw, err := ReadLog(path, "RAW", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw.Entries) != 1 || raw.Entries[0].Message != "garbage line" {
		t.Fatalf("RAW lines = %+v", raw.Entries)
	}
}

func TestReadLogZeroLimitReadsTheWholeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	old := "2026-12-16 08:00:00.000 INFO ancient all-time marker\n"
	filler := "2026-12-16 09:00:02.000 INFO pad pad pad pad\n"
	// Larger than the normal 4 MiB tail window: "all" must not inherit it.
	content := old + strings.Repeat(filler, (5<<20)/len(filler))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	page, err := ReadLog(path, "INFO", "ancient all-time marker", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 1 || page.Entries[0].Message != "ancient all-time marker" {
		t.Fatalf("all-time read lost the oldest line: %+v", page.Entries)
	}
	if page.Truncated {
		t.Fatal("zero limit must not report truncation")
	}
}

func TestClearLogTruncatesCurrentAndRemovesRotations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	for _, name := range []string{"app.log", "app.log.1", "app.log.2"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("line\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := ClearLog(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("current log disappeared: %v", err)
	}
	if info.Size() != 0 {
		t.Fatalf("current log size = %d, want 0", info.Size())
	}
	for _, name := range []string{"app.log.1", "app.log.2"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("rotation %s still exists: %v", name, err)
		}
	}
}

func TestPruneLogsDropsOldRotationsOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	old := filepath.Join(dir, "app.log.2")
	recent := filepath.Join(dir, "app.log.1")
	for _, name := range []string{path, recent, old} {
		if err := os.WriteFile(name, []byte("line\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	removed, err := PruneLogs(path, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old rotation remains: %v", err)
	}
	for _, name := range []string{path, recent} {
		if _, err := os.Stat(name); err != nil {
			t.Fatalf("kept file %s missing: %v", name, err)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestLogFileSizeIgnoresStrayGenerations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	for _, name := range []string{"app.log", "app.log.1", "app.log.4", "app.log.old", "app.log.tmp"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bytes, files, err := LogFileSize(path)
	if err != nil {
		t.Fatal(err)
	}
	// Only the current file and the managed .1 generation count: ClearLog does
	// not remove the rest, so their bytes must not look reclaimable.
	if files != 2 || bytes != 2 {
		t.Fatalf("files=%d bytes=%d, want 2/2", files, bytes)
	}
}

func TestReadLogKeepsLineAtWindowBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	const window = 4 << 20
	first := "2026-12-16 09:00:00.000 INFO ancient first\n"
	target := "2026-12-16 09:00:01.000 INFO boundary target\n"
	filler := "2026-12-16 09:00:02.000 INFO pad pad pad pad\n"
	rest := target
	if n := (window - len(rest)) / len(filler); n > 0 {
		rest += strings.Repeat(filler, n)
	}
	// Pad the last line with spaces so the window starts exactly after the
	// first newline, not in the middle of a line.
	if pad := window - len(rest); pad > 0 {
		rest += strings.Repeat("x", pad-1) + "\n"
	}
	content := first + rest
	if len(content) != window+len(first) {
		t.Fatalf("fixture size = %d, want %d", len(content), window+len(first))
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	page, err := ReadLog(path, "INFO", "boundary target", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 1 || page.Entries[0].Message != "boundary target" {
		t.Fatalf("first line of the window was lost: %+v", page.Entries)
	}
	if page.Truncated {
		t.Fatal("no older line matches, so the page must not claim truncation")
	}
}

func TestReadLogTruncatedOnlyWhenOlderLineMatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	const window = 4 << 20
	old := "2026-12-16 08:00:00.000 INFO ancient marker\n"
	filler := "2026-12-16 09:00:02.000 INFO pad pad pad pad\n"
	rest := "2026-12-16 10:00:00.000 INFO recent marker\n"
	if n := (window - len(rest)) / len(filler); n > 0 {
		rest += strings.Repeat(filler, n)
	}
	if pad := window - len(rest); pad > 0 {
		rest += strings.Repeat("x", pad-1) + "\n"
	}
	content := old + rest
	if len(content) != window+len(old) {
		t.Fatalf("fixture size = %d, want %d", len(content), window+len(old))
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	recent, err := ReadLog(path, "INFO", "recent marker", 10)
	if err != nil {
		t.Fatal(err)
	}
	if recent.Truncated {
		t.Fatal("an older non-matching line must not mark the page truncated")
	}

	ancient, err := ReadLog(path, "INFO", "ancient marker", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ancient.Entries) != 0 || !ancient.Truncated {
		t.Fatalf("older matching line must be reported as truncated: %+v", ancient)
	}
}
