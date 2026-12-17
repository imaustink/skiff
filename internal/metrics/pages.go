package metrics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Pod is skiff's pod on this Mac, while it runs one.
type Pod struct {
	Namespace, Name, UID string
	Container            string
	Start                time.Time // the pod's start
	ContainerStart       time.Time // this run of the reconciler
}

// Facts are the Mac's fixed details, for the info metric.
type Facts struct {
	MacOSVersion, Build, Model, Kernel string
}

// Pages serves /metrics, /metrics/resource and /stats/summary.
type Pages struct {
	NodeName   string
	Version    string
	Facts      Facts
	Start      time.Time // skiff's own start
	Sampler    *Sampler
	Pod        func() (Pod, bool)
	Reconciles *Reconciles
}

func (p *Pages) pod() (Pod, bool) {
	if p.Pod == nil {
		return Pod{}, false
	}
	return p.Pod()
}

// Handlers maps each path to its page.
func (p *Pages) Handlers() map[string]http.Handler {
	return map[string]http.Handler{
		"/metrics":          http.HandlerFunc(p.metrics),
		"/metrics/resource": http.HandlerFunc(p.resource),
		"/stats/summary":    http.HandlerFunc(p.summary),
	}
}

const textFormat = "text/plain; version=0.0.4; charset=utf-8"

// ---- the Prometheus text format

type page struct {
	b  bytes.Buffer
	ts string // a sample timestamp in ms, or empty
}

func (w *page) family(name, typ, help string) {
	fmt.Fprintf(&w.b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

// sample writes one series; labels are name, value pairs.
func (w *page) sample(name string, v float64, labels ...string) {
	w.b.WriteString(name)
	if len(labels) > 0 {
		w.b.WriteByte('{')
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				w.b.WriteByte(',')
			}
			fmt.Fprintf(&w.b, "%s=\"%s\"", labels[i], escape(labels[i+1]))
		}
		w.b.WriteByte('}')
	}
	w.b.WriteByte(' ')
	w.b.WriteString(strconv.FormatFloat(v, 'g', -1, 64))
	if w.ts != "" {
		w.b.WriteByte(' ')
		w.b.WriteString(w.ts)
	}
	w.b.WriteByte('\n')
}

func (w *page) one(name, typ, help string, v float64, labels ...string) {
	w.family(name, typ, help)
	w.sample(name, v, labels...)
}

func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

func epoch(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// ---- /metrics/resource: what metrics-server reads, in the kubelet's names

func (p *Pages) resource(w http.ResponseWriter, r *http.Request) {
	s := p.Sampler.Sample(r.Context())
	pg := &page{ts: strconv.FormatInt(s.Time.UnixMilli(), 10)}
	pod, running := p.pod()
	if running {
		c := []string{"container", pod.Container, "namespace", pod.Namespace, "pod", pod.Name}
		pg.one("container_cpu_usage_seconds_total", "counter", "[STABLE] Cumulative cpu time consumed by the container in core-seconds", s.Self.CPUSeconds, c...)
		if s.ok("self") {
			pg.one("container_memory_working_set_bytes", "gauge", "[STABLE] Current working set of the container in bytes", float64(s.Self.Footprint), c...)
		}
		pg.one("container_start_time_seconds", "gauge", "[STABLE] Start time of the container since unix epoch in seconds", epoch(pod.ContainerStart), c...)
	}
	if s.ok("cpu") {
		pg.one("node_cpu_usage_seconds_total", "counter", "[STABLE] Cumulative cpu time consumed by the node in core-seconds", s.CPUSeconds)
	}
	if s.ok("memory") {
		pg.one("node_memory_working_set_bytes", "gauge", "[STABLE] Current working set of the node in bytes", float64(s.MemWorkingSet))
	}
	if running {
		pl := []string{"namespace", pod.Namespace, "pod", pod.Name}
		pg.one("pod_cpu_usage_seconds_total", "counter", "[STABLE] Cumulative cpu time consumed by the pod in core-seconds", s.Self.CPUSeconds, pl...)
		if s.ok("self") {
			pg.one("pod_memory_working_set_bytes", "gauge", "[STABLE] Current working set of the pod in bytes", float64(s.Self.Footprint), pl...)
		}
	}
	pg.ts = ""
	scrapeErr := !s.ok("cpu") || !s.ok("memory")
	pg.one("resource_scrape_error", "gauge", "[STABLE] 1 if there was an error while getting container metrics, 0 otherwise", b2f(scrapeErr))
	w.Header().Set("Content-Type", textFormat)
	_, _ = w.Write(pg.b.Bytes())
}

// ---- /metrics: the Mac and skiff

func (p *Pages) metrics(w http.ResponseWriter, r *http.Request) {
	s := p.Sampler.Sample(r.Context())
	pg := &page{}

	pg.one("skiff_build_info", "gauge", "skiff's version, and the Go it was built with.", 1, "version", p.Version, "goversion", runtime.Version())
	pg.one("skiff_start_time_seconds", "gauge", "When this skiff process started, in seconds since the epoch.", epoch(p.Start))
	_, running := p.pod()
	pg.one("skiff_reconciler_running", "gauge", "1 while this Mac runs its skiff pod, so the reconciler applies resources.", b2f(running))
	pg.one("process_cpu_seconds_total", "counter", "Total user and system CPU time spent in seconds.", s.Self.CPUSeconds)
	if s.ok("self") {
		pg.one("process_resident_memory_bytes", "gauge", "Resident memory size in bytes.", float64(s.Self.Resident))
	}

	pg.one("skiff_mac_info", "gauge", "The Mac: macOS version and build, model and kernel.", 1,
		"node", p.NodeName, "macos_version", p.Facts.MacOSVersion, "macos_build", p.Facts.Build, "model", p.Facts.Model, "kernel", p.Facts.Kernel)
	if s.CPUs > 0 {
		pg.one("skiff_mac_cpus", "gauge", "Logical CPUs.", float64(s.CPUs))
	}
	if s.ok("cpu") {
		pg.one("skiff_mac_cpu_seconds_total", "counter", "CPU time spent busy (user, system and nice), all CPUs together, since boot.", s.CPUSeconds)
	}
	if s.ok("memory") {
		pg.one("skiff_mac_memory_total_bytes", "gauge", "Physical memory.", float64(s.MemTotal))
		pg.one("skiff_mac_memory_used_bytes", "gauge", "Memory used: app memory, wired and compressed (Activity Monitor's Memory Used).", float64(s.MemWorkingSet))
		pg.one("skiff_mac_memory_free_bytes", "gauge", "Free and speculative memory.", float64(s.MemFree))
		pg.one("skiff_mac_memory_wired_bytes", "gauge", "Wired memory.", float64(s.MemWired))
		pg.one("skiff_mac_memory_compressed_bytes", "gauge", "Memory held by the compressor.", float64(s.MemCompressed))
	}
	if s.ok("load") {
		pg.family("skiff_mac_load", "gauge", "Load average, over 1, 5 and 15 minutes.")
		for i, m := range []string{"1", "5", "15"} {
			pg.sample("skiff_mac_load", s.Load[i], "minutes", m)
		}
	}
	if s.ok("boot") {
		pg.one("skiff_mac_boot_time_seconds", "gauge", "When the Mac booted, in seconds since the epoch.", epoch(s.BootTime))
	}
	if s.ok("fs") {
		fl := []string{"mountpoint", s.FS.Mountpoint, "device", s.FS.Device, "fstype", s.FS.Type}
		pg.one("skiff_mac_filesystem_size_bytes", "gauge", "Size of the data volume.", float64(s.FS.Capacity), fl...)
		pg.one("skiff_mac_filesystem_avail_bytes", "gauge", "Space on the data volume available to users.", float64(s.FS.Available), fl...)
		pg.one("skiff_mac_filesystem_free_bytes", "gauge", "Free space on the data volume.", float64(s.FS.Free), fl...)
		pg.one("skiff_mac_filesystem_files", "gauge", "Inodes on the data volume.", float64(s.FS.Inodes), fl...)
		pg.one("skiff_mac_filesystem_files_free", "gauge", "Free inodes on the data volume.", float64(s.FS.InodesFree), fl...)
	}
	if b := s.Battery; b != nil {
		pg.one("skiff_mac_battery_percent", "gauge", "Battery charge, in percent.", b.Percent)
		pg.one("skiff_mac_battery_charging", "gauge", "1 while the battery charges.", b2f(b.Charging))
		pg.one("skiff_mac_power_external", "gauge", "1 on AC power, 0 on battery.", b2f(b.External))
	}
	if len(s.Errors) > 0 {
		pg.family("skiff_mac_read_error", "gauge", "1 for each part of the Mac's numbers that couldn't be read; that part is left out.")
		parts := make([]string, 0, len(s.Errors))
		for k := range s.Errors {
			parts = append(parts, k)
		}
		sort.Strings(parts)
		for _, k := range parts {
			pg.sample("skiff_mac_read_error", 1, "part", k)
		}
	}
	if p.Reconciles != nil {
		p.Reconciles.write(pg)
	}
	w.Header().Set("Content-Type", textFormat)
	_, _ = w.Write(pg.b.Bytes())
}

// ---- reconciles

// Reconciles counts what the reconciler did. The controller calls Observe
// for every outcome it reports and Forget when a resource is gone.
type Reconciles struct {
	Now func() time.Time

	mu          sync.Mutex
	phase       map[[2]string]string // kind, name → phase
	total       map[[2]string]uint64 // kind, phase → count
	lastApplied map[string]time.Time // kind → when
}

func (r *Reconciles) init() {
	if r.phase == nil {
		r.phase, r.total, r.lastApplied = map[[2]string]string{}, map[[2]string]uint64{}, map[string]time.Time{}
	}
}

func (r *Reconciles) Observe(kind, name, phase string) {
	if r == nil {
		return
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	r.phase[[2]string{kind, name}] = phase
	r.total[[2]string{kind, phase}]++
	if phase == "Applied" {
		r.lastApplied[kind] = now()
	}
}

func (r *Reconciles) Forget(kind, name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	delete(r.phase, [2]string{kind, name})
}

func (r *Reconciles) write(pg *page) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	counts := map[[2]string]int{}
	for k, ph := range r.phase {
		counts[[2]string{k[0], ph}]++
	}
	pg.family("skiff_resources", "gauge", "Resources that select this Mac, by kind and the phase of their last reconcile.")
	for _, k := range sortedKeys(counts) {
		pg.sample("skiff_resources", float64(counts[k]), "kind", k[0], "phase", k[1])
	}
	pg.family("skiff_reconciles_total", "counter", "Reconciles, by kind and outcome.")
	for _, k := range sortedKeys(r.total) {
		pg.sample("skiff_reconciles_total", float64(r.total[k]), "kind", k[0], "phase", k[1])
	}
	pg.family("skiff_last_applied_timestamp_seconds", "gauge", "When a resource of this kind last applied successfully, in seconds since the epoch.")
	kinds := make([]string, 0, len(r.lastApplied))
	for k := range r.lastApplied {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		pg.sample("skiff_last_applied_timestamp_seconds", epoch(r.lastApplied[k]), "kind", k)
	}
}

func sortedKeys[V any](m map[[2]string]V) [][2]string {
	keys := make([][2]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	return keys
}

// ---- /stats/summary: the kubelet's stats/v1alpha1 Summary

type summary struct {
	Node nodeStats  `json:"node"`
	Pods []podStats `json:"pods"`
}

type nodeStats struct {
	NodeName  string       `json:"nodeName"`
	StartTime string       `json:"startTime,omitempty"`
	CPU       *cpuStats    `json:"cpu,omitempty"`
	Memory    *memoryStats `json:"memory,omitempty"`
	Fs        *fsSummary   `json:"fs,omitempty"`
}

type podStats struct {
	PodRef     podRef           `json:"podRef"`
	StartTime  string           `json:"startTime"`
	Containers []containerStats `json:"containers"`
	CPU        *cpuStats        `json:"cpu,omitempty"`
	Memory     *memoryStats     `json:"memory,omitempty"`
}

type podRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	UID       string `json:"uid"`
}

type containerStats struct {
	Name      string       `json:"name"`
	StartTime string       `json:"startTime"`
	CPU       *cpuStats    `json:"cpu,omitempty"`
	Memory    *memoryStats `json:"memory,omitempty"`
}

type cpuStats struct {
	Time                 string  `json:"time"`
	UsageNanoCores       *uint64 `json:"usageNanoCores,omitempty"`
	UsageCoreNanoSeconds *uint64 `json:"usageCoreNanoSeconds,omitempty"`
}

type memoryStats struct {
	Time            string  `json:"time"`
	AvailableBytes  *uint64 `json:"availableBytes,omitempty"`
	UsageBytes      *uint64 `json:"usageBytes,omitempty"`
	WorkingSetBytes *uint64 `json:"workingSetBytes,omitempty"`
	RSSBytes        *uint64 `json:"rssBytes,omitempty"`
}

type fsSummary struct {
	Time           string  `json:"time"`
	AvailableBytes *uint64 `json:"availableBytes,omitempty"`
	CapacityBytes  *uint64 `json:"capacityBytes,omitempty"`
	UsedBytes      *uint64 `json:"usedBytes,omitempty"`
	InodesFree     *uint64 `json:"inodesFree,omitempty"`
	Inodes         *uint64 `json:"inodes,omitempty"`
	InodesUsed     *uint64 `json:"inodesUsed,omitempty"`
}

func u64(v uint64) *uint64 { return &v }

func rfc(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func (p *Pages) summary(w http.ResponseWriter, r *http.Request) {
	s := p.Sampler.Sample(r.Context())
	at := rfc(s.Time)
	out := summary{Node: nodeStats{NodeName: p.NodeName}, Pods: []podStats{}}
	if s.ok("boot") {
		out.Node.StartTime = rfc(s.BootTime)
	}
	if s.ok("cpu") {
		out.Node.CPU = &cpuStats{Time: at, UsageCoreNanoSeconds: u64(uint64(s.CPUSeconds * 1e9))}
		if s.HaveRate {
			out.Node.CPU.UsageNanoCores = u64(s.NanoCores)
		}
	}
	if s.ok("memory") {
		avail := s.MemTotal - min64(s.MemWorkingSet, s.MemTotal)
		out.Node.Memory = &memoryStats{Time: at, AvailableBytes: u64(avail), UsageBytes: u64(s.MemWorkingSet), WorkingSetBytes: u64(s.MemWorkingSet)}
	}
	if s.ok("fs") {
		used := s.FS.Capacity - min64(s.FS.Free, s.FS.Capacity)
		out.Node.Fs = &fsSummary{Time: at, AvailableBytes: u64(s.FS.Available), CapacityBytes: u64(s.FS.Capacity), UsedBytes: u64(used),
			Inodes: u64(s.FS.Inodes), InodesFree: u64(s.FS.InodesFree), InodesUsed: u64(s.FS.Inodes - min64(s.FS.InodesFree, s.FS.Inodes))}
	}
	if pod, ok := p.pod(); ok {
		cpu := &cpuStats{Time: at, UsageCoreNanoSeconds: u64(uint64(s.Self.CPUSeconds * 1e9))}
		var mem *memoryStats
		if s.ok("self") {
			mem = &memoryStats{Time: at, UsageBytes: u64(s.Self.Footprint), WorkingSetBytes: u64(s.Self.Footprint), RSSBytes: u64(s.Self.Resident)}
		}
		out.Pods = append(out.Pods, podStats{
			PodRef:     podRef{Name: pod.Name, Namespace: pod.Namespace, UID: pod.UID},
			StartTime:  rfc(pod.Start),
			Containers: []containerStats{{Name: pod.Container, StartTime: rfc(pod.ContainerStart), CPU: cpu, Memory: mem}},
			CPU:        cpu, Memory: mem,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
