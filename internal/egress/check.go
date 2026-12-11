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
	nodesArtifact   = "nodes.json"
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
	// Проверка требует собранного пула, а пул берётся из подписок. Пустой
	// артефакт — это не ошибка оператора, а первое нажатие после установки:
	// собираем тем же путём, что и refresh, и проверяем уже его. run здесь,
	// а не Run: гейт CheckNow уже держит, и Run заперся бы на нём.
	if _, err := os.Stat(buildPath); err != nil {
		if _, err := f.run(ctx); err != nil {
			return CheckReport{}, fmt.Errorf("egress: build before check: %w", err)
		}
	}
	if name != "" {
		tmp, err := filterBuild(buildPath, []string{name})
		if err != nil {
			return CheckReport{}, err
		}
		defer os.RemoveAll(tmp)
		dir = tmp
		buildPath = filepath.Join(tmp, buildArtifact)
	}
	if err := f.runCheck(ctx, dir, buildPath, 0); err != nil {
		return CheckReport{}, err
	}
	report, err := f.importChecked(dir, name)
	if err != nil {
		return CheckReport{}, err
	}
	if name == "" && report.Failed > 0 {
		// A parallel sweep can time out a node that answers on its own: the
		// core is busy with the other 198 dials. Confirm the failures one at a
		// time before the table calls them dead; the second answer is still
		// proxprobe with the same mode.
		if confirmed, err := f.confirmFailed(ctx, dir, report); err == nil {
			report = confirmed
		}
	}
	return report, nil
}

func (f *Refresher) runCheck(ctx context.Context, dir, buildPath string, jobs int) error {
	args := []string{
		"check",
		"--check=" + f.checkValue(),
		"--state-dir=" + dir,
		"--build=" + buildPath,
		"--checked=" + filepath.Join(dir, checkedArtifact),
	}
	if jobs > 0 {
		args = append(args, fmt.Sprintf("--jobs=%d", jobs))
	}
	cmd := exec.CommandContext(ctx, f.cfg.Command, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if f.cfg.Log != nil {
			f.cfg.Log.Warn("egress check: %s", tail(string(out), 2000))
		}
		return fmt.Errorf("%s: %s", filepath.Base(f.cfg.Command), verdictLine(f.cfg.Command, string(out), err))
	}
	return nil
}

// confirmFailed rechecks the failed rows serially and folds the second answer
// back into the report. A failure is a verdict, so it is not reported until a
// quiet pass agrees with it.
func (f *Refresher) confirmFailed(ctx context.Context, dir string, report CheckReport) (CheckReport, error) {
	var failed []string
	for _, row := range report.Results {
		if !row.OK {
			failed = append(failed, row.Name)
		}
	}
	if len(failed) == 0 {
		return report, nil
	}
	tmp, err := filterBuild(filepath.Join(dir, buildArtifact), failed)
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(tmp)
	if err := f.runCheck(ctx, tmp, filepath.Join(tmp, buildArtifact), 1); err != nil {
		return report, err
	}
	retry, err := f.importChecked(tmp, "")
	if err != nil {
		return report, err
	}
	second := make(map[string]CheckResult, len(retry.Results))
	for _, row := range retry.Results {
		second[row.Name] = row
	}
	report.Checked, report.Alive, report.Failed = 0, 0, 0
	for i, row := range report.Results {
		if again, ok := second[row.Name]; ok {
			row = again
			report.Results[i] = row
		}
		report.Checked++
		if row.OK {
			report.Alive++
		} else {
			report.Failed++
		}
	}
	return report, nil
}

// filterBuild writes a build artifact carrying the named nodes into a
// temporary directory. The copy is self-consistent: the builder's digest
// covers the node list, not the source counts, so a small pool checks like any
// other.
//
// Exact names win: a cleaned name can match a duplicate from another source
// whose address is not in the profile.
func filterBuild(path string, names []string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("egress: no build artifact to check: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("egress: build artifact does not parse: %w", err)
	}
	want := make(map[string]bool, len(names))
	for _, name := range names {
		want[name] = true
	}
	nodes, _ := doc["nodes"].([]any)
	var found []any
	matched := make(map[string]bool, len(names))
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		if raw := nodeName(node); want[raw] && !matched[raw] {
			found = append(found, node)
			matched[raw] = true
		}
	}
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		cleaned := cleanName(nodeName(node))
		if want[cleaned] && !matched[cleaned] {
			found = append(found, node)
			matched[cleaned] = true
		}
	}
	if len(found) == 0 {
		return "", fmt.Errorf("egress: no node %q in the last build", strings.Join(names, ", "))
	}
	doc["nodes"] = found
	doc["parsed"] = len(found)
	doc["unique"] = len(found)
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
	// The profile list is what maps a source name to the row the panel shows;
	// without it a row check would land under the raw name.
	if profile, err := os.ReadFile(filepath.Join(filepath.Dir(path), nodesArtifact)); err == nil {
		_ = os.WriteFile(filepath.Join(tmp, nodesArtifact), profile, 0o600)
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

	profile := readProfile(dir)
	report := CheckReport{Check: strings.Join(checked.Checks, ","), Results: []CheckResult{}}
	for _, node := range build.Nodes {
		if only != "" && node.Name != only && cleanName(node.Name) != only {
			continue
		}
		verdict, check, ok := lastVerdict(checked.Results, node.ID)
		if !ok {
			continue
		}
		key, known := f.resolveName(node, profile)
		if !known {
			// The controller carries fewer rows than the build: proxprobe
			// drops proxies the core cannot load. Counting them here would
			// make the button's numbers disagree with the table.
			continue
		}
		state := NodeOK
		if !verdict.OK {
			state = NodeFailed
		}
		delay := int(verdict.DelayMS + 0.5)
		// Measure, not Mark: the operator asked for this node now, and a
		// previous failure must not outvote a fresh answer. A burn stays:
		// that is a decision, not a measurement.
		if err := f.cfg.Ledger.Measure(key, state, check, delay, verdict.Error); err != nil {
			return report, fmt.Errorf("egress: recording the check: %w", err)
		}
		report.Checked++
		if verdict.OK {
			report.Alive++
		} else {
			report.Failed++
		}
		report.Results = append(report.Results, CheckResult{
			Name:    key,
			OK:      verdict.OK,
			DelayMS: delay,
			Error:   verdict.Error,
		})
	}
	return report, nil
}

// profileIndex is the set of rows the panel shows, read from nodes.json.
type profileIndex struct {
	names map[string]bool
	addr  map[string][]string
}

func readProfile(dir string) profileIndex {
	raw, err := os.ReadFile(filepath.Join(dir, nodesArtifact))
	if err != nil {
		return profileIndex{}
	}
	var doc struct {
		Nodes []struct {
			Name   string `json:"name"`
			Proto  string `json:"proto"`
			Server string `json:"server"`
			Port   int    `json:"port"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return profileIndex{}
	}
	idx := profileIndex{names: make(map[string]bool, len(doc.Nodes)), addr: map[string][]string{}}
	for _, node := range doc.Nodes {
		if node.Name == "" {
			continue
		}
		idx.names[node.Name] = true
		key := fmt.Sprintf("%s|%s|%d", node.Proto, node.Server, node.Port)
		idx.addr[key] = append(idx.addr[key], node.Name)
	}
	return idx
}

// resolveName finds the profile row a build node became.
//
// The build artifact keeps the source name ("#_2wy 🇫🇮 …"), while the profile
// and the ledger use the cleaned one. The address is a second handle: some
// sources repeat a name with different parameters, and only one variant
// survives into the profile. A node with no row is skipped: the button must
// count what the table can show.
func (f *Refresher) resolveName(node buildNode, idx profileIndex) (string, bool) {
	if node.Name == "" {
		return "", false
	}
	if len(idx.names) == 0 {
		return node.Name, true
	}
	key := fmt.Sprintf("%s|%s|%d", node.Proto, node.Server, node.Port)
	names := idx.addr[key]
	// The address is the identity. A name is not: sources repeat a remark
	// with different servers, and one of them may carry a "#… " prefix that
	// makes it look like the profile row. Mapping by cleaned name alone sent
	// a dead duplicate's verdict onto a live row.
	if len(names) == 1 {
		return names[0], true
	}
	for _, name := range names {
		if name == node.Name {
			return name, true
		}
	}
	return "", false
}

// cleanName drops a leading comment marker such as "#_2wy " that sources put
// in front of a remark.
func cleanName(name string) string {
	if strings.HasPrefix(name, "#") {
		if i := strings.IndexByte(name, ' '); i > 0 {
			return name[i+1:]
		}
	}
	return name
}
