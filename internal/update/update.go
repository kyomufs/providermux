// Package update answers one question about the running binary: is there a
// newer commit on the configured GitHub branch than the one this binary was
// built from?
//
// WHY GITHUB COMMITS AND NOT RELEASES. The project deploys from the tip of
// main through a Nix pin, so a release tag would lag behind what is actually
// deployable. The commits API is public for a public repository and needs no
// token; an optional GITHUB_TOKEN (or GH_TOKEN) raises the rate limit.
package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// DefaultRepo is the repository that publishes providermux.
const DefaultRepo = "kyomufs/providermux"

// DefaultTTL keeps an explicit panel refresh from hitting GitHub on every
// click while still noticing a new commit the same workday.
const DefaultTTL = 10 * time.Minute

// Result is the answer shown by the panel and stored in the short cache.
type Result struct {
	// Repo is the owner/name pair that was queried.
	Repo string `json:"repo"`
	// Current is the commit this binary was built from, if known.
	Current string `json:"current"`
	// Available is true when Latest points at a different commit.
	Available bool `json:"available"`
	// LatestCommit is the full SHA of the branch tip.
	LatestCommit string `json:"latest_commit,omitempty"`
	// LatestShort is the abbreviated SHA for display.
	LatestShort string `json:"latest_short,omitempty"`
	// LatestMessage is the first line of the latest commit message.
	LatestMessage string `json:"latest_message,omitempty"`
	// LatestDate is the committer date in RFC3339.
	LatestDate string `json:"latest_date,omitempty"`
	// LatestURL opens the latest commit on GitHub.
	LatestURL string `json:"latest_url,omitempty"`
	// CompareURL opens the diff between the running and latest commit.
	CompareURL string `json:"compare_url,omitempty"`
	// CheckedAt is when the last successful or failed check finished.
	CheckedAt string `json:"checked_at"`
	// Cached is true when the answer came from the short in-memory cache.
	Cached bool `json:"cached,omitempty"`
	// Error describes why the last check failed; empty on success.
	Error string `json:"error,omitempty"`
}

type commitResponse struct {
	SHA     string `json:"sha"`
	HTMLURL string `json:"html_url"`
	Commit  struct {
		Message string `json:"message"`
		Author  struct {
			Date time.Time `json:"date"`
		} `json:"author"`
		Committer struct {
			Date time.Time `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

// Checker performs and caches GitHub commit checks. Fields are exported so
// tests can point it at a local server without touching the network.
type Checker struct {
	Repo    string
	Commit  string
	Client  *http.Client
	APIBase string
	TTL     time.Duration
	Now     func() time.Time

	mu       sync.Mutex
	cached   *Result
	cachedAt time.Time
	cacheTTL time.Duration
}

// NewChecker builds the checker used by the daemon.
func NewChecker(commit string) *Checker {
	return &Checker{
		Repo:    DefaultRepo,
		Commit:  strings.TrimSpace(commit),
		Client:  &http.Client{Timeout: 8 * time.Second},
		APIBase: "https://api.github.com",
		TTL:     DefaultTTL,
		Now:     time.Now,
	}
}

// Check returns the cached answer when it is fresh, unless force asks GitHub
// again. Network failures are cached briefly so a dead connection does not
// hold every panel poll open for the full timeout.
func (c *Checker) Check(ctx context.Context, force bool) Result {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	if !force && c.cached != nil && now.Sub(c.cachedAt) < c.cacheTTL {
		out := *c.cached
		out.Cached = true
		return out
	}

	out := c.fetch(ctx)
	out.CheckedAt = c.now().UTC().Format(time.RFC3339)
	if c.Repo == "" {
		c.Repo = DefaultRepo
	}
	out.Repo = c.Repo
	out.Current = c.Commit
	c.cached = &out
	c.cachedAt = c.now()
	c.cacheTTL = c.ttl()
	if out.Error != "" && c.cacheTTL > 30*time.Second {
		c.cacheTTL = 30 * time.Second
	}
	return out
}

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Checker) ttl() time.Duration {
	if c.TTL > 0 {
		return c.TTL
	}
	return DefaultTTL
}

func (c *Checker) fetch(ctx context.Context) Result {
	repo := c.Repo
	if repo == "" {
		repo = DefaultRepo
	}
	base := strings.TrimRight(c.APIBase, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	url := base + "/repos/" + repo + "/commits/HEAD"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Result{Error: err.Error()}
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "providermux")
	if token := githubToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Error: "GitHub is unreachable: " + err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var apiErr struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &apiErr)
		msg := strings.TrimSpace(apiErr.Message)
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return Result{Error: fmt.Sprintf("GitHub returned HTTP %d: %s", resp.StatusCode, msg)}
	}

	var payload commitResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return Result{Error: "GitHub returned unreadable JSON: " + err.Error()}
	}
	latest := strings.TrimSpace(payload.SHA)
	if latest == "" {
		return Result{Error: "GitHub returned a commit without a SHA"}
	}
	short := latest
	if len(short) > 7 {
		short = short[:7]
	}
	msg := strings.TrimSpace(payload.Commit.Message)
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = strings.TrimSpace(msg[:i])
	}
	date := payload.Commit.Committer.Date
	if date.IsZero() {
		date = payload.Commit.Author.Date
	}
	htmlURL := payload.HTMLURL
	if htmlURL == "" {
		htmlURL = "https://github.com/" + repo + "/commit/" + latest
	}
	available := false
	current := c.Commit
	if current != "" {
		available = !SameCommit(current, latest)
	}
	out := Result{
		Repo:          repo,
		Current:       current,
		Available:     available,
		LatestCommit:  latest,
		LatestShort:   short,
		LatestMessage: msg,
		LatestURL:     htmlURL,
	}
	if !date.IsZero() {
		out.LatestDate = date.UTC().Format(time.RFC3339)
	}
	if available && current != "" {
		cur := current
		if len(cur) > 7 {
			cur = cur[:7]
		}
		out.CompareURL = "https://github.com/" + repo + "/compare/" + cur + "..." + latest
	}
	return out
}

// SameCommit compares a build stamp with a GitHub SHA. A short injected stamp
// (seven or more characters) is a prefix of the full SHA and names the same
// commit.
func SameCommit(a, b string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	b = strings.ToLower(strings.TrimSpace(b))
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if len(a) >= 7 && strings.HasPrefix(b, a) {
		return true
	}
	if len(b) >= 7 && strings.HasPrefix(a, b) {
		return true
	}
	return false
}

func githubToken() string {
	for _, key := range []string{"PROVIDERMUX_GITHUB_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}
