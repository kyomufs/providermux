package egress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The builder's stage artifacts, next to the profile it writes.
const (
	buildArtifact   = "build.json"
	checkedArtifact = "checked.json"
)

// CheckReport is the outcome of one manual check, in the shape the panel shows.
type CheckReport struct {
	Check   string        `json:"check"`
	Checked int           `json:"checked"`
	Alive   int           `json:"alive"`
	Failed  int           `json:"failed"`
	Results []CheckResult `json:"results"`
}

// CheckResult is one node's verdict from the builder.
type CheckResult struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	DelayMS int    `json:"delay_ms,omitempty"`
	Error   string `json:"error,omitempty"`
}

// CheckNow probes the saved pool with the same tool and the same mode the
// rebuild uses.
//
// Identity was the point: the panel used to sweep nodes through the controller
// while the builder measured them through its own probe instance, so one node
// had two answers. Here both paths run `proxprobe check` over the artifacts the
// last build wrote. A single node is checked by copying its entry into a
// temporary build: the tool has no name filter, and adding one to its CLI would
// split the check path in two again.
func (f *Refresher) CheckNow(ctx context.Context, name string) (CheckReport, error) {
	if f == nil {
		return CheckReport{}, errNoRefresher
	}
	mode := f.checkValue()
	if mode == "none" {
		return CheckReport{}, errors.New("egress: checks are off: choose tcp or http")
	}

	select {
	case f.gate <- struct{}{}:
		defer func() { <-f.gate }()
	case <-ctx.Done():
		return CheckReport{}, ctx.Err()
	}

	dir := f.cfg.Out
	buildPath := filepath.Join(dir, buildArtifact)
	if name != "" {
		tmp, err := filterBuild(buildPath, name)
		if err != nil {
			return CheckReport{}, err
		}
		defer os.RemoveAll(tmp)
		dir = tmp
		buildPath = filepath.Join(tmp, buildArtifact)
	}
	if _, err := os.Stat(buildPath); err != nil {
		return CheckReport{}, fmt.Errorf("egress: no build artifact to check: %w", err)
	}

	args := []string{
		"check",
		"--check=" + mode,
		"--state-dir=" + dir,
		"--build=" + buildPath,
		"--checked=" + filepath.Join(dir, checkedArtifact),
	}
	cmd := exec.CommandContext(ctx, f.cfg.Command, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if f.cfg.Log != nil {
			f.cfg.Log.Warn("egress check: %s", tail(string(out), 2000))
		}
		return CheckReport{}, fmt.Errorf("%s: %s", filepath.Base(f.cfg.Command), verdictLine(f.cfg.Command, string(out), err))
	}

	return f.importChecked(dir, name)
}

// filterBuild writes a build artifact carrying one node into a temporary
// directory. The copy is self-consistent: the builder's digest covers the node
// list, not the source counts, so a one-node pool checks like any other.
func filterBuild(path, name string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("egress: no build artifact to check: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("egress: build artifact does not parse: %w", err)
	}
	nodes, _ := doc["nodes"].([]any)
	var found map[string]any
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		if nodeName(node) == name {
			found = node
			break
		}
	}
	if found == nil {
		return "", fmt.Errorf("egress: no node %q in the last build", name)
	}
	doc["nodes"] = []any{found}
	doc["parsed"] = 1
	doc["unique"] = 1
	doc["duplicates"] = 0
	doc["skipped"] = 0
	body, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("egress: staging the node: %w", err)
	}
	tmp, err := os.MkdirTemp("", "pmux-check-")
	if err != nil {
		return "", fmt.Errorf("egress: staging the node: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, buildArtifact), body, 0o600); err != nil {
		os.RemoveAll(tmp)
		return "", fmt.Errorf("egress: staging the node: %w", err)
	}
	return tmp, nil
}

func nodeName(node map[string]any) string {
	name, _ := node["name"].(string)
	return name
}

// importChecked copies the tool's verdicts into the ledger, which is the one
// place the panel reads.
func (f *Refresher) importChecked(dir, only string) (CheckReport, error) {
	buildRaw, err := os.ReadFile(filepath.Join(dir, buildArtifact))
	if err != nil {
		return CheckReport{}, fmt.Errorf("egress: reading the build artifact: %w", err)
	}
	var build struct {
		Nodes []buildNode `json:"nodes"`
	}
	if err := json.Unmarshal(buildRaw, &build); err != nil {
		return CheckReport{}, fmt.Errorf("egress: build artifact does not parse: %w", err)
	}
	checkedRaw, err := os.ReadFile(filepath.Join(dir, checkedArtifact))
	if err != nil {
		return CheckReport{}, fmt.Errorf("egress: reading the check artifact: %w", err)
	}
	var checked struct {
		Checks  []string                           `json:"checks"`
		Results map[string]map[string]buildVerdict `json:"results"`
	}
	if err := json.Unmarshal(checkedRaw, &checked); err != nil {
		return CheckReport{}, fmt.Errorf("egress: check artifact does not parse: %w", err)
	}

	report := CheckReport{Check: strings.Join(checked.Checks, ","), Results: []CheckResult{}}
	for _, node := range build.Nodes {
		if only != "" && node.Name != only {
			continue
		}
		verdict, check, ok := lastVerdict(checked.Results, node.ID)
		if !ok {
			continue
		}
		state := NodeOK
		if !verdict.OK {
			state = NodeFailed
		}
		delay := int(verdict.DelayMS + 0.5)
		if f.cfg.Ledger != nil && node.Name != "" {
			// Measure, not Mark: the operator asked for this node now, and a
			// previous failure must not outvote a fresh answer. A burn stays:
			// that is a decision, not a measurement.
			if err := f.cfg.Ledger.Measure(node.Name, state, check, delay, verdict.Error); err != nil {
				return report, fmt.Errorf("egress: recording the check: %w", err)
			}
		}
		report.Checked++
		if verdict.OK {
			report.Alive++
		} else {
			report.Failed++
		}
		report.Results = append(report.Results, CheckResult{
			Name:    node.Name,
			OK:      verdict.OK,
			DelayMS: delay,
			Error:   verdict.Error,
		})
	}
	return report, nil
}
