package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
)

// clip-graph builds the navigable graph smart search walks, out of the int8
// vectors `stainich clip-index` already wrote. It is a separate command for the
// same reason that one is: the build holds every vector in memory (about 113 MB
// for a 220k library) and runs for minutes, which the service cannot do under
// its cgroup cap.
//
// The bucket index is left exactly as it is. smart search prefers the graph for
// an owner that has one and falls back to the buckets otherwise, so a graph that
// is missing, stale or broken costs recall, never availability.
func runClipGraph(args []string) error {
	fs := flag.NewFlagSet("clip-graph", flag.ExitOnError)
	configPath := fs.String("config", "/etc/stainich/config.yml", "path to config.yml")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	m := fs.Int("m", 0, "out-degree per node (default: 8)")
	efConstruction := fs.Int("ef-construction", 0, "candidates considered per insert (default: 48)")
	quiet := fs.Bool("quiet", false, "only print the summary")
	fs.Parse(args)

	cfg, _, err := loadConfig(*configPath, *secretsPath)
	if err != nil {
		return err
	}
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	owners, err := st.ClipGraphOwners()
	if err != nil {
		return err
	}
	if len(owners) == 0 {
		return fmt.Errorf("clip-graph: no clip_index rows to graph")
	}
	progress := func(format string, a ...any) { log.Printf(format, a...) }
	if *quiet {
		progress = func(string, ...any) {}
	}
	for _, owner := range owners {
		state, err := st.BuildClipGraph(owner, *m, *efConstruction, progress)
		if err != nil {
			// A failed build must not leave a graph that disagrees with the
			// vectors: drop it so the next search uses the bucket index.
			if dropErr := st.DropClipGraph(owner); dropErr != nil {
				log.Printf("clip-graph: dropping partial graph: %v", dropErr)
			}
			return err
		}
		fmt.Printf("clip graph: %d nodes, m=%d, entry=%d, built %s (peak RSS %s)\n",
			state.Nodes, state.M, state.Entry,
			state.BuiltAt.Format("2006-01-02 15:04:05"), peakRSS())
	}
	return nil
}

// peakRSS reports the process's high-water mark, because the build's whole
// constraint is that it fits: it holds one 512-byte vector per node in memory.
func peakRSS() string {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "unknown"
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "VmHWM:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			break
		}
		kb, err := strconv.Atoi(fields[1])
		if err != nil {
			break
		}
		return fmt.Sprintf("%.0f MB", float64(kb)/1024)
	}
	return "unknown"
}
