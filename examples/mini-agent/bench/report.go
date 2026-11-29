package bench

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// GroupData is everything measured for one experiment group.
type GroupData struct {
	Name   string
	Runs   []Summary
	Series [][]Sample // one series per run, in run order
}

// knownGroups is the order of the groups in a report; variants of them,
// saved under a label of their own (bench run --label), follow.
var knownGroups = []string{"A", "A2", "A3", "A4", "A4b", "B", "C", "L", "B-max", "C-max", "B-victim"}

// LoadResults reads the groups found under dir: <dir>/<group>/summary.json
// and <dir>/<group>/run-N/series.jsonl.
func LoadResults(dir string) ([]GroupData, error) {
	var out []GroupData
	names := append([]string{}, knownGroups...)
	entries, _ := os.ReadDir(dir)
	var extra []string
	for _, e := range entries {
		if e.IsDir() && !contains(knownGroups, e.Name()) && fileExists(filepath.Join(dir, e.Name(), "summary.json")) {
			extra = append(extra, e.Name())
		}
	}
	sort.Strings(extra)
	for _, name := range append(names, extra...) {
		data, err := os.ReadFile(filepath.Join(dir, name, "summary.json"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		g := GroupData{Name: name}
		if err := json.Unmarshal(data, &g.Runs); err != nil {
			return nil, fmt.Errorf("%s/summary.json: %w", name, err)
		}
		for _, r := range g.Runs {
			// A run whose per-second series was lost still counts in the
			// tables and verdicts; it is only missing from the charts.
			series, err := readSeries(filepath.Join(dir, name, fmt.Sprintf("run-%d", r.Run), "series.jsonl"))
			if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			g.Series = append(g.Series, series)
		}
		out = append(out, g)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no group results under %s", dir)
	}
	return out, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readSeries(path string) ([]Sample, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Sample
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var s Sample
		if err := json.Unmarshal(sc.Bytes(), &s); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, s)
	}
	return out, sc.Err()
}

// Verdict is the outcome of one hypothesis.
type Verdict struct {
	ID       string
	Claim    string
	Holds    *bool // nil when the data to decide is missing
	Evidence string
}

func verdict(id, claim string, holds bool, evidence string) Verdict {
	return Verdict{ID: id, Claim: claim, Holds: &holds, Evidence: evidence}
}

func undecided(id, claim, why string) Verdict {
	return Verdict{ID: id, Claim: claim, Evidence: why}
}

func (v Verdict) String() string {
	switch {
	case v.Holds == nil:
		return "undecided"
	case *v.Holds:
		return "holds"
	}
	return "refuted"
}

func find(groups []GroupData, name string) *GroupData {
	for i := range groups {
		if groups[i].Name == name {
			return &groups[i]
		}
	}
	return nil
}

// mean is the mean over the runs that have the value; NaN when none has.
func mean(g *GroupData, f func(Summary) float64) float64 {
	var sum float64
	n := 0
	for _, r := range g.Runs {
		if v := f(r); !math.IsNaN(v) {
			sum += v
			n++
		}
	}
	if n == 0 {
		return math.NaN()
	}
	return sum / float64(n)
}

// workersCell is "mean / most" of the workers that ran at once, or a dash.
func workersCell(r Summary) string {
	if r.WorkersMean == nil || r.WorkersMax == nil {
		return "–"
	}
	return fmt.Sprintf("%.1f / %d", *r.WorkersMean, *r.WorkersMax)
}

// optInt is an optional count, NaN when the run did not make it.
func optInt(p *int) float64 {
	if p == nil {
		return math.NaN()
	}
	return float64(*p)
}

// opt is an optional measurement, NaN when the run did not make it.
func opt(p *float64) float64 {
	if p == nil {
		return math.NaN()
	}
	return *p
}

// gibCell formats GiB, or a dash for a value not measured.
func gibCell(v float64) string {
	if math.IsNaN(v) {
		return "–"
	}
	return fmt.Sprintf("%.2f GiB", v)
}

// each lists a per-run value for a group, e.g. "A: 30, 18, 6".
func each(g *GroupData, f func(Summary) string) string {
	vals := make([]string, len(g.Runs))
	for i, r := range g.Runs {
		vals[i] = f(r)
	}
	return g.Name + ": " + strings.Join(vals, ", ")
}

// Judge decides the design's four hypotheses from the data. A hypothesis
// that the data does not support is reported as refuted, not softened.
func Judge(groups []GroupData) []Verdict {
	a, b, c := find(groups, "A"), find(groups, "B"), find(groups, "C")
	const (
		h1 = "After the usage-limit kill, group A leaves processes behind in every run; groups B and C never do."
		h2 = "Group A hits the chamber's own memory cap, or melts down, in at least one run; groups B and C never do."
		h3 = "Group C's mean utilisation is at least 15 points above group B's, and it loses no more work."
		h4 = "Under external interference, B and C use the safety net at most once per run, and planners are warned before it acts."
	)
	if a == nil || b == nil || c == nil {
		why := "needs the results of groups A, B and C"
		return []Verdict{undecided("H1", h1, why), undecided("H2", h2, why), undecided("H3", h3, why), undecided("H4", h4, why)}
	}
	var out []Verdict

	orphans := func(r Summary) string { return fmt.Sprint(r.OrphansAfter) }
	ok := true
	for _, r := range a.Runs {
		ok = ok && r.OrphansAfter > 0
	}
	for _, g := range []*GroupData{b, c} {
		for _, r := range g.Runs {
			ok = ok && r.OrphansAfter == 0
		}
	}
	out = append(out, verdict("H1", h1, ok, "processes left after 60s, per run. "+each(a, orphans)+". "+each(b, orphans)+". "+each(c, orphans)+"."))

	hits := func(r Summary) string {
		if r.Meltdown {
			return "meltdown"
		}
		return fmt.Sprint(r.HostOOM)
	}
	aHit := false
	for _, r := range a.Runs {
		aHit = aHit || r.HostOOM > 0 || r.Meltdown
	}
	ok = aHit
	for _, g := range []*GroupData{b, c} {
		for _, r := range g.Runs {
			ok = ok && r.HostOOM == 0 && !r.Meltdown
		}
	}
	out = append(out, verdict("H2", h2, ok, "times the chamber's own cap was hit, per run. "+each(a, hits)+". "+each(b, hits)+". "+each(c, hits)+"."))

	util := func(r Summary) float64 { return r.UtilMean }
	lost := func(r Summary) float64 { return float64(r.WorkLost) }
	bu, cu, bl, cl := mean(b, util), mean(c, util), mean(b, lost), mean(c, lost)
	out = append(out, verdict("H3", h3, cu-bu >= 0.15 && cl <= bl, fmt.Sprintf(
		"mean utilisation B %.1f%%, C %.1f%% (difference %+.1f points, 15 needed); mean work lost B %.1f, C %.1f subtasks.",
		100*bu, 100*cu, 100*(cu-bu), bl, cl)))

	net := func(r Summary) string {
		s := fmt.Sprint(r.SafetyNet)
		if r.WarnedBeforeNet != nil && !*r.WarnedBeforeNet {
			s += " (not warned first)"
		}
		return s
	}
	ok = true
	for _, g := range []*GroupData{b, c} {
		for _, r := range g.Runs {
			ok = ok && r.SafetyNet <= 1 && (r.WarnedBeforeNet == nil || *r.WarnedBeforeNet)
		}
	}
	out = append(out, verdict("H4", h4, ok, "safety-net terminations per run. "+each(b, net)+". "+each(c, net)+"."))
	return out
}

// WriteSeriesParquet saves the raw one-second series of every run.
func WriteSeriesParquet(path string, groups []GroupData) error {
	cols := []Column{
		{Name: "group", Strings: []string{}}, {Name: "run", Int32s: []int32{}}, {Name: "t", Doubles: []float64{}},
		{Name: "ws", Int64s: []int64{}}, {Name: "agents_ws", Int64s: []int64{}}, {Name: "pids", Int64s: []int64{}},
		{Name: "oom_kills", Int64s: []int64{}}, {Name: "cap_hits", Int64s: []int64{}},
	}
	for _, g := range groups {
		for i, series := range g.Series {
			for _, s := range series {
				cols[0].Strings = append(cols[0].Strings, g.Name)
				cols[1].Int32s = append(cols[1].Int32s, int32(g.Runs[i].Run))
				cols[2].Doubles = append(cols[2].Doubles, s.T)
				cols[3].Int64s = append(cols[3].Int64s, s.WS)
				cols[4].Int64s = append(cols[4].Int64s, s.AgentsWS)
				cols[5].Int64s = append(cols[5].Int64s, s.Pids)
				cols[6].Int64s = append(cols[6].Int64s, s.OOMKills)
				cols[7].Int64s = append(cols[7].Int64s, s.CapHits)
			}
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return WriteParquet(f, cols)
}

// Colours per group, readable on white and distinct without relying on
// red against green.
var groupColour = map[string]string{"A": "#c0392b", "A2": "#d68910", "A3": "#7f8c8d", "A4": "#5d6d7e", "A4b": "#95a5a6", "B-max": "#1f4e8c", "C-max": "#136b45", "B-victim": "#5dade2", "B": "#2c6fbb", "C": "#1b8a5a", "L": "#8e44ad"}

// colour is a group's colour; a variant takes its group's.
func colour(g *GroupData) string {
	if c, ok := groupColour[g.Name]; ok {
		return c
	}
	if len(g.Runs) > 0 {
		if c, ok := groupColour[g.Runs[0].Group]; ok {
			return c
		}
	}
	return "#555555"
}

// label is a group's label; a variant's says what differs: the reserve
// line, or what a shrunk capacity refused.
func label(g *GroupData) string {
	if l, ok := groupLabel[g.Name]; ok {
		return l
	}
	if len(g.Runs) == 0 {
		return g.Name
	}
	r := g.Runs[0]
	base := strings.TrimPrefix(groupLabel[r.Group], r.Group+": ")
	var what []string
	if r.Reserve != nil && r.ChamberBytes > 0 {
		what = append(what, "reserve "+reserveShare(r))
	}
	if r.ShrunkRefuses != "" {
		what = append(what, "--shrunk-refuses "+r.ShrunkRefuses)
	}
	if base == "" {
		return g.Name + ": " + strings.Join(what, ", ")
	}
	return g.Name + ": " + base + "; " + strings.Join(what, ", ")
}

// reserveShare is the reserve line as a share of the chamber, e.g. "8%".
func reserveShare(r Summary) string {
	return trim(100*float64(*r.Reserve)/float64(r.ChamberBytes)) + "%"
}

var groupLabel = map[string]string{
	"A":        "A: without subactl",
	"A2":       "A2: 4 at once, process-group kill",
	"A3":       "A3: a cgroup per worker, no admission",
	"A4":       "A4: a cgroup per worker, 3 at once",
	"A4b":      "A4b: a cgroup per worker, 2 at once (B's budget)",
	"B-max":    "B-max: static envelopes, the lead given the chamber",
	"C-max":    "C-max: suggested envelopes, the lead given the chamber",
	"B-victim": "B-victim: B-max, only the victim ends at a limit",
	"B":        "B: static envelopes",
	"C":        "C: suggested envelopes that grow",
	"L":        "L: a model as planner",
}

// MemoryChart draws the chamber's working set over time, one line per
// run, one colour per group, with the chamber's cap as a dashed line.
func MemoryChart(groups []GroupData) string {
	const w, left, right, bottom = 900.0, 60.0, 20.0, 50.0
	rows := float64((len(groups) + 2) / 3)
	top := 40 + 14*(rows-1)
	h := 380 + top
	var maxT, capGiB float64
	for _, g := range groups {
		for i, series := range g.Series {
			capGiB = max(capGiB, float64(g.Runs[i].ChamberBytes)/gib)
			for _, s := range series {
				maxT = max(maxT, s.T)
			}
		}
	}
	if maxT == 0 || capGiB == 0 {
		return ""
	}
	maxY := capGiB * 1.08
	x := func(t float64) float64 { return left + (w-left-right)*t/maxT }
	y := func(v float64) float64 { return top + (h-top-bottom)*(1-v/maxY) }
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %.0f %.0f" font-family="sans-serif" font-size="12">`+"\n", w, h)
	fmt.Fprintf(&b, `<rect width="%.0f" height="%.0f" fill="white"/>`+"\n", w, h)
	fmt.Fprintf(&b, `<text x="%.0f" y="20" font-size="14" font-weight="bold">Working set of the blast chamber over time</text>`+"\n", left)
	// Axes and grid.
	for v := 0.0; v <= capGiB; v += max(1, float64(int(capGiB/6))) {
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#e5e5e5"/><text x="%.1f" y="%.1f" text-anchor="end">%.0f</text>`+"\n",
			left, y(v), w-right, y(v), left-6, y(v)+4, v)
	}
	for m := 0.0; m*60 <= maxT; m += max(1, float64(int(maxT/60/8))) {
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#e5e5e5"/><text x="%.1f" y="%.1f" text-anchor="middle">%.0f</text>`+"\n",
			x(m*60), top, x(m*60), h-bottom, x(m*60), h-bottom+16, m)
	}
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle">minutes since the lead started</text>`+"\n", left+(w-left-right)/2, h-12)
	fmt.Fprintf(&b, `<text transform="translate(16 %.1f) rotate(-90)" text-anchor="middle">GiB (working set)</text>`+"\n", top+(h-top-bottom)/2)
	fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#444" stroke-dasharray="6 4"/><text x="%.1f" y="%.1f" text-anchor="end" fill="#444">chamber cap %.0f GiB</text>`+"\n",
		left, y(capGiB), w-right, y(capGiB), w-right-4, y(capGiB)-5, capGiB)
	for i := range groups {
		g := &groups[i]
		for _, series := range g.Series {
			var pts []string
			// Every fifth second is plenty for a chart this size.
			for i := 0; i < len(series); i += 5 {
				pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(series[i].T), y(float64(series[i].WS)/gib)))
			}
			fmt.Fprintf(&b, `<polyline fill="none" stroke="%s" stroke-width="1.2" stroke-opacity="0.75" points="%s"/>`+"\n", colour(g), strings.Join(pts, " "))
		}
	}
	// Three to a row of the legend; more rows push the chart down.
	for i := range groups {
		g := &groups[i]
		lx, ly := left+10+float64(i%3)*280, 32+14*float64(i/3)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="3"/><text x="%.1f" y="%.1f">%s</text>`+"\n", lx, ly, lx+24, ly, colour(g), lx+30, ly+4, label(g))
	}
	b.WriteString("</svg>\n")
	return b.String()
}

type metric struct {
	title string
	value func(Summary) float64
	unit  string
}

var chartMetrics = []metric{
	{"Processes left after 60s", func(s Summary) float64 { return float64(s.OrphansAfter) }, ""},
	{"Hits of the chamber cap", func(s Summary) float64 { return float64(s.HostOOM) }, ""},
	{"Packages completed", func(s Summary) float64 { return 100 * s.Completion }, "%"},
	{"Subtasks lost and redone", func(s Summary) float64 { return float64(s.WorkLost) }, ""},
	{"Mean utilisation", func(s Summary) float64 { return 100 * s.UtilMean }, "%"},
}

// MetricsChart draws one small panel per metric: a bar per group for the
// mean, with a tick for each run so the spread is visible.
func MetricsChart(groups []GroupData) string {
	const panelW, h, top, bottom = 180.0, 300.0, 60.0, 40.0
	w := panelW * float64(len(chartMetrics))
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %.0f %.0f" font-family="sans-serif" font-size="12">`+"\n", w, h)
	fmt.Fprintf(&b, `<rect width="%.0f" height="%.0f" fill="white"/>`+"\n", w, h)
	for i, m := range chartMetrics {
		x0 := panelW * float64(i)
		var top1 float64
		for _, g := range groups {
			for _, r := range g.Runs {
				top1 = max(top1, m.value(r))
			}
		}
		if top1 == 0 {
			top1 = 1
		}
		y := func(v float64) float64 { return top + (h-top-bottom)*(1-v/top1) }
		fmt.Fprintf(&b, `<text x="%.1f" y="22" text-anchor="middle" font-weight="bold">%s</text>`+"\n", x0+panelW/2, m.title)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#999"/>`+"\n", x0+20, h-bottom, x0+panelW-10, h-bottom)
		barW := (panelW - 50) / float64(len(groups))
		for j := range groups {
			g := &groups[j]
			bx := x0 + 25 + float64(j)*barW
			avg := mean(g, m.value)
			fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s" fill-opacity="0.8"/>`+"\n",
				bx+4, y(avg), barW-8, h-bottom-y(avg), colour(g))
			for _, r := range g.Runs {
				fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#222" stroke-width="1"/>`+"\n",
					bx+barW/2-6, y(m.value(r)), bx+barW/2+6, y(m.value(r)))
			}
			fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle">%s</text>`+"\n", bx+barW/2, h-bottom+16, g.Name)
			fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" fill="#222">%s%s</text>`+"\n", bx+barW/2, y(avg)-5, trim(avg), m.unit)
		}
	}
	b.WriteString("</svg>\n")
	return b.String()
}

func trim(v float64) string {
	s := fmt.Sprintf("%.1f", v)
	return strings.TrimSuffix(s, ".0")
}

// Markdown renders the report: the verdicts first, then the numbers they
// rest on.
func Markdown(groups []GroupData, verdicts []Verdict) string {
	var b strings.Builder
	b.WriteString("# Controlled experiment: results\n\n")
	b.WriteString("Generated by `bench report` from the measurements in this directory. Nothing here is written by hand.\n\n")
	// The hypotheses are about groups A, B and C together; without all
	// three there is nothing to judge, and the table is left out.
	if find(groups, "A") != nil && find(groups, "B") != nil && find(groups, "C") != nil {
		b.WriteString("## Hypotheses\n\n| | hypothesis | verdict | evidence |\n| --- | --- | --- | --- |\n")
		for _, v := range verdicts {
			fmt.Fprintf(&b, "| %s | %s | **%s** | %s |\n", v.ID, v.Claim, v, v.Evidence)
		}
		b.WriteString("\n")
	}
	b.WriteString("![Working set over time](memory.svg)\n\n![Metrics by group](metrics.svg)\n\n")
	b.WriteString("## Means by group\n\n| group | runs | peak working set | cap hits | processes left | memory they held | completion | work lost | utilisation | safety net | makespan |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for i := range groups {
		g := &groups[i]
		fmt.Fprintf(&b, "| %s | %d | %.1f GiB | %.1f | %.1f | %.2f GiB | %.0f%% | %.1f | %.1f%% | %.1f | %.1f min |\n",
			label(g), len(g.Runs),
			mean(g, func(s Summary) float64 { return s.HostPeakWS }),
			mean(g, func(s Summary) float64 { return float64(s.HostOOM) }),
			mean(g, func(s Summary) float64 { return float64(s.OrphansAfter) }),
			mean(g, func(s Summary) float64 { return s.LeakedWSAfter }),
			100*mean(g, func(s Summary) float64 { return s.Completion }),
			mean(g, func(s Summary) float64 { return float64(s.WorkLost) }),
			100*mean(g, func(s Summary) float64 { return s.UtilMean }),
			mean(g, func(s Summary) float64 { return float64(s.SafetyNet) }),
			mean(g, func(s Summary) float64 { return s.Makespan }))
	}
	b.WriteString(ablation(groups))
	b.WriteString(externalTable(groups))
	b.WriteString(reserveSweep(groups))
	// The headline pairs first; "B relative to A4" only when there is no
	// B-max to compare instead.
	for _, c := range comparisons {
		if c.other == "B" && c.base == "A4" && find(groups, "B-max") != nil {
			continue
		}
		b.WriteString(versus(groups, c.base, c.other, c.title))
	}
	b.WriteString("\n## Every run\n\n| group | run | peak working set | cap hits | OOM kills | meltdown | processes left | memory they held | memory left in the cgroup | of it anonymous | of it shared | shm files left | completion | work lost | utilisation | workers at once (mean / most) | safety net | termination codes | external process killed | killed at | agent processes killed by the chamber's cap |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, g := range groups {
		for _, r := range g.Runs {
			var codes []string
			for code, n := range r.Codes {
				codes = append(codes, fmt.Sprintf("%s×%d", code, n))
			}
			sort.Strings(codes)
			killed, at := externalCells(r)
			fmt.Fprintf(&b, "| %s | %d | %.1f GiB | %d | %d | %v | %d | %.2f GiB | %s | %s | %s | %s | %.0f%% (of %d) | %d | %.1f%% | %s | %d | %s | %s | %s | %s |\n",
				g.Name, r.Run, r.HostPeakWS, r.HostOOM, r.OOMKills, r.Meltdown, r.OrphansAfter, r.LeakedWSAfter,
				gibCell(opt(r.MemCurrentAfter)), gibCell(opt(r.AnonAfter)), gibCell(opt(r.ShmemAfter)), gibCell(opt(r.ShmFilesAfter)),
				100*r.Completion, r.Packages, r.WorkLost, 100*r.UtilMean, workersCell(r), r.SafetyNet, strings.Join(codes, " "),
				killed, at, agentKillsCell(r))
		}
	}
	b.WriteString("\nThe one-second series of every run is in `series.parquet` (columns: group, run, t, ws, agents_ws, pids, oom_kills, cap_hits; memory is working set in bytes).\n")
	return b.String()
}

// WriteReport writes report.md, the two charts and the Parquet series
// into dir.
func WriteReport(dir string, groups []GroupData) ([]Verdict, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	verdicts := Judge(groups)
	files := map[string]string{
		"report.md":   Markdown(groups, verdicts),
		"memory.svg":  MemoryChart(groups),
		"metrics.svg": MetricsChart(groups),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			return nil, err
		}
	}
	return verdicts, WriteSeriesParquet(filepath.Join(dir, "series.parquet"), groups)
}

// externalCells says whether the external process was killed, and when:
// "no" when it ran its course, "–" in a run with none, or one made
// before its fate was recorded.
func externalCells(r Summary) (killed, at string) {
	e := r.External
	switch {
	case e == nil:
		return "–", "–"
	case e.Killed:
		return "yes (" + e.Signal + ")", fmt.Sprintf("%.0fs", e.EndedAt)
	case e.ByBench:
		return "no (ended with the run)", "–"
	}
	return "no", "–"
}

// agentKillsCell is how many agent processes the chamber's own cap
// killed, from the kernel's log; "–" where it was not read.
func agentKillsCell(r Summary) string {
	if r.ChamberKills == nil {
		return "–"
	}
	return fmt.Sprint(r.ChamberKills.Agents)
}

// externalTable lists, for the groups whose runs had an external process,
// per run what the brief asks of an interference scenario: completion,
// hits of the chamber's cap, whether the external process was killed and
// when, the agent processes the cap killed, and safety-net kills.
func externalTable(groups []GroupData) string {
	var s strings.Builder
	for i := range groups {
		g := &groups[i]
		for _, r := range g.Runs {
			if r.External == nil {
				continue
			}
			if s.Len() == 0 {
				s.WriteString("\n## The external process, run by run\n\n")
				s.WriteString("The external process stands for the user's IDE or browser. Its oom_score_adj is given with it. Agent processes killed by the chamber's cap are counted from the kernel's log of OOM kills.\n\n")
				s.WriteString("| group | run | completion | chamber cap hits | external process killed | killed at | its oom_score_adj | agent processes killed by the chamber's cap | safety-net kills |\n| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
			}
			killed, at := externalCells(r)
			fmt.Fprintf(&s, "| %s | %d | %.0f%% | %d | %s | %s | %d | %s | %d |\n", g.Name, r.Run, 100*r.Completion, r.HostOOM, killed, at, r.External.OOMScoreAdj, agentKillsCell(r), r.SafetyNet)
		}
	}
	return s.String()
}

// reserveSweep is the curve of a group run at several reserve lines: per
// reserve, completion, workers at once, safety-net kills and hits of the
// chamber's cap, the mean and the range over the runs. It is left out
// unless some group was run at two reserves or more.
func reserveSweep(groups []GroupData) string {
	type point struct {
		reserve float64 // share of the chamber, %
		g       *GroupData
	}
	byBase := map[string][]point{}
	var bases []string
	for i := range groups {
		g := &groups[i]
		if len(g.Runs) == 0 || g.Runs[0].Reserve == nil || g.Runs[0].ChamberBytes == 0 {
			continue
		}
		r := g.Runs[0]
		base := r.Group + " " + r.ShrunkRefuses
		if _, ok := byBase[base]; !ok {
			bases = append(bases, base)
		}
		byBase[base] = append(byBase[base], point{100 * float64(*r.Reserve) / float64(r.ChamberBytes), g})
	}
	var s strings.Builder
	for _, base := range bases {
		pts := byBase[base]
		if len(pts) < 2 {
			continue
		}
		sort.Slice(pts, func(i, j int) bool { return pts[i].reserve > pts[j].reserve })
		if s.Len() == 0 {
			s.WriteString("\n## What the reserve costs\n\nThe same group at several reserve lines (subactld --reserve, as a share of the chamber). Mean, and the range over the runs in brackets.\n\n")
			s.WriteString("| group | reserve | runs | completion | workers at once, mean | workers at once, most | safety-net kills | chamber cap hits |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n")
		}
		for _, p := range pts {
			g := p.g
			fmt.Fprintf(&s, "| %s | %s%% (%.2f GiB) | %d | %s | %s | %s | %s | %s |\n", g.Name, trim(p.reserve), float64(*g.Runs[0].Reserve)/gib, len(g.Runs),
				rangeCell(g, func(r Summary) float64 { return 100 * r.Completion }, "%.0f%%"),
				rangeCell(g, func(r Summary) float64 { return opt(r.WorkersMean) }, "%.1f"),
				rangeCell(g, func(r Summary) float64 { return optInt(r.WorkersMax) }, "%.0f"),
				rangeCell(g, func(r Summary) float64 { return float64(r.SafetyNet) }, "%.1f"),
				rangeCell(g, func(r Summary) float64 { return float64(r.HostOOM) }, "%.1f"))
		}
	}
	return s.String()
}

// rangeCell is the mean over the runs with the range in brackets, or a
// dash when no run has the value.
func rangeCell(g *GroupData, f func(Summary) float64, format string) string {
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, r := range g.Runs {
		if v := f(r); !math.IsNaN(v) {
			lo, hi = math.Min(lo, v), math.Max(hi, v)
		}
	}
	if math.IsInf(lo, 1) {
		return "–"
	}
	return fmt.Sprintf(format+" ["+format+"–"+format+"]", mean(g, f), lo, hi)
}

// ablation sets group B beside the baselines that have part of what it
// has: A2 a cap on how many run at once and process-group kills, A3 a
// cgroup per worker with the same fixed envelopes but no admission, A4
// A3's cgroups with a fixed cap on how many run at once. It
// shows the range over the runs as well as the mean: with five runs a
// group, the ranges, not a test, say whether a difference is there.
func ablation(groups []GroupData) string {
	b := find(groups, "B")
	if b == nil || (find(groups, "A2") == nil && find(groups, "A3") == nil && find(groups, "A4") == nil && find(groups, "A4b") == nil) {
		return ""
	}
	var s strings.Builder
	s.WriteString("\n## Ablation: what subactl adds over simpler isolation\n\n")
	s.WriteString("Mean, and the range over the runs in brackets. Subtasks lost are not directly comparable between A3 or A4 and B or C: at a worker's limit A3 and A4 lose one `_self` leaf, the kernel's victim, which may be a fixer's, and the worker goes on; B and C end the lease whose limit was hit with its subtree (413, its children 502).\n\n| group | completion | cap hits | processes left | memory left in the cgroup | of it anonymous | subtasks lost |\n| --- | --- | --- | --- | --- | --- | --- |\n")
	cell := rangeCell
	for _, name := range []string{"A", "A2", "A3", "A4", "A4b", "B", "C", "B-max", "C-max", "B-victim"} {
		g := find(groups, name)
		if g == nil || len(g.Runs) == 0 {
			continue
		}
		fmt.Fprintf(&s, "| %s | %s | %s | %s | %s | %s | %s |\n", label(g),
			cell(g, func(r Summary) float64 { return 100 * r.Completion }, "%.0f%%"),
			cell(g, func(r Summary) float64 { return float64(r.HostOOM) }, "%.0f"),
			cell(g, func(r Summary) float64 { return float64(r.OrphansAfter) }, "%.0f"),
			cell(g, func(r Summary) float64 { return opt(r.MemCurrentAfter) }, "%.2f GiB"),
			cell(g, func(r Summary) float64 { return opt(r.AnonAfter) }, "%.2f GiB"),
			cell(g, func(r Summary) float64 { return float64(r.WorkLost) }, "%.0f"))
	}
	return s.String()
}

// comparisons are the pairs the report sets side by side, each with what
// it measures. A4 against B-max and C-max is the headline: one machine,
// a static cap or subactl at the best budget it allows there. The others
// take the difference apart.
var comparisons = []struct{ base, other, title string }{
	{"A4", "B-max", "B-max relative to A4: the same machine"},
	{"A4", "C-max", "C-max relative to A4: the same machine"},
	{"A4b", "B", "Decomposition: B relative to A4b, the same budget, admission only"},
	{"B", "B-max", "Decomposition: B-max relative to B, the cost of the scenario's 9GiB lead"},
	{"B-max", "B-victim", "Decomposition: B-victim relative to B-max, only the victim ends at a limit"},
	{"B-max-all", "B-max", "B-max with --shrunk-refuses top relative to all"},
	{"A4", "B", "B relative to A4"},
}

// versus compares two groups. Means over the runs.
func versus(groups []GroupData, baseName, otherName, title string) string {
	b, a4 := find(groups, otherName), find(groups, baseName)
	if b == nil || a4 == nil || len(b.Runs) == 0 || len(a4.Runs) == 0 {
		return ""
	}
	name := baseName
	rows := []struct {
		name, format string
		f            func(Summary) float64
	}{
		{"packages done", "%.0f%%", func(r Summary) float64 { return 100 * r.Completion }},
		{"chamber cap hits", "%.0f", func(r Summary) float64 { return float64(r.HostOOM) }},
		{"processes left", "%.1f", func(r Summary) float64 { return float64(r.OrphansAfter) }},
		{"memory left in the cgroup", "%.2f GiB", func(r Summary) float64 { return opt(r.MemCurrentAfter) }},
		{"of it anonymous", "%.2f GiB", func(r Summary) float64 { return opt(r.AnonAfter) }},
		{"of it shared memory", "%.2f GiB", func(r Summary) float64 { return opt(r.ShmemAfter) }},
		{"files left in /dev/shm and /tmp", "%.2f GiB", func(r Summary) float64 { return opt(r.ShmFilesAfter) }},
		{"safety-net kills", "%.1f", func(r Summary) float64 { return float64(r.SafetyNet) }},
		{"workers at once, mean", "%.1f", func(r Summary) float64 { return opt(r.WorkersMean) }},
		{"workers at once, most", "%.0f", func(r Summary) float64 { return optInt(r.WorkersMax) }},
	}
	var s strings.Builder
	fmt.Fprintf(&s, "\n## %s\n\n", title)
	fmt.Fprintf(&s, "Means over %d runs of %s and %d of %s.\n\n| | %s | %s | %s − %s |\n| --- | --- | --- | --- |\n", len(a4.Runs), name, len(b.Runs), otherName, name, otherName, otherName, name)
	for _, r := range rows {
		x, y := mean(a4, r.f), mean(b, r.f)
		f := func(format string, v float64) string {
			if math.IsNaN(v) {
				return "–"
			}
			return fmt.Sprintf(format, v)
		}
		fmt.Fprintf(&s, "| %s | %s | %s | %s |\n", r.name, f(r.format, x), f(r.format, y), f(strings.Replace(r.format, "%", "%+", 1), y-x))
	}
	return s.String()
}
