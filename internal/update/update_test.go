package update

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckDetectsNewCommitAndCaches(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/repos/owner/repo/commits/HEAD" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sha":      full,
			"html_url": "https://github.com/owner/repo/commit/" + full,
			"commit": map[string]any{
				"message": "feat: one change\nsecond line",
				"committer": map[string]any{
					"date": "2026-12-16T10:00:00Z",
				},
			},
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := &Checker{
		Repo:    "owner/repo",
		Commit:  "abcdef0123456789",
		Client:  srv.Client(),
		APIBase: srv.URL,
		TTL:     time.Minute,
		Now:     func() time.Time { return now },
	}

	got := c.Check(context.Background(), false)
	if got.Error != "" {
		t.Fatalf("unexpected error: %s", got.Error)
	}
	if !got.Available || got.LatestCommit != full || got.LatestShort != "0123456" {
		t.Fatalf("result = %+v", got)
	}
	if got.LatestMessage != "feat: one change" || got.LatestDate != "2026-12-16T10:00:00Z" {
		t.Fatalf("metadata = %+v", got)
	}
	if got.CompareURL != "https://github.com/owner/repo/compare/abcdef0..."+full {
		t.Fatalf("compare URL = %q", got.CompareURL)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	cached := c.Check(context.Background(), false)
	if !cached.Cached || !cached.Available || hits.Load() != 1 {
		t.Fatalf("cached = %+v hits=%d", cached, hits.Load())
	}

	forced := c.Check(context.Background(), true)
	if forced.Cached || hits.Load() != 2 {
		t.Fatalf("forced = %+v hits=%d", forced, hits.Load())
	}
}

func TestCheckSameCommitIsNotAnUpdate(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sha": full,
			"commit": map[string]any{
				"message": "current",
				"committer": map[string]any{
					"date": "2026-12-16T10:00:00Z",
				},
			},
		})
	}))
	defer srv.Close()
	c := &Checker{Repo: "owner/repo", Commit: full[:12], Client: srv.Client(), APIBase: srv.URL, TTL: time.Minute}
	got := c.Check(context.Background(), false)
	if got.Error != "" {
		t.Fatalf("unexpected error: %s", got.Error)
	}
	if got.Available || got.CompareURL != "" {
		t.Fatalf("same commit reported as update: %+v", got)
	}
	if got.LatestURL != "https://github.com/owner/repo/commit/"+full {
		t.Fatalf("fallback latest URL = %q", got.LatestURL)
	}
}

func TestCheckReportsHTTPErrorAndDoesNotCacheLong(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := &Checker{Repo: "owner/repo", Commit: "abc", Client: srv.Client(), APIBase: srv.URL, TTL: time.Hour, Now: func() time.Time { return now }}
	got := c.Check(context.Background(), false)
	if got.Error == "" || got.Available {
		t.Fatalf("result = %+v", got)
	}
	// Within the short error cache the result is reused...
	again := c.Check(context.Background(), false)
	if !again.Cached || hits.Load() != 1 {
		t.Fatalf("error retry = %+v hits=%d", again, hits.Load())
	}
	// ...but after 31 seconds a new request is made instead of waiting an hour.
	now = now.Add(31 * time.Second)
	_ = c.Check(context.Background(), false)
	if hits.Load() != 2 {
		t.Fatalf("hits after error cache = %d, want 2", hits.Load())
	}
}

func TestSameCommit(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	if !SameCommit(full[:12], full) || !SameCommit(full, full[:7]) || !SameCommit(full, full) {
		t.Fatal("prefixes of the same commit must match")
	}
	if SameCommit("", full) || SameCommit("abcdef", full) || SameCommit("diff", full) {
		t.Fatal("different or too-short stamps must not match")
	}
}
