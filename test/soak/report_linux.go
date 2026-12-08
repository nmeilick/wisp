package soak

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp/api"
)

// procSample is one process's memory and descriptors at one sample.
type procSample struct {
	Session api.ID `json:"session,omitzero"`
	Kind    string `json:"kind,omitzero"`
	PID     int    `json:"pid"`
	RSS     int64  `json:"rss"`
	GoHeap  int64  `json:"go_heap"`
	GoTotal int64  `json:"go_total"`
	Engine  int64  `json:"engine,omitzero"`
	FDs     int    `json:"fds"`
}

// sample is one line of memory.jsonl.
type sample struct {
	T        time.Time         `json:"t"`
	Elapsed  float64           `json:"elapsed_s"`
	Error    string            `json:"error,omitzero"`
	Manager  *procSample       `json:"manager,omitzero"`
	Holders  []procSample      `json:"holders,omitzero"`
	Sessions api.SessionCounts `json:"sessions"`
	Streams  api.StreamCounts  `json:"streams"`
	Used     int64             `json:"used"`
	Procs    int               `json:"realm_processes"`
}

type point struct {
	t         float64 // hours since the start
	pid       int
	rss, heap float64
	fds       float64
	kind      string
}

// sampler samples every process's memory and descriptors, and watches for processes of the run that belong to no
// session.
type sampler struct {
	d     *Driver
	start time.Time
	out   *os.File

	mu       sync.Mutex
	manager  []point
	holders  map[api.ID][]point
	streams  []float64 // open attach streams per sample, for the manager's descriptors
	unknown  map[int]int
	reported map[int]bool
}

func newSampler(d *Driver) *sampler {
	f, err := os.Create(filepath.Join(d.cfg.Dir, "memory.jsonl"))
	if err != nil {
		d.log.Error("memory samples go nowhere", "err", err)
	}
	return &sampler{d: d, start: time.Now(), out: f, holders: map[api.ID][]point{}, unknown: map[int]int{},
		reported: map[int]bool{}}
}

func (sp *sampler) run(ctx context.Context) {
	t := time.NewTicker(sp.d.cfg.Sample)
	defer t.Stop()
	for {
		sp.sampleOnce(ctx, false)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sampleOnce takes one sample. The final sample, after the shutdown, only counts leftover processes.
func (sp *sampler) sampleOnce(ctx context.Context, final bool) {
	d := sp.d
	now := time.Now()
	s := sample{T: now, Elapsed: now.Sub(sp.start).Seconds()}
	procs, parent := scanProcs(d.cfg.Dir)
	s.Procs = len(procs)
	if final {
		sp.write(s)
		return
	}
	var info api.DaemonInfo
	var list []api.SessionInfo
	err := d.call(ctx, 30*time.Second, func(ctx context.Context) error {
		var err error
		if info, err = d.sys.Daemon(ctx); err != nil {
			return err
		}
		list, err = d.sys.List(ctx, api.Filter{})
		return err
	})
	if err != nil {
		s.Error = err.Error()
		sp.write(s)
		return
	}
	kinds := map[api.ID]string{}
	for _, x := range d.list() {
		kinds[x.id] = string(x.kind)
	}
	hours := now.Sub(sp.start).Hours()
	known := map[int]bool{info.PID: true}
	sp.mu.Lock()
	for i, p := range info.Memory.Processes {
		ps := procSample{Session: p.Session, PID: p.PID, RSS: p.Resident, GoHeap: p.GoHeap, GoTotal: p.GoTotal,
			Engine: p.Engine, FDs: p.FDs}
		known[p.PID] = true
		pt := point{t: hours, rss: float64(ps.RSS), heap: float64(ps.GoHeap), fds: float64(ps.FDs), pid: ps.PID}
		if i == 0 && p.Session == "" {
			s.Manager = &ps
			sp.manager = append(sp.manager, pt)
			continue
		}
		ps.Kind = kinds[p.Session]
		pt.kind = ps.Kind
		s.Holders = append(s.Holders, ps)
		sp.holders[p.Session] = append(sp.holders[p.Session], pt)
	}
	sp.streams = append(sp.streams, float64(info.Streams.Attach))
	sp.mu.Unlock()
	s.Sessions, s.Streams, s.Used = info.Sessions, info.Streams, info.Memory.Used
	// A program's parent is its holder, whether or not the holder answered the memory question in time.
	for _, in := range list {
		if in.Process != nil && in.Process.PID != 0 {
			known[parent[in.Process.PID]] = true
		}
	}
	sp.write(s)
	sp.leaks(procs, parent, known)
}

// leaks reports processes of the run that are neither the manager, a holder, nor a descendant of a holder in three
// samples in a row.
func (sp *sampler) leaks(procs map[int]proc, parent map[int]int, known map[int]bool) {
	seen := map[int]bool{}
	for pid, p := range procs {
		ok := false
		for a, hops := pid, 0; a > 1 && hops < 64; a, hops = parent[a], hops+1 {
			if known[a] {
				ok = true
				break
			}
		}
		if ok || p.state == 'Z' {
			continue
		}
		seen[pid] = true
		sp.unknown[pid]++
		if sp.unknown[pid] >= 3 && !sp.reported[pid] {
			sp.reported[pid] = true
			sp.d.violate("leak", "process %d (%s, parent %d) belongs to no session for three samples", pid, p.cmd,
				p.ppid)
		}
	}
	for pid := range sp.unknown {
		if !seen[pid] {
			delete(sp.unknown, pid)
		}
	}
}

func (sp *sampler) write(s sample) {
	if sp.out == nil {
		return
	}
	b, _ := json.Marshal(s)
	_, _ = sp.out.Write(append(b, '\n'))
}

// MemStat summarizes one memory series in bytes; slopes are bytes per hour over the second half of the series.
type MemStat struct {
	Samples                                 int     `json:"samples"`
	StartRSS, MedianRSS, EndRSS, MaxRSS     int64   `json:"-"`
	StartHeap, MedianHeap, EndHeap, MaxHeap int64   `json:"-"`
	SlopeRSS, SlopeHeap                     float64 `json:"-"`
	StartFDs, MedianFDs, EndFDs, MaxFDs     int     `json:"-"`
}

func (m MemStat) MarshalJSON() ([]byte, error) {
	type alias struct {
		Samples                                 int
		StartRSS, MedianRSS, EndRSS, MaxRSS     string
		StartHeap, MedianHeap, EndHeap, MaxHeap string
		SlopeRSSPerHour, SlopeHeapPerHour       string
		StartFDs, MedianFDs, EndFDs, MaxFDs     int
	}
	return json.Marshal(alias{m.Samples, mib(m.StartRSS), mib(m.MedianRSS), mib(m.EndRSS), mib(m.MaxRSS),
		mib(m.StartHeap), mib(m.MedianHeap), mib(m.EndHeap), mib(m.MaxHeap), mibf(m.SlopeRSS), mibf(m.SlopeHeap),
		m.StartFDs, m.MedianFDs, m.EndFDs, m.MaxFDs})
}

func mib(n int64) string    { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }
func mibf(n float64) string { return fmt.Sprintf("%+.2f MiB", n/(1<<20)) }

func stat(pts []point) MemStat {
	if len(pts) == 0 {
		return MemStat{}
	}
	var rss, heap, fds []float64
	m := MemStat{Samples: len(pts)}
	for _, p := range pts {
		rss, heap, fds = append(rss, p.rss), append(heap, p.heap), append(fds, p.fds)
		m.MaxRSS, m.MaxHeap, m.MaxFDs = max(m.MaxRSS, int64(p.rss)), max(m.MaxHeap, int64(p.heap)), max(m.MaxFDs, int(p.fds))
	}
	first, last := pts[0], pts[len(pts)-1]
	m.StartRSS, m.EndRSS, m.MedianRSS = int64(first.rss), int64(last.rss), int64(median(rss))
	m.StartHeap, m.EndHeap, m.MedianHeap = int64(first.heap), int64(last.heap), int64(median(heap))
	m.StartFDs, m.EndFDs, m.MedianFDs = int(first.fds), int(last.fds), int(median(fds))
	half := pts[len(pts)/2:]
	m.SlopeRSS = slope(half, func(p point) float64 { return p.rss })
	m.SlopeHeap = slope(half, func(p point) float64 { return p.heap })
	return m
}

// slope fits a line through the points by least squares and returns its rise per hour.
func slope(pts []point, y func(point) float64) float64 {
	if len(pts) < 3 {
		return 0
	}
	var sx, sy, sxx, sxy float64
	for _, p := range pts {
		sx, sy, sxx, sxy = sx+p.t, sy+y(p), sxx+p.t*p.t, sxy+p.t*y(p)
	}
	n := float64(len(pts))
	den := n*sxx - sx*sx
	if den == 0 {
		return 0
	}
	return (n*sxy - sx*sy) / den
}

// HolderStat summarizes the holders that lived through most of the run: the median over holders of each figure,
// and the largest end figures.
type HolderStat struct {
	Holders                                      int `json:"holders"`
	StartRSS, MedianRSS, EndRSS, MaxEndRSS       string
	StartHeap, MedianHeap, EndHeap, MaxEndHeap   string
	MedianSlopeRSS, MedianSlopeHeap, MaxSlopeRSS string
	StartFDs, EndFDs, MaxFDGrowth                int
}

func holderStat(series [][]point) HolderStat {
	h := HolderStat{Holders: len(series)}
	if len(series) == 0 {
		return h
	}
	var srss, mrss, erss, sheap, mheap, eheap, slr, slh, sfd, efd []float64
	var maxEnd, maxEndHeap int64
	maxSlope := -1e18
	for _, pts := range series {
		m := stat(pts)
		srss, mrss, erss = append(srss, float64(m.StartRSS)), append(mrss, float64(m.MedianRSS)), append(erss, float64(m.EndRSS))
		sheap, mheap, eheap = append(sheap, float64(m.StartHeap)), append(mheap, float64(m.MedianHeap)), append(eheap, float64(m.EndHeap))
		slr, slh = append(slr, m.SlopeRSS), append(slh, m.SlopeHeap)
		sfd, efd = append(sfd, float64(m.StartFDs)), append(efd, float64(m.EndFDs))
		maxEnd, maxEndHeap = max(maxEnd, m.EndRSS), max(maxEndHeap, m.EndHeap)
		maxSlope = max(maxSlope, m.SlopeRSS)
		h.MaxFDGrowth = max(h.MaxFDGrowth, m.EndFDs-m.StartFDs)
	}
	h.StartRSS, h.MedianRSS, h.EndRSS = mib(int64(median(srss))), mib(int64(median(mrss))), mib(int64(median(erss)))
	h.MaxEndRSS = mib(maxEnd)
	h.StartHeap, h.MedianHeap, h.EndHeap = mib(int64(median(sheap))), mib(int64(median(mheap))), mib(int64(median(eheap)))
	h.MaxEndHeap = mib(maxEndHeap)
	h.MedianSlopeRSS, h.MedianSlopeHeap, h.MaxSlopeRSS = mibf(median(slr)), mibf(median(slh)), mibf(maxSlope)
	h.StartFDs, h.EndFDs = int(median(sfd)), int(median(efd))
	return h
}

// Summary is the result of a run.
type Summary struct {
	Dir             string                `json:"dir"`
	Sessions        int                   `json:"sessions"`
	Duration        string                `json:"duration"`
	Chaos           string                `json:"chaos"`
	Violations      int64                 `json:"violations"`
	FirstViolations []string              `json:"first_violations,omitzero"`
	Counters        map[string]int64      `json:"counters"`
	Manager         MemStat               `json:"manager"`
	ManagerLongest  MemStat               `json:"manager_longest_life"`
	Holders         HolderStat            `json:"holders"`
	HoldersByKind   map[string]HolderStat `json:"holders_by_kind"`
}

func (d *Driver) summarize(sp *sampler, total, chaos time.Duration) *Summary {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	st := d.stats.snapshot()
	sum := &Summary{Dir: d.cfg.Dir, Sessions: d.cfg.Sessions, Duration: total.Round(time.Second).String(),
		Chaos: chaos.Round(time.Second).String(), Violations: st["violations"], Counters: st,
		Manager: stat(sp.manager), ManagerLongest: stat(longestLife(sp.manager)),
		HoldersByKind: map[string]HolderStat{}}
	d.stats.mu.Lock()
	sum.FirstViolations = slices.Clone(d.stats.first)
	d.stats.mu.Unlock()
	// Holders that were sampled through at least half of the samples taken.
	need := len(sp.manager) / 2
	var all [][]point
	byKind := map[string][][]point{}
	for _, pts := range sp.holders {
		if len(pts) < need || len(pts) < 2 {
			continue
		}
		all = append(all, pts)
		byKind[pts[0].kind] = append(byKind[pts[0].kind], pts)
	}
	sum.Holders = holderStat(all)
	for k, v := range byKind {
		sum.HoldersByKind[k] = holderStat(v)
	}
	b, _ := json.MarshalIndent(sum, "", "  ")
	_ = os.WriteFile(filepath.Join(d.cfg.Dir, "summary.json"), append(b, '\n'), 0o644)
	_ = os.WriteFile(filepath.Join(d.cfg.Dir, "summary.txt"), []byte(sum.Text()), 0o644)
	return sum
}

// Text renders the summary for people.
func (s *Summary) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "soak %s: %d sessions, %s in total, %s of chaos\n", s.Dir, s.Sessions, s.Duration, s.Chaos)
	fmt.Fprintf(&b, "violations: %d\n", s.Violations)
	for _, v := range s.FirstViolations {
		fmt.Fprintf(&b, "  %s\n", v)
	}
	keys := make([]string, 0, len(s.Counters))
	for k := range s.Counters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString("counters:\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "  %-36s %d\n", k, s.Counters[k])
	}
	m := s.Manager
	fmt.Fprintf(&b, "manager (%d samples): rss start %s median %s end %s max %s, slope %s/h; go heap start %s median %s end %s max %s, slope %s/h; fds start %d median %d end %d max %d\n",
		m.Samples, mib(m.StartRSS), mib(m.MedianRSS), mib(m.EndRSS), mib(m.MaxRSS), mibf(m.SlopeRSS),
		mib(m.StartHeap), mib(m.MedianHeap), mib(m.EndHeap), mib(m.MaxHeap), mibf(m.SlopeHeap),
		m.StartFDs, m.MedianFDs, m.EndFDs, m.MaxFDs)
	m = s.ManagerLongest
	fmt.Fprintf(&b, "manager, longest life (%d samples): rss start %s median %s end %s max %s, slope %s/h; go heap start %s median %s end %s max %s, slope %s/h; fds start %d median %d end %d max %d\n",
		m.Samples, mib(m.StartRSS), mib(m.MedianRSS), mib(m.EndRSS), mib(m.MaxRSS), mibf(m.SlopeRSS),
		mib(m.StartHeap), mib(m.MedianHeap), mib(m.EndHeap), mib(m.MaxHeap), mibf(m.SlopeHeap),
		m.StartFDs, m.MedianFDs, m.EndFDs, m.MaxFDs)
	h := s.Holders
	fmt.Fprintf(&b, "holders (%d long-lived): rss start %s median %s end %s (max end %s), slope median %s/h max %s/h; go heap start %s median %s end %s (max end %s), slope median %s/h; fds start %d end %d, max growth %d\n",
		h.Holders, h.StartRSS, h.MedianRSS, h.EndRSS, h.MaxEndRSS, h.MedianSlopeRSS, h.MaxSlopeRSS, h.StartHeap,
		h.MedianHeap, h.EndHeap, h.MaxEndHeap, h.MedianSlopeHeap, h.StartFDs, h.EndFDs, h.MaxFDGrowth)
	kinds := make([]string, 0, len(s.HoldersByKind))
	for k := range s.HoldersByKind {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		h := s.HoldersByKind[k]
		fmt.Fprintf(&b, "  %-7s (%d): rss %s / %s / %s (max end %s), heap %s / %s / %s, slope %s/h\n", k, h.Holders,
			h.StartRSS, h.MedianRSS, h.EndRSS, h.MaxEndRSS, h.StartHeap, h.MedianHeap, h.EndHeap, h.MedianSlopeRSS)
	}
	return b.String()
}

// longestLife returns the longest run of samples from one manager process.
func longestLife(pts []point) []point {
	var best []point
	for i := 0; i < len(pts); {
		j := i
		for j < len(pts) && pts[j].pid == pts[i].pid {
			j++
		}
		if j-i > len(best) {
			best = pts[i:j]
		}
		i = j
	}
	return best
}
