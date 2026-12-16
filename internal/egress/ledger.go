package egress

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Node states. "ok" and "failed" are measurements; "burned" is a decision made
// after the provider refused the address itself.
const (
	NodeOK     = "ok"
	NodeFailed = "failed"
	NodeBurned = "burned"
)

// NodeRecord is what the daemon remembers about one node between runs.
//
// The quota counter belongs to the address the provider saw, not to the node
// name, but the name is the only handle the controller gives us for changing
// that address. Keeping the decision here means a restart does not send traffic
// back through a node that is already known to be spent.
type NodeRecord struct {
	State   string    `json:"state"`
	Check   string    `json:"check,omitempty"`
	DelayMS int       `json:"delay_ms,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Updated time.Time `json:"updated"`
}

// Ledger persists node measurements and burn decisions.
//
// A missing file is an empty ledger, not an error: the first run has nothing to
// remember. Every write replaces the file atomically and is restricted to the
// owner, because the reason field can quote a provider refusal.
type Ledger struct {
	path  string
	mu    sync.Mutex
	nodes map[string]NodeRecord
}

// OpenLedger reads the ledger at path. An empty path keeps it in memory only.
func OpenLedger(path string) (*Ledger, error) {
	l := &Ledger{path: path, nodes: map[string]NodeRecord{}}
	if path == "" {
		return l, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return l, nil
		}
		return nil, fmt.Errorf("egress: reading %s: %w", path, err)
	}
	if len(raw) == 0 {
		return l, nil
	}
	var doc struct {
		Nodes map[string]NodeRecord `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("egress: decoding %s: %w", path, err)
	}
	for name, rec := range doc.Nodes {
		if rec.State == "" {
			continue
		}
		l.nodes[name] = rec
	}
	return l, nil
}

// Snapshot returns a copy of every record.
func (l *Ledger) Snapshot() map[string]NodeRecord {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]NodeRecord, len(l.nodes))
	for name, rec := range l.nodes {
		out[name] = rec
	}
	return out
}

// Get returns one record.
func (l *Ledger) Get(name string) (NodeRecord, bool) {
	if l == nil {
		return NodeRecord{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.nodes[name]
	return rec, ok
}

// Burned reports whether the node was burned by a quota refusal.
func (l *Ledger) Burned(name string) bool {
	rec, ok := l.Get(name)
	return ok && rec.State == NodeBurned
}

// Mark records a measurement.
//
// A failed or burned node keeps its verdict: the panel's "probe all" button and
// the periodic liveness check are measurements of whether a node answers, not
// decisions that the node has recovered. Reviving it here made a burn last only
// until the next automatic ping, which is exactly how a spent free lane kept
// being selected. Only a rebuild of the subscription list clears verdicts.
func (l *Ledger) Mark(name, state, check string, delay int, reason string) error {
	if l == nil || name == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if prev, ok := l.nodes[name]; ok && (prev.State == NodeFailed || prev.State == NodeBurned) {
		return nil
	}
	return l.setLocked(name, state, check, delay, reason)
}

// Measure records an explicit check of one node, overwriting an earlier
// measurement.
//
// Mark deliberately refuses to revive a failed node, because the periodic
// liveness check must not undo a verdict the operator is acting on. A manual
// check is different: the operator asked for this node now, and the answer is
// allowed to contradict the last one. A burn is still a decision rather than a
// measurement, so it survives.
func (l *Ledger) Measure(name, state, check string, delay int, reason string) error {
	if l == nil || name == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if prev, ok := l.nodes[name]; ok && prev.State == NodeBurned {
		return nil
	}
	return l.setLocked(name, state, check, delay, reason)
}

// Burn marks the node as spent and keeps the provider's reason.
func (l *Ledger) Burn(name, reason string) error {
	if l == nil || name == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.setLocked(name, NodeBurned, "", 0, reason)
}

// setLocked writes one record and persists it. The caller holds the lock.
func (l *Ledger) setLocked(name, state, check string, delay int, reason string) error {
	l.nodes[name] = NodeRecord{
		State:   state,
		Check:   check,
		DelayMS: delay,
		Reason:  reason,
		Updated: time.Now().UTC(),
	}
	return l.persistLocked()
}

// Reset clears the records for the named nodes. An empty list clears all.
//
// A reset is how a burned node returns to the pool after the operator has
// changed the subscription or decided the quota has rolled over.
func (l *Ledger) Reset(names []string) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	next := make(map[string]NodeRecord, len(l.nodes))
	for name, rec := range l.nodes {
		next[name] = rec
	}
	if len(names) == 0 {
		next = map[string]NodeRecord{}
	} else {
		for _, name := range names {
			delete(next, name)
		}
	}
	old := l.nodes
	l.nodes = next
	if err := l.persistLocked(); err != nil {
		l.nodes = old
		return err
	}
	return nil
}

// Prune drops records older than maxAge and reports how many were removed.
//
// A record without a timestamp predates the field; it is kept, because there is
// no evidence it is expired. Zero maxAge keeps everything.
func (l *Ledger) Prune(now time.Time, maxAge time.Duration) (int, error) {
	if l == nil || maxAge <= 0 {
		return 0, nil
	}
	cutoff := now.Add(-maxAge)
	l.mu.Lock()
	defer l.mu.Unlock()
	removed := 0
	next := make(map[string]NodeRecord, len(l.nodes))
	for name, rec := range l.nodes {
		if !rec.Updated.IsZero() && rec.Updated.Before(cutoff) {
			removed++
			continue
		}
		next[name] = rec
	}
	if removed == 0 {
		return 0, nil
	}
	old := l.nodes
	l.nodes = next
	if err := l.persistLocked(); err != nil {
		l.nodes = old
		return 0, err
	}
	return removed, nil
}

// Path returns the file the ledger persists to, or an empty string for an
// in-memory ledger.
func (l *Ledger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Counts returns the number of records by state, for status summaries.
func (l *Ledger) Counts() map[string]int {
	out := map[string]int{NodeOK: 0, NodeFailed: 0, NodeBurned: 0}
	for _, rec := range l.Snapshot() {
		out[rec.State]++
	}
	return out
}

// Names returns the names in stable order, used by tests and diagnostics.
func (l *Ledger) Names() []string {
	snap := l.Snapshot()
	out := make([]string, 0, len(snap))
	for name := range snap {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (l *Ledger) persistLocked() error {
	if l.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return fmt.Errorf("egress: creating the ledger directory: %w", err)
	}
	doc := struct {
		Nodes map[string]NodeRecord `json:"nodes"`
	}{Nodes: l.nodes}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("egress: encoding the ledger: %w", err)
	}
	raw = append(raw, '\n')
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("egress: writing %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, l.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("egress: replacing %s: %w", l.path, err)
	}
	return nil
}
