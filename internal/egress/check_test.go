package egress

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

const checkFixture = `{"nodes":[
	{"id":"id-a","name":"node-a","proto":"ss","server":"192.0.2.10","port":443},
	{"id":"id-b","name":"node-b","proto":"ss","server":"192.0.2.11","port":443}]}`

// checker answers for every id the build it was handed contains, so the same
// script serves a full pool and a one-node copy.
const checker = `for a in "$@"; do case "$a" in
  --build=*) b="${a#*=}";;
  --checked=*) c="${a#*=}";;
esac; done
ids=$(grep -o '"id":"[^"]*"' "$b" | cut -d'"' -f4)
out='{"checks":["tcp"],"results":{"tcp":{'
sep=''
for id in $ids; do
  if [ "$id" = "id-b" ]; then v='{"ok":false,"error":"timeout"}'; else v='{"ok":true,"delay_ms":42}'; fi
  out="$out$sep\"$id\":$v"; sep=','
done
printf '%s' "$out}}}" > "$c"`

func checkRefresher(t *testing.T, check string) (*Refresher, *Ledger, string) {
	t.Helper()
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "build.json"), []byte(checkFixture), 0o600); err != nil {
		t.Fatalf("writing the build: %v", err)
	}
	ledger, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.json"))
	if err != nil {
		t.Fatalf("opening the ledger: %v", err)
	}
	recorder := &reloadRecorder{now: "DIRECT"}
	srv := recorder.server(t)
	rot, err := NewRotator(RotatorConfig{Controller: srv.URL, Group: "egress", ProbeCount: 2})
	if err != nil {
		t.Fatalf("building the rotator: %v", err)
	}
	f, err := NewRefresher(RefreshConfig{
		Command: fakeBuilder(t, checker),
		Out:     out,
		Sources: store(t),
		Rotator: rot,
		Ledger:  ledger,
		Check:   check,
	})
	if err != nil {
		t.Fatalf("building the refresher: %v", err)
	}
	return f, ledger, out
}

// A full manual check goes through the tool the rebuild uses and lands in the
// ledger, so the table and the next rotation read the same answer.
func TestAManualCheckUsesTheBuilder(t *testing.T) {
	f, ledger, _ := checkRefresher(t, "tcp")
	report, err := f.CheckNow(context.Background(), "")
	if err != nil {
		t.Fatalf("checking: %v", err)
	}
	if report.Checked != 2 || report.Alive != 1 || report.Failed != 1 {
		t.Fatalf("report = %+v, want 2 checked, 1 alive, 1 failed", report)
	}
	ok, found := ledger.Get("node-a")
	if !found || ok.State != NodeOK || ok.DelayMS != 42 || ok.Check != "tcp" {
		t.Errorf("node-a = %+v, want ok 42ms via tcp", ok)
	}
	bad, found := ledger.Get("node-b")
	if !found || bad.State != NodeFailed || bad.Reason != "timeout" {
		t.Errorf("node-b = %+v, want failed timeout", bad)
	}
}

// One row's button checks that node alone. The tool has no name filter, so the
// gateway hands it a one-node copy of the build; the rest of the ledger must
// not move.
func TestASingleRowChecksOnlyThatNode(t *testing.T) {
	f, ledger, _ := checkRefresher(t, "tcp")
	if err := ledger.Mark("node-b", NodeFailed, "tcp", 0, "still dead"); err != nil {
		t.Fatalf("seeding the ledger: %v", err)
	}
	report, err := f.CheckNow(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("checking node-a: %v", err)
	}
	if report.Checked != 1 || report.Alive != 1 || len(report.Results) != 1 || report.Results[0].Name != "node-a" {
		t.Fatalf("report = %+v, want only node-a", report)
	}
	if got, _ := ledger.Get("node-a"); got.State != NodeOK || got.DelayMS != 42 {
		t.Errorf("node-a = %+v, want the fresh 42ms", got)
	}
	if got, _ := ledger.Get("node-b"); got.Reason != "still dead" {
		t.Errorf("node-b = %+v, the row button must not touch it", got)
	}
}

// Measure is the manual path: it may revive a failed node, but a burn is a
// decision and survives a measurement.
func TestMeasureRevivesFailureButNotBurn(t *testing.T) {
	ledger, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.json"))
	if err != nil {
		t.Fatalf("opening the ledger: %v", err)
	}
	if err := ledger.Mark("failed", NodeFailed, "tcp", 0, "timeout"); err != nil {
		t.Fatalf("marking: %v", err)
	}
	if err := ledger.Measure("failed", NodeOK, "tcp", 12, ""); err != nil {
		t.Fatalf("measuring: %v", err)
	}
	if got, _ := ledger.Get("failed"); got.State != NodeOK || got.DelayMS != 12 {
		t.Errorf("failed = %+v, want the new ok verdict", got)
	}

	if err := ledger.Burn("burned", "quota"); err != nil {
		t.Fatalf("burning: %v", err)
	}
	if err := ledger.Measure("burned", NodeOK, "tcp", 12, ""); err != nil {
		t.Fatalf("measuring: %v", err)
	}
	if got, _ := ledger.Get("burned"); got.State != NodeBurned {
		t.Errorf("burned = %+v, a burn must survive a check", got)
	}
}

// The build keeps source names and can carry nodes the core refused to load;
// the panel only shows what nodes.json lists. The verdict must land on the
// cleaned profile name, and a node without a row must not be counted.
func TestTheVerdictLandsOnTheProfileRow(t *testing.T) {
	out := t.TempDir()
	build := `{"nodes":[
		{"id":"id-a","name":"#_2wy node-a","proto":"ss","server":"192.0.2.10","port":443},
		{"id":"id-c","name":"node-c","proto":"ss","server":"192.0.2.12","port":443}]}`
	if err := os.WriteFile(filepath.Join(out, "build.json"), []byte(build), 0o600); err != nil {
		t.Fatalf("writing the build: %v", err)
	}
	nodes := `{"nodes":[{"name":"node-a","proto":"ss","server":"192.0.2.10","port":443}]}`
	if err := os.WriteFile(filepath.Join(out, "nodes.json"), []byte(nodes), 0o600); err != nil {
		t.Fatalf("writing the profile list: %v", err)
	}
	ledger, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.json"))
	if err != nil {
		t.Fatalf("opening the ledger: %v", err)
	}
	script := `for a in "$@"; do case "$a" in
  --build=*) b="${a#*=}";;
  --checked=*) c="${a#*=}";;
esac; done
ids=$(grep -o '"id":"[^"]*"' "$b" | cut -d'"' -f4)
out='{"checks":["tcp"],"results":{"tcp":{'
sep=''
for id in $ids; do out="$out$sep\"$id\":{\"ok\":true,\"delay_ms\":7}"; sep=','; done
printf '%s' "$out}}}" > "$c"`
	recorder := &reloadRecorder{now: "DIRECT"}
	srv := recorder.server(t)
	rot, err := NewRotator(RotatorConfig{Controller: srv.URL, Group: "egress", ProbeCount: 2})
	if err != nil {
		t.Fatalf("building the rotator: %v", err)
	}
	f, err := NewRefresher(RefreshConfig{
		Command: fakeBuilder(t, script),
		Out:     out,
		Sources: store(t),
		Rotator: rot,
		Ledger:  ledger,
		Check:   "tcp",
	})
	if err != nil {
		t.Fatalf("building the refresher: %v", err)
	}
	report, err := f.CheckNow(context.Background(), "")
	if err != nil {
		t.Fatalf("checking: %v", err)
	}
	if report.Checked != 1 || report.Results[0].Name != "node-a" {
		t.Fatalf("report = %+v, want only the profile row node-a", report)
	}
	if got, _ := ledger.Get("node-a"); got.State != NodeOK || got.DelayMS != 7 {
		t.Errorf("node-a = %+v, want the fresh verdict under the profile name", got)
	}

	row, err := f.CheckNow(context.Background(), "node-a")
	if err != nil {
		t.Fatalf("checking the row: %v", err)
	}
	if row.Checked != 1 || row.Results[0].Name != "node-a" {
		t.Fatalf("row report = %+v, want node-a under the profile name", row)
	}
}

// Two sources can carry the same remark with different servers; only one of
// them survives into the profile. The duplicate must not write its verdict
// onto the surviving row just because the cleaned name matches.
func TestADuplicateNameDoesNotOverwriteTheProfileRow(t *testing.T) {
	out := t.TempDir()
	build := `{"nodes":[
		{"id":"id-a","name":"node-a","proto":"ss","server":"192.0.2.10","port":443},
		{"id":"id-dead","name":"#_2wy node-a","proto":"ss","server":"192.0.2.99","port":443}]}`
	if err := os.WriteFile(filepath.Join(out, "build.json"), []byte(build), 0o600); err != nil {
		t.Fatalf("writing the build: %v", err)
	}
	nodes := `{"nodes":[{"name":"node-a","proto":"ss","server":"192.0.2.10","port":443}]}`
	if err := os.WriteFile(filepath.Join(out, "nodes.json"), []byte(nodes), 0o600); err != nil {
		t.Fatalf("writing the profile list: %v", err)
	}
	ledger, err := OpenLedger(filepath.Join(t.TempDir(), "ledger.json"))
	if err != nil {
		t.Fatalf("opening the ledger: %v", err)
	}
	script := `for a in "$@"; do case "$a" in
  --build=*) b="${a#*=}";;
  --checked=*) c="${a#*=}";;
esac; done
ids=$(grep -o '"id":"[^"]*"' "$b" | cut -d'"' -f4)
out='{"checks":["tcp"],"results":{"tcp":{'
sep=''
for id in $ids; do
  if [ "$id" = "id-dead" ]; then v='{"ok":false,"error":"timeout"}'; else v='{"ok":true,"delay_ms":9}'; fi
  out="$out$sep\"$id\":$v"; sep=','
done
printf '%s' "$out}}}" > "$c"`
	recorder := &reloadRecorder{now: "DIRECT"}
	srv := recorder.server(t)
	rot, err := NewRotator(RotatorConfig{Controller: srv.URL, Group: "egress", ProbeCount: 2})
	if err != nil {
		t.Fatalf("building the rotator: %v", err)
	}
	f, err := NewRefresher(RefreshConfig{
		Command: fakeBuilder(t, script),
		Out:     out,
		Sources: store(t),
		Rotator: rot,
		Ledger:  ledger,
		Check:   "tcp",
	})
	if err != nil {
		t.Fatalf("building the refresher: %v", err)
	}
	report, err := f.CheckNow(context.Background(), "")
	if err != nil {
		t.Fatalf("checking: %v", err)
	}
	if report.Checked != 1 || report.Alive != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want the one profile row, alive", report)
	}
	if got, _ := ledger.Get("node-a"); got.State != NodeOK || got.DelayMS != 9 {
		t.Errorf("node-a = %+v, want the live variant's verdict", got)
	}
}

// A parallel sweep can lose a dial that answers alone. The failed rows are
// rechecked serially, and the quiet answer replaces the busy one.
func TestAFailureIsConfirmedSerially(t *testing.T) {
	f, ledger, _ := checkRefresher(t, "tcp")
	marker := filepath.Join(t.TempDir(), "first")
	script := `for a in "$@"; do case "$a" in
  --build=*) b="${a#*=}";;
  --checked=*) c="${a#*=}";;
esac; done
ids=$(grep -o '"id":"[^"]*"' "$b" | cut -d'"' -f4)
out='{"checks":["tcp"],"results":{"tcp":{'
sep=''
for id in $ids; do
  if [ "$id" = "id-b" ] && [ ! -f ` + marker + ` ]; then v='{"ok":false,"error":"timeout"}'; else v='{"ok":true,"delay_ms":11}'; fi
  out="$out$sep\"$id\":$v"; sep=','
done
if [ ! -f ` + marker + ` ]; then : > ` + marker + `; fi
printf '%s' "$out}}}" > "$c"`
	f.cfg.Command = fakeBuilder(t, script)
	report, err := f.CheckNow(context.Background(), "")
	if err != nil {
		t.Fatalf("checking: %v", err)
	}
	if report.Failed != 0 || report.Alive != 2 {
		t.Fatalf("report = %+v, want the serial retry to clear the failure", report)
	}
	if got, _ := ledger.Get("node-b"); got.State != NodeOK || got.DelayMS != 11 {
		t.Errorf("node-b = %+v, want the retry verdict", got)
	}
}
