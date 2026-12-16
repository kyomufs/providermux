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
