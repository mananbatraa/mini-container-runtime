package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/cgroups"
	"github.com/mananbatraa/mini-container-runtime/internal/container"
	"github.com/mananbatraa/mini-container-runtime/internal/digest"
	"github.com/mananbatraa/mini-container-runtime/internal/image"
)

// StatsRow is one container's line in `mcr stats`.
type StatsRow struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// CPUPercent is the share of one CPU used over the sample window, so a
	// container busy on two CPUs shows 200 (like docker stats).
	CPUPercent    float64 `json:"cpuPercent"`
	MemoryCurrent int64   `json:"memoryCurrent"`
	MemoryMax     int64   `json:"memoryMax"` // -1 = unlimited
	MemoryPercent float64 `json:"memoryPercent,omitempty"`
	PidsCurrent   int64   `json:"pidsCurrent"`
	PidsMax       int64   `json:"pidsMax"` // -1 = unlimited
	OOMKills      int64   `json:"oomKills"`
	CPUThrottled  int64   `json:"cpuThrottledUsec"`
}

// ComputeStats turns two cgroup snapshots taken window apart into a row.
// A counter that went backwards (the cgroup was recreated) counts as 0.
func ComputeStats(before, after cgroups.Stats, window time.Duration) StatsRow {
	r := StatsRow{
		MemoryCurrent: after.MemoryCurrent,
		MemoryMax:     after.MemoryMax,
		PidsCurrent:   after.PidsCurrent,
		PidsMax:       after.PidsMax,
		OOMKills:      after.OOMKills,
		CPUThrottled:  after.CPUThrottled,
	}
	if delta := after.CPUUsageUsec - before.CPUUsageUsec; delta > 0 && window > 0 {
		r.CPUPercent = float64(delta) / float64(window.Microseconds()) * 100
	}
	if after.MemoryMax > 0 {
		r.MemoryPercent = float64(after.MemoryCurrent) / float64(after.MemoryMax) * 100
	}
	return r
}

func memLimit(v int64) string {
	if v < 0 {
		return "unlimited"
	}
	return image.HumanBytes(v)
}

// formatStats prints rows as the `mcr stats` table.
func formatStats(w *tabwriter.Writer, rows []StatsRow) error {
	_, _ = fmt.Fprintln(w, "CONTAINER ID\tNAME\tCPU %\tMEM USAGE / LIMIT\tMEM %\tPIDS\tOOM KILLS")
	for _, r := range rows {
		// A limit of 0 means the controller isn't enabled for the cgroup
		// (e.g. held by cgroup v1), so its usage is unknown, not zero.
		usage, memPct, pids := "-", "-", "-"
		if r.MemoryMax != 0 {
			usage = image.HumanBytes(r.MemoryCurrent) + " / " + memLimit(r.MemoryMax)
		}
		if r.MemoryPercent > 0 {
			memPct = fmt.Sprintf("%.2f%%", r.MemoryPercent)
		}
		if r.PidsMax != 0 {
			pids = fmt.Sprint(r.PidsCurrent)
			if r.PidsMax > 0 {
				pids += " / " + fmt.Sprint(r.PidsMax)
			}
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%.2f%%\t%s\t%s\t%s\t%d\n",
			r.ID, r.Name, r.CPUPercent, usage, memPct, pids, r.OOMKills)
	}
	return w.Flush()
}

func (a *app) stats(args []string) error {
	fs := a.flagSet("stats", "[--interval DURATION] [--json] [CONTAINER...]")
	interval := fs.Duration("interval", 500*time.Millisecond, "CPU sample window")
	asJSON := fs.Bool("json", false, "print a JSON array instead of a table")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if *interval <= 0 || *interval > time.Minute {
		return usageError{fmt.Errorf("--interval must be in (0, 1m], got %s", *interval)}
	}
	rt, err := a.runtime()
	if err != nil {
		return err
	}
	if rt.Cgroups == nil {
		return errors.New("no cgroup2 hierarchy found (set MCR_CGROUP_ROOT)")
	}
	var list []*container.Container
	if fs.NArg() == 0 {
		all, err := rt.Containers.List()
		if err != nil {
			return err
		}
		for _, c := range all {
			if container.Alive(c) {
				list = append(list, c)
			}
		}
	} else {
		for _, name := range fs.Args() {
			c, err := rt.Containers.Find(name)
			if err != nil {
				return err
			}
			if !container.Alive(c) {
				return fmt.Errorf("container %s is not running", c.Name)
			}
			list = append(list, c)
		}
	}

	// One window for every container: sample all, sleep once, sample all.
	before := make([]cgroups.Stats, len(list))
	ok := make([]bool, len(list))
	for i, c := range list {
		s, err := rt.Cgroups.Load(c.ID).Stats()
		before[i], ok[i] = s, err == nil
	}
	start := time.Now()
	if len(list) > 0 {
		time.Sleep(*interval)
	}
	window := time.Since(start)
	rows := make([]StatsRow, 0, len(list))
	for i, c := range list {
		after, err := rt.Cgroups.Load(c.ID).Stats()
		if err != nil || !ok[i] {
			continue // exited during the sample
		}
		r := ComputeStats(before[i], after, window)
		r.ID, r.Name = c.ShortID(), c.Name
		rows = append(rows, r)
	}
	if *asJSON {
		enc := json.NewEncoder(a.env.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	return formatStats(tabwriter.NewWriter(a.env.Stdout, 0, 4, 3, ' ', 0), rows)
}

// UnusedImages returns the images no container was created from.
func UnusedImages(imgs []*image.Image, containers []*container.Container) []*image.Image {
	used := map[digest.Digest]bool{}
	for _, c := range containers {
		used[c.ImageID] = true
	}
	var out []*image.Image
	for _, img := range imgs {
		if !used[img.ID] {
			out = append(out, img)
		}
	}
	return out
}

func (a *app) prune(args []string) error {
	fs := a.flagSet("prune", "[-a]")
	images := fs.Bool("a", false, "also remove images no container uses")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if fs.NArg() != 0 {
		return usageError{errors.New("prune takes no arguments")}
	}
	rt, err := a.runtime()
	if err != nil {
		return err
	}
	all, err := rt.Containers.List()
	if err != nil {
		return err
	}
	var failed []string
	removed := 0
	for _, c := range all {
		// Only stopped ones: a created container may be starting right now.
		if container.DisplayStatus(c) != container.Stopped {
			continue
		}
		if err := rt.Remove(c, false); err != nil {
			_, _ = fmt.Fprintf(a.env.Stderr, "mcr prune: %s: %v\n", c.Name, err)
			failed = append(failed, c.Name)
			continue
		}
		removed++
		_, _ = fmt.Fprintf(a.env.Stdout, "Deleted container: %s %s\n", c.ShortID(), c.Name)
	}
	layers := 0
	if *images {
		left, err := rt.Containers.List()
		if err != nil {
			return err
		}
		imgs, err := rt.Images.List()
		if err != nil {
			return err
		}
		for _, img := range UnusedImages(imgs, left) {
			// Remove by ID: removing by one ref would only untag it.
			gone, err := rt.Images.Remove(img.ID.Hex(), rt.LayerInUse)
			if err != nil {
				_, _ = fmt.Fprintf(a.env.Stderr, "mcr prune: image %s: %v\n", img.ID.Short(), err)
				failed = append(failed, img.ID.Short())
				continue
			}
			layers += len(gone)
			_, _ = fmt.Fprintf(a.env.Stdout, "Deleted image: %s %s\n", img.ID.Short(), strings.Join(img.Refs, ", "))
		}
	}
	_, _ = fmt.Fprintf(a.env.Stdout, "Removed %d containers, %d layers\n", removed, layers)
	if len(failed) > 0 {
		return fmt.Errorf("could not remove %s", strings.Join(failed, ", "))
	}
	return nil
}
