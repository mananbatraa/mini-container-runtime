package integration

import (
	"encoding/json"
	"strings"
	"testing"
)

type statsRow struct {
	Name          string  `json:"name"`
	CPUPercent    float64 `json:"cpuPercent"`
	MemoryCurrent int64   `json:"memoryCurrent"`
	MemoryMax     int64   `json:"memoryMax"`
	PidsCurrent   int64   `json:"pidsCurrent"`
	PidsMax       int64   `json:"pidsMax"`
}

func TestStatsReportsCgroupUsage(t *testing.T) {
	requireCgroups(t)
	r := mcr(t, "run", "-d", "--name", "spinner", "--cpus", "0.5", "-m", "64m", "--pids-limit", "20",
		probeRef, "/bin/probe", "spin", "60")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	t.Cleanup(func() { mcr(t, "rm", "-f", "spinner") })
	startSleeper(t, "idler")
	waitFor(t, "spinner to start", func() bool { return strings.Contains(mcr(t, "logs", "spinner").stdout, "ready") })

	r = mcr(t, "stats", "--json", "--interval", "1s", "spinner")
	if r.code != 0 {
		t.Fatalf("stats: %+v", r)
	}
	var rows []statsRow
	if err := json.Unmarshal([]byte(r.stdout), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("stats json %q: %v", r.stdout, err)
	}
	s := rows[0]
	// cpu.max holds the busy loop to half a CPU.
	if s.Name != "spinner" || s.CPUPercent < 30 || s.CPUPercent > 65 {
		t.Errorf("cpu %% = %.1f, want about 50: %+v", s.CPUPercent, s)
	}
	if s.MemoryMax != 64<<20 || s.MemoryCurrent <= 0 || s.PidsMax != 20 || s.PidsCurrent < 1 {
		t.Errorf("limits: %+v", s)
	}

	// Without names: every running container, in one table.
	out := mcr(t, "stats", "--interval", "200ms").stdout
	if !strings.Contains(out, "spinner") || !strings.Contains(out, "idler") || !strings.Contains(out, "64.0 MiB") || !strings.Contains(out, "/ 20") {
		t.Errorf("stats table:\n%s", out)
	}
	if r := mcr(t, "stats", "nosuch"); r.code == 0 {
		t.Error("stats of a missing container succeeded")
	}
}

func TestPruneRemovesOnlyStoppedContainers(t *testing.T) {
	requireRoot(t)
	startSleeper(t, "keeper")
	if r := mcr(t, "run", "--name", "finished", probeRef, "/bin/probe", "exit", "3"); r.code != 3 {
		t.Fatalf("run: %+v", r)
	}
	t.Cleanup(func() { mcr(t, "rm", "-f", "finished") })
	r := mcr(t, "prune")
	if r.code != 0 || !strings.Contains(r.stdout, " finished\n") || strings.Contains(r.stdout, "keeper") {
		t.Fatalf("prune: %+v", r)
	}
	ps := mcr(t, "ps", "-a").stdout
	if strings.Contains(ps, "finished") || !strings.Contains(ps, "keeper") {
		t.Fatalf("ps -a after prune:\n%s", ps)
	}
	// The probe image is still used by keeper, so prune -a keeps it.
	r = mcr(t, "prune", "-a")
	if r.code != 0 || strings.Contains(r.stdout, "Deleted image") {
		t.Fatalf("prune -a: %+v", r)
	}
	if imgs := mcr(t, "images").stdout; !strings.Contains(imgs, "probe") {
		t.Fatalf("image in use was pruned:\n%s", imgs)
	}
}
