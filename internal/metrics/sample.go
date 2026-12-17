// Package metrics is what skiff's kubelet API says about the Mac and about
// skiff: the kubelet's resource metrics and stats summary, and a Prometheus
// page of the Mac's own numbers and skiff's reconciles.
package metrics

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/imaustink/skiff/internal/run"
)

// FS is one filesystem's numbers, in bytes.
type FS struct {
	Mountpoint, Device, Type  string
	Capacity, Available, Free uint64
	Inodes, InodesFree        uint64
}

// Battery is a laptop's battery, from pmset.
type Battery struct {
	Percent  float64
	External bool // drawing from AC power
	Charging bool
}

// Process is skiff's own process: its pod's one container.
type Process struct {
	CPUSeconds float64
	Footprint  uint64 // what Activity Monitor shows; the working set
	Resident   uint64
}

// Snapshot is one reading. A field whose source failed is zero and named in
// Errors, so a page can leave it out instead of reporting 0.
type Snapshot struct {
	Time time.Time

	CPUs       int
	CPUSeconds float64 // busy (user, system, nice), all CPUs, since boot
	// NanoCores is the busy CPU rate since the previous reading, in
	// billionths of a core: the kubelet's usageNanoCores.
	NanoCores uint64
	HaveRate  bool // NanoCores is set: there was an earlier reading

	MemTotal      uint64
	MemWorkingSet uint64 // app memory, wired and compressed: "Memory Used"
	MemFree       uint64
	MemCompressed uint64
	MemWired      uint64

	BootTime time.Time
	Load     [3]float64
	FS       FS
	Battery  *Battery // nil without one
	Self     Process

	Errors map[string]error // by part: cpu, memory, boot, load, fs, self
}

func (s Snapshot) ok(part string) bool { return s.Errors[part] == nil }

// Sampler reads the Mac. Readings are cached for MinInterval, so scrapes
// close together share one; the CPU counter carries over the 32-bit wrap
// of Mach's tick counts.
type Sampler struct {
	MinInterval time.Duration // default 5s
	// Battery reads pmset; nil on a Mac without one. BatteryEvery caches it
	// (default 1m): pmset is a process per call.
	Battery      func(context.Context) (*Battery, error)
	BatteryEvery time.Duration
	Now          func() time.Time

	mu        sync.Mutex
	last      *Snapshot
	ticks     [4]uint32 // raw user, system, idle, nice
	busyTicks uint64    // accumulated across wraps
	haveTicks bool
	prevCPU   float64
	prevAt    time.Time
	nano      uint64
	haveRate  bool
	batt      *Battery
	battAt    time.Time
}

func (s *Sampler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Sample returns a reading no older than MinInterval.
func (s *Sampler) Sample(ctx context.Context) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	min := s.MinInterval
	if min == 0 {
		min = 5 * time.Second
	}
	now := s.now()
	if s.last != nil && now.Sub(s.last.Time) < min {
		return *s.last
	}
	snap := Snapshot{Time: now, Errors: map[string]error{}}

	snap.CPUs, _ = numCPU()
	if u, sy, idle, n, err := readTicks(); err != nil {
		snap.Errors["cpu"] = err
	} else {
		raw := [4]uint32{u, sy, idle, n}
		if !s.haveTicks {
			s.busyTicks = uint64(u) + uint64(sy) + uint64(n)
			s.haveTicks = true
		} else {
			// uint32 subtraction wraps the way the counters do.
			s.busyTicks += uint64(raw[0]-s.ticks[0]) + uint64(raw[1]-s.ticks[1]) + uint64(raw[3]-s.ticks[3])
		}
		s.ticks = raw
		snap.CPUSeconds = float64(s.busyTicks) / clockTicks
		if !s.prevAt.IsZero() {
			if dt := now.Sub(s.prevAt).Seconds(); dt >= 1 {
				s.nano = uint64((snap.CPUSeconds - s.prevCPU) / dt * 1e9)
				s.haveRate = true
				s.prevCPU, s.prevAt = snap.CPUSeconds, now
			}
		} else {
			s.prevCPU, s.prevAt = snap.CPUSeconds, now
		}
		snap.NanoCores, snap.HaveRate = s.nano, s.haveRate
	}

	total, err := memTotal()
	if vm, verr := vmStats(); err != nil || verr != nil {
		if err == nil {
			err = verr
		}
		snap.Errors["memory"] = err
	} else {
		app := vm.internal - min64(vm.purgeable, vm.internal)
		snap.MemTotal = total
		snap.MemWired = vm.wired * vm.pageSize
		snap.MemCompressed = vm.compressed * vm.pageSize
		snap.MemWorkingSet = (app + vm.wired + vm.compressed) * vm.pageSize
		snap.MemFree = (vm.free + vm.speculative) * vm.pageSize
	}

	if bt, err := bootTime(); err != nil {
		snap.Errors["boot"] = err
	} else {
		snap.BootTime = bt
	}
	if l, err := loadAvg(); err != nil {
		snap.Errors["load"] = err
	} else {
		snap.Load = l
	}
	if fs, err := fsStats(dataVolume()); err != nil {
		snap.Errors["fs"] = err
	} else {
		snap.FS = fs
	}

	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil {
		snap.Self.CPUSeconds = tv(ru.Utime) + tv(ru.Stime)
	}
	if f, r, err := taskMemory(); err != nil {
		snap.Errors["self"] = err
	} else {
		snap.Self.Footprint, snap.Self.Resident = f, r
	}

	if s.Battery != nil {
		every := s.BatteryEvery
		if every == 0 {
			every = time.Minute
		}
		if s.battAt.IsZero() || now.Sub(s.battAt) >= every {
			if b, err := s.Battery(ctx); err == nil {
				s.batt, s.battAt = b, now
			} else {
				snap.Errors["battery"] = err
			}
		}
		snap.Battery = s.batt
	}

	s.last = &snap
	return snap
}

// readTicks is cpuTicks; tests replace it.
var readTicks = cpuTicks

func tv(t syscall.Timeval) float64 { return float64(t.Sec) + float64(t.Usec)/1e6 }

func min64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

var (
	battPercent = regexp.MustCompile(`(\d+)%`)
)

// ParsePmset reads `pmset -g batt`. nil, nil when there's no battery.
func ParsePmset(out string) (*Battery, error) {
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "InternalBattery") {
			line = l
			break
		}
	}
	if line == "" {
		return nil, nil
	}
	m := battPercent.FindStringSubmatch(line)
	if m == nil {
		return nil, nil
	}
	p, _ := strconv.ParseFloat(m[1], 64)
	low := strings.ToLower(line)
	return &Battery{
		Percent:  p,
		External: strings.Contains(out, "'AC Power'"),
		Charging: strings.Contains(low, "; charging;"),
	}, nil
}

// PmsetBattery reads the battery with pmset; nil, nil on a Mac without one.
func PmsetBattery(ctx context.Context) (*Battery, error) {
	out, err := run.Output(ctx, "/usr/bin/pmset", "-g", "batt")
	if err != nil {
		return nil, err
	}
	return ParsePmset(out)
}
