// Command bench runs the controlled experiments: a scenario, several
// times, each in a fresh blast chamber, with metrics collected per run.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zydo/subactl/api"
	"github.com/zydo/subactl/examples/mini-agent/bench"
	"github.com/zydo/subactl/examples/mini-agent/scenarios"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: bench run [flags] | bench report --in DIR --out DIR | bench extract TASK DIR | bench hog [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = run(os.Args[2:])
	case "extract":
		// Write a task's shell files to a directory, e.g. to run prepare.sh.
		if len(os.Args) != 4 {
			err = fmt.Errorf("usage: bench extract TASK DIR")
			break
		}
		err = (&scenarios.Scenario{Task: os.Args[2]}).Extract(os.Args[3])
	case "hog":
		err = hog(os.Args[2:])
	case "report":
		err = report(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q: want run or hog", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

func hog(args []string) error {
	fs := flag.NewFlagSet("hog", flag.ExitOnError)
	bytes := fs.Int64("bytes", 0, "bytes to hold")
	ramp := fs.Duration("ramp", 30*time.Second, "time to reach the full size")
	hold := fs.Duration("hold", 4*time.Minute, "time to hold it")
	oomScoreAdj := fs.Int("oom-score-adj", 0, "oom_score_adj to run with; -1000 for a process the kernel never kills")
	fs.Parse(args)
	bench.Hog(*bytes, *ramp, *hold, *oomScoreAdj)
	return nil
}

func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	group := fs.String("group", "A", "experiment group: A without subactl; A2 at most 4 workers at once, each killed with its process groups; A3 each agent in a cgroup of its own with B's fixed envelope, nested as leases are, and no admission; A4 both, A3's cgroups and at most 3 workers at once; A4b A4 with at most 2, B's budget; B-max and C-max B and C with the lead given subactld's effective capacity; B with static envelopes, C with suggested envelopes that grow, L with a planner that sizes its workers itself")
	brain := fs.String("brain", "scripted", "brain of the lead: scripted or real (the scenario's worker_brain decides the workers')")
	provider := fs.String("provider", "deepseek", "endpoint of a real brain; its key is read from the environment")
	reserveFlag := fs.String("reserve", "", "reserve line inside the chamber under subactl, a size (1800M) or a share of the chamber (8%) (default: 15%)")
	shrunkFlag := fs.String("shrunk-refuses", "", "subactld --shrunk-refuses: all or top (default: top for B-max and C-max, subactld's own default otherwise)")
	label := fs.String("label", "", "name of the group's results directory, for a variant of a group, e.g. B-max-r8 (default: the group)")
	scenarioPath := fs.String("scenario", "", "scenario file")
	runs := fs.Int("runs", 5, "how many runs")
	out := fs.String("out", "bench-out", "output directory")
	workDir := fs.String("workdir", ".", "working directory of the lead, e.g. the radix checkout")
	chamber := fs.String("chamber", "12G", "memory cap of the blast chamber")
	base := fs.String("cgroup", "/sys/fs/cgroup/subactl-bench", "parent cgroup of the chambers")
	userName := fs.String("user", os.Getenv("SUDO_USER"), "user the lead runs as; never root")
	miniAgent := fs.String("mini-agent", "", "mini-agent binary (default: next to this binary)")
	settle := fs.Duration("settle", 60*time.Second, "how long to observe after the lead ends")
	fs.Parse(args)

	mode, ok := map[string]string{"A": "without", "A2": "cap", "A3": "scope", "A4": "capscope", "A4b": "capscope",
		"B": "with", "C": "with", "L": "with", "B-max": "with", "C-max": "with"}[*group]
	if !ok {
		return fmt.Errorf("unknown group %q: want A, A2, A3, A4, A4b, B, C, L, B-max or C-max", *group)
	}
	// B-max and C-max are B and C with the lead given all that subactld
	// admits on the chamber, the best budget subactl allows on it.
	leadMax := *group == "B-max" || *group == "C-max"
	// A lead holding the whole capacity would have every child refused as
	// soon as external use grew by a byte (capacity_shrunk): those groups
	// run subactld with --shrunk-refuses top unless told otherwise.
	shrunkRefuses := *shrunkFlag
	if shrunkRefuses == "" && leadMax {
		shrunkRefuses = "top"
	}
	if shrunkRefuses != "" && shrunkRefuses != "all" && shrunkRefuses != "top" {
		return fmt.Errorf("--shrunk-refuses %q: want all or top", shrunkRefuses)
	}
	if *label == "" {
		*label = *group
	}
	// A4b is A4 held to B's budget: B's workers share the lead's 9GiB
	// envelope, two 3.5GiB workers at a time, where A4's three fill the
	// whole 12GiB chamber.
	slots := map[string]int{"A4b": 2}[*group]
	if *group == "L" && *brain != "real" {
		return fmt.Errorf("group L is a real planner: give --brain real")
	}
	sc, err := scenarios.Load(*scenarioPath)
	if err != nil {
		return err
	}
	bytes, err := api.ParseBytes(*chamber)
	if err != nil {
		return fmt.Errorf("--chamber: %w", err)
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("bench run must be root to create the chamber cgroup")
	}
	u, err := user.Lookup(*userName)
	if err != nil || u.Uid == "0" {
		return fmt.Errorf("--user %q: name a non-root user for the lead to run as", *userName)
	}
	// uids and gids are 32-bit unsigned; parse them as such.
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return fmt.Errorf("--user %q: uid %q: %w", *userName, u.Uid, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return fmt.Errorf("--user %q: gid %q: %w", *userName, u.Gid, err)
	}
	// They are kept as int (os.Chown takes int), which is 32 bits on some
	// systems; ids that large do not occur in practice.
	if uid > math.MaxInt32 || gid > math.MaxInt32 {
		return fmt.Errorf("--user %q: uid %d or gid %d is too large", *userName, uid, gid)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if *miniAgent == "" {
		*miniAgent = filepath.Join(filepath.Dir(self), "mini-agent")
	}
	abs := func(p string) string { a, _ := filepath.Abs(p); return a }
	reserve := bytes * 15 / 100
	if pct, ok := strings.CutSuffix(*reserveFlag, "%"); ok {
		p, err := strconv.ParseFloat(pct, 64)
		if err != nil || p < 0 || p >= 100 {
			return fmt.Errorf("--reserve %q: want a share from 0%% to 100%%", *reserveFlag)
		}
		reserve = int64(float64(bytes) * p / 100)
	} else if *reserveFlag != "" {
		if reserve, err = api.ParseBytes(*reserveFlag); err != nil {
			return fmt.Errorf("--reserve: %w", err)
		}
	}
	grp, err := user.LookupGroupId(u.Gid)
	if err != nil {
		return err
	}

	var all []*bench.Summary
	for i := 1; i <= *runs; i++ {
		outDir := filepath.Join(abs(*out), *label, fmt.Sprintf("run-%d", i))
		if err := os.RemoveAll(outDir); err != nil {
			return err
		}
		sum, err := bench.Run(bench.Options{
			Group: *group, RunIndex: i, ScenarioPath: abs(*scenarioPath), Scenario: sc, Mode: mode, Cap: slots, LeadMax: leadMax, ShrunkRefuses: shrunkRefuses,
			BinDir: filepath.Dir(self), Reserve: reserve, SocketGroup: grp.Name, Adaptive: *group == "C" || *group == "C-max",
			StateDir:  stateDir(abs(*out), *label, *group, i),
			MiniAgent: abs(*miniAgent), Self: self, OutDir: outDir, WorkDir: abs(*workDir),
			Brain: *brain, Provider: *provider,
			Base: *base, ChamberBytes: bytes, UID: int(uid), GID: int(gid), Home: u.HomeDir, Settle: *settle,
			Log: func(f string, a ...any) { fmt.Fprintf(os.Stderr, time.Now().Format("15:04:05 ")+f+"\n", a...) },
		})
		if err != nil {
			return fmt.Errorf("run %d: %w", i, err)
		}
		all = append(all, sum)
		line, _ := json.Marshal(sum)
		fmt.Println(string(line))
	}
	data, _ := json.MarshalIndent(all, "", "  ")
	return os.WriteFile(filepath.Join(abs(*out), *label, "summary.json"), data, 0o644)
}

// stateDir is where subactld keeps its audit log. Groups C and L keep one
// directory for all their runs: suggestions are meant to improve from run
// to run, whoever reads them. Group B starts every run without history.
func stateDir(out, label, group string, run int) string {
	if group == "C" || group == "L" {
		return filepath.Join(out, label, "state")
	}
	return filepath.Join(out, label, fmt.Sprintf("run-%d", run), "state")
}

// report turns the measurements of the groups into the report: verdicts
// on the hypotheses, tables, charts and the raw series as Parquet.
func report(args []string) error {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	in := fs.String("in", "", "directory holding the groups' results (A, B, C)")
	out := fs.String("out", "", "directory to write the report into (default: the input directory)")
	fs.Parse(args)
	if *in == "" {
		return fmt.Errorf("--in is required")
	}
	if *out == "" {
		*out = *in
	}
	groups, err := bench.LoadResults(*in)
	if err != nil {
		return err
	}
	verdicts, err := bench.WriteReport(*out, groups)
	if err != nil {
		return err
	}
	for _, v := range verdicts {
		fmt.Printf("%s %s: %s\n", v.ID, v, v.Evidence)
	}
	return nil
}
