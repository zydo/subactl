package bench

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeGroup lays out one group's results as bench run does.
func writeGroup(t *testing.T, dir, name string, runs []Summary) {
	t.Helper()
	writeGroupAs(t, dir, name, name, runs)
}

// writeGroupAs saves the runs of a group under a label of their own, as
// bench run --label does for a variant.
func writeGroupAs(t *testing.T, dir, name, group string, runs []Summary) {
	t.Helper()
	for i := range runs {
		runs[i].Group, runs[i].Run, runs[i].ChamberBytes = group, i+1, 12<<30
		rd := filepath.Join(dir, name, fmt.Sprintf("run-%d", i+1))
		if err := os.MkdirAll(rd, 0o755); err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		for s := 0; s < 60; s++ {
			json.NewEncoder(&b).Encode(Sample{T: float64(s), WS: int64(s) << 27, AgentsWS: int64(s) << 26, Pids: 10, CapHits: runs[i].HostOOM})
		}
		os.WriteFile(filepath.Join(rd, "series.jsonl"), b.Bytes(), 0o644)
	}
	data, _ := json.Marshal(runs)
	os.WriteFile(filepath.Join(dir, name, "summary.json"), data, 0o644)
}

func yes() *bool             { v := true; return &v }
func f64(v float64) *float64 { return &v }
func no() *bool              { v := false; return &v }

func TestJudge(t *testing.T) {
	dir := t.TempDir()
	writeGroup(t, dir, "A", []Summary{{OrphansAfter: 30, HostOOM: 400}, {OrphansAfter: 6, HostOOM: 0, Meltdown: true}})
	writeGroup(t, dir, "B", []Summary{{UtilMean: 0.30, WorkLost: 4, SafetyNet: 1, WarnedBeforeNet: yes()}, {UtilMean: 0.34, WorkLost: 6}})
	writeGroup(t, dir, "C", []Summary{{UtilMean: 0.50, WorkLost: 3}, {UtilMean: 0.52, WorkLost: 5, SafetyNet: 1, WarnedBeforeNet: yes()}})
	groups, err := LoadResults(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range Judge(groups) {
		got[v.ID] = v.String()
		if v.Evidence == "" {
			t.Errorf("%s has no evidence", v.ID)
		}
	}
	for _, id := range []string{"H1", "H2", "H3", "H4"} {
		if got[id] != "holds" {
			t.Errorf("%s: %s, want holds", id, got[id])
		}
	}

	// Each hypothesis is refuted by the data that contradicts it.
	refute := func(id, group string, change func(*Summary)) {
		t.Helper()
		g2, _ := LoadResults(dir)
		change(&find(g2, group).Runs[0])
		for _, v := range Judge(g2) {
			if v.ID == id && v.String() != "refuted" {
				t.Errorf("%s was not refuted: %s (%s)", id, v, v.Evidence)
			}
			if v.ID != id && v.String() != "holds" {
				t.Errorf("changing the data for %s also changed %s to %s", id, v.ID, v)
			}
		}
	}
	refute("H1", "B", func(s *Summary) { s.OrphansAfter = 1 })
	refute("H1", "A", func(s *Summary) { s.OrphansAfter = 0 })
	refute("H2", "C", func(s *Summary) { s.HostOOM = 1 })
	refute("H3", "C", func(s *Summary) { s.UtilMean = 0.36 }) // only 12 points above B
	refute("H3", "C", func(s *Summary) { s.WorkLost = 9 })
	refute("H4", "B", func(s *Summary) { s.SafetyNet = 2 })
	refute("H4", "B", func(s *Summary) { s.WarnedBeforeNet = no() })

	// With a group missing nothing is decided, and nothing is claimed.
	for _, v := range Judge(groups[:1]) {
		if v.String() != "undecided" {
			t.Errorf("%s decided from group A alone: %s", v.ID, v)
		}
	}
}

func TestWriteReport(t *testing.T) {
	in, out := t.TempDir(), t.TempDir()
	writeGroup(t, in, "A", []Summary{{OrphansAfter: 30, HostOOM: 400, Completion: 0, WorkLost: 32, UtilMean: 0.8, HostPeakWS: 12}})
	writeGroup(t, in, "B", []Summary{{Completion: 0.4, UtilMean: 0.3, Codes: map[string]int{"200": 30, "413": 2}}})
	writeGroup(t, in, "C", []Summary{{Completion: 0.6, UtilMean: 0.5}})
	groups, err := LoadResults(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteReport(out, groups); err != nil {
		t.Fatal(err)
	}
	md, _ := os.ReadFile(filepath.Join(out, "report.md"))
	for _, want := range []string{"| H1 |", "**holds**", "A: without subactl", "200×30 413×2", "memory.svg", "series.parquet"} {
		if !strings.Contains(string(md), want) {
			t.Errorf("report.md lacks %q", want)
		}
	}
	// The charts are well-formed XML with a line per run and a bar per
	// group and metric.
	for name, wantTag := range map[string]string{"memory.svg": "polyline", "metrics.svg": "rect"} {
		data, _ := os.ReadFile(filepath.Join(out, name))
		dec := xml.NewDecoder(bytes.NewReader(data))
		count := 0
		for {
			tok, err := dec.Token()
			if tok == nil {
				if err != nil && err.Error() != "EOF" {
					t.Fatalf("%s is not well-formed: %v", name, err)
				}
				break
			}
			if se, ok := tok.(xml.StartElement); ok && se.Name.Local == wantTag {
				count++
			}
		}
		if count < 3 {
			t.Errorf("%s has %d <%s> elements", name, count, wantTag)
		}
	}
	// The Parquet file: magic at both ends, and a footer whose declared
	// length fits. Its content was checked against pyarrow when the writer
	// was written; a reader is not part of this project.
	pq, _ := os.ReadFile(filepath.Join(out, "series.parquet"))
	if len(pq) < 12 || string(pq[:4]) != "PAR1" || string(pq[len(pq)-4:]) != "PAR1" {
		t.Fatal("series.parquet lacks the Parquet magic")
	}
	footer := int(binary.LittleEndian.Uint32(pq[len(pq)-8:]))
	// 3 groups x 60 rows; the fixed-width columns alone are 6 x 8 + 4 bytes a row.
	if footer <= 0 || footer > len(pq)-12 || len(pq)-footer < 180*52 {
		t.Fatalf("footer of %d bytes in a file of %d", footer, len(pq))
	}
}

func TestParquetRejectsRaggedColumns(t *testing.T) {
	err := WriteParquet(&bytes.Buffer{}, []Column{{Name: "a", Int64s: []int64{1, 2}}, {Name: "b", Doubles: []float64{1}}})
	if err == nil {
		t.Fatal("columns of different lengths were accepted")
	}
}

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// AC2.2: a results tree with every baseline renders every group, the
// ablation table and the B-relative-to-A4 rows, exactly as the golden file
// says. Run with -update after a deliberate change to the report.
func TestReportGolden(t *testing.T) {
	in, out := t.TempDir(), t.TempDir()
	two, three := 2, 3
	writeGroup(t, in, "A", []Summary{{OrphansAfter: 40, HostOOM: 400, Completion: 0.04, WorkLost: 30, UtilMean: 0.8, HostPeakWS: 12, MemCurrentAfter: f64(2.5)}})
	writeGroup(t, in, "A2", []Summary{{OrphansAfter: 18, HostOOM: 120000, Completion: 0.33, WorkLost: 4, UtilMean: 0.5, MemCurrentAfter: f64(2.0)}, {OrphansAfter: 0, HostOOM: 116000, Completion: 0.41, WorkLost: 4, UtilMean: 0.52}})
	writeGroup(t, in, "A3", []Summary{{HostOOM: 800, Completion: 0.26, WorkLost: 1, UtilMean: 0.13, MemCurrentAfter: f64(0.44)}})
	writeGroup(t, in, "A4", []Summary{{WorkersMean: f64(2.9), WorkersMax: &three, HostOOM: 10, Completion: 0.38, WorkLost: 2, UtilMean: 0.2, MemCurrentAfter: f64(0.05), AnonAfter: f64(0.01), ShmemAfter: f64(0.01), ShmFilesAfter: f64(0.02)}, {Completion: 0.40, WorkLost: 3, UtilMean: 0.22, SafetyNet: 0}})
	writeGroup(t, in, "A4b", []Summary{{WorkersMean: f64(1.9), WorkersMax: &two, Completion: 0.30, WorkLost: 2, UtilMean: 0.15, MemCurrentAfter: f64(0.04), AnonAfter: f64(0)}})
	writeGroup(t, in, "B", []Summary{{Completion: 0.41, UtilMean: 0.16, WorkLost: 16, SafetyNet: 1, MemCurrentAfter: f64(0.03), Codes: map[string]int{"200": 30, "413": 2}}})
	writeGroup(t, in, "C", []Summary{{Completion: 0.53, UtilMean: 0.2, WorkLost: 21}})
	writeGroup(t, in, "B-max", []Summary{{Completion: 0.55, UtilMean: 0.25, WorkLost: 14, MemCurrentAfter: f64(0.03), AnonAfter: f64(0), WorkersMean: f64(2.4), WorkersMax: &three}})
	writeGroup(t, in, "C-max", []Summary{{Completion: 0.62, UtilMean: 0.3, WorkLost: 20, WorkersMean: f64(2.8), WorkersMax: &three}})
	writeGroup(t, in, "B-victim", []Summary{{Completion: 0.6, UtilMean: 0.26, WorkLost: 5, WorkersMean: f64(2.5), WorkersMax: &three}})
	groups, err := LoadResults(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteReport(out, groups); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(out, "report.md"))
	for _, want := range []string{"A: without subactl", "A2: 4 at once", "A3: a cgroup per worker, no admission", "A4: a cgroup per worker, 3 at once",
		"A4b: a cgroup per worker, 2 at once", "B: static envelopes", "C: suggested envelopes", "B-max: static envelopes, the lead given the chamber", "C-max: suggested", "B-victim: B-max",
		"## B-max relative to A4: the same machine", "## C-max relative to A4: the same machine", "## Decomposition: B relative to A4b, the same budget, admission only",
		"## Decomposition: B-max relative to B, the cost", "## Decomposition: B-victim relative to B-max", "| workers at once, mean | 2.9 | 2.4 | -0.5 |", "| A4 | 1 | ", "2.9 / 3", "| packages done | 39% | 55% | +16% |",
		"## Hypotheses"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("report.md lacks %q", want)
		}
	}
	checkGolden(t, "report.md.golden", got)
}

// checkGolden compares a report with its golden file under testdata, or
// rewrites the file with -update.
func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	golden := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if string(got) != string(want) {
		t.Errorf("report.md differs from %s; run with -update if the change is meant\n--- got\n%s", golden, got)
	}
}

// A results tree without groups A, B and C (round 8: A4, B-max and C-max,
// variants of them, an external process) has no hypotheses table; it has
// the variants with their labels, the external process run by run, and
// the reserve curve.
func TestReportGoldenVariants(t *testing.T) {
	in, out := t.TempDir(), t.TempDir()
	two, three := 2, 3
	gb := func(pct int64) *int64 { v := int64(12<<30) * pct / 100; return &v }
	protected := func(killed bool, at float64) *External {
		if killed {
			return &External{Killed: true, Signal: "killed", EndedAt: at, OOMKill: 1}
		}
		return &External{EndedAt: at, OOMScoreAdj: -1000}
	}
	writeGroup(t, in, "A4", []Summary{
		{Completion: 0.67, HostOOM: 3, WorkersMean: f64(1.8), WorkersMax: &three, External: protected(false, 603), ChamberKills: &ChamberKills{Agents: 5}},
		{Completion: 0.65, HostOOM: 1, WorkersMean: f64(1.7), WorkersMax: &three, External: protected(true, 362), ChamberKills: &ChamberKills{External: 1}},
	})
	writeGroup(t, in, "B-max", []Summary{
		{Completion: 0.55, WorkersMean: f64(1.6), WorkersMax: &two, Reserve: gb(15), ShrunkRefuses: "top", External: protected(false, 604), ChamberKills: &ChamberKills{}, SafetyNet: 1},
		{Completion: 0.57, WorkersMean: f64(1.5), WorkersMax: &two, Reserve: gb(15), ShrunkRefuses: "top", External: protected(false, 603), ChamberKills: &ChamberKills{}},
	})
	writeGroupAs(t, in, "B-max-r4", "B-max", []Summary{{Completion: 0.66, WorkersMean: f64(2.4), WorkersMax: &three, Reserve: gb(4), ShrunkRefuses: "top", SafetyNet: 2}})
	writeGroupAs(t, in, "B-max-all", "B-max", []Summary{{Completion: 0.2, WorkersMean: f64(0.5), WorkersMax: &two, Reserve: gb(15), ShrunkRefuses: "all"}})
	writeGroup(t, in, "C-max", []Summary{{Completion: 0.67, WorkersMean: f64(1.8), WorkersMax: &three, Reserve: gb(15), ShrunkRefuses: "top"}})
	groups, err := LoadResults(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteReport(out, groups); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(out, "report.md"))
	for _, want := range []string{"B-max-r4: static envelopes, the lead given the chamber; reserve 4%, --shrunk-refuses top",
		"## What the reserve costs", "| B-max-r4 | 4% (0.48 GiB) | 1 | 66% [66%–66%] |", "## The external process, run by run",
		"| A4 | 2 | 65% | 1 | yes (killed) | 362s | 0 | 0 | 0 |", "## B-max with --shrunk-refuses top relative to all"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("report.md lacks %q", want)
		}
	}
	if strings.Contains(string(got), "Hypotheses") {
		t.Error("report.md has the hypotheses table without groups A, B and C")
	}
	checkGolden(t, "report-variants.md.golden", got)
}
