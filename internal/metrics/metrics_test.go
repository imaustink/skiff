package metrics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func parse(t *testing.T, body string) map[string]*dto.MetricFamily {
	t.Helper()
	p := expfmt.NewTextParser(model.LegacyValidation)
	fams, err := p.TextToMetricFamilies(strings.NewReader(body))
	if err != nil {
		t.Fatalf("not the Prometheus text format: %v\n%s", err, body)
	}
	return fams
}

func get(t *testing.T, h http.Handler, path string) (*http.Response, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Result(), rec.Body.String()
}

func value(f *dto.MetricFamily, i int) float64 {
	m := f.GetMetric()[i]
	switch {
	case m.Counter != nil:
		return m.GetCounter().GetValue()
	case m.Gauge != nil:
		return m.GetGauge().GetValue()
	}
	return m.GetUntyped().GetValue()
}

func label(m *dto.Metric, name string) string {
	for _, l := range m.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

func onMac(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("reads the Mac")
	}
}

// The real Mac: everything reads, and the numbers make sense.
func TestSampleThisMac(t *testing.T) {
	onMac(t)
	s := &Sampler{}
	snap := s.Sample(context.Background())
	if len(snap.Errors) > 0 {
		t.Fatalf("errors: %v", snap.Errors)
	}
	if snap.CPUs < 1 || snap.CPUSeconds <= 0 {
		t.Errorf("cpu: %d CPUs, %v s", snap.CPUs, snap.CPUSeconds)
	}
	if snap.MemTotal == 0 || snap.MemWorkingSet == 0 || snap.MemWorkingSet > snap.MemTotal {
		t.Errorf("memory: used %d of %d", snap.MemWorkingSet, snap.MemTotal)
	}
	if snap.FS.Capacity == 0 || snap.FS.Available > snap.FS.Capacity {
		t.Errorf("fs: %+v", snap.FS)
	}
	if snap.BootTime.IsZero() || snap.BootTime.After(time.Now()) {
		t.Errorf("boot time %v", snap.BootTime)
	}
	if snap.Self.Footprint == 0 || snap.Self.Resident == 0 {
		t.Errorf("self: %+v", snap.Self)
	}
	// Within MinInterval, the same reading.
	if again := s.Sample(context.Background()); !again.Time.Equal(snap.Time) {
		t.Error("a second sample right away wasn't the cached one")
	}
}

// Mach's tick counters are 32-bit; the busy counter carries on past a wrap,
// and the rate comes from the change between readings.
func TestCPUCounterWraps(t *testing.T) {
	orig := readTicks
	defer func() { readTicks = orig }()
	ticks := [4]uint32{^uint32(0) - 50, 100, 0, 0} // user near the top
	readTicks = func() (uint32, uint32, uint32, uint32, error) {
		return ticks[0], ticks[1], ticks[2], ticks[3], nil
	}
	now := time.Unix(1000, 0)
	s := &Sampler{Now: func() time.Time { return now }}
	first := s.Sample(context.Background())

	ticks[0] += 200 // wraps: 200 ticks later, 2 s of CPU
	now = now.Add(10 * time.Second)
	second := s.Sample(context.Background())
	if d := second.CPUSeconds - first.CPUSeconds; d < 1.999 || d > 2.001 {
		t.Fatalf("busy went up %v s over the wrap, want 2", d)
	}
	if first.HaveRate || !second.HaveRate {
		t.Fatalf("rate: first %v, second %v", first.HaveRate, second.HaveRate)
	}
	if second.NanoCores != 200_000_000 { // 2 s over 10 s: 0.2 cores
		t.Fatalf("nanocores %d", second.NanoCores)
	}
}

func TestParsePmset(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		want *Battery
	}{
		"charging": {"Now drawing from 'AC Power'\n -InternalBattery-0 (id=21889123)\t87%; charging; 0:42 remaining present: true",
			&Battery{Percent: 87, External: true, Charging: true}},
		"full": {"Now drawing from 'AC Power'\n -InternalBattery-0 (id=21889123)\t100%; charged; 0:00 remaining present: true",
			&Battery{Percent: 100, External: true}},
		"on battery": {"Now drawing from 'Battery Power'\n -InternalBattery-0 (id=21889123)\t54%; discharging; 4:10 remaining present: true",
			&Battery{Percent: 54}},
		"desktop": {"Now drawing from 'AC Power'", nil},
	} {
		got, err := ParsePmset(tc.out)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}

func pages(running bool) (*Pages, *Reconciles) {
	recs := &Reconciles{Now: func() time.Time { return time.Unix(2000, 0) }}
	start := time.Unix(1500, 0)
	return &Pages{
		NodeName: "mac-test", Version: "v1.2.3", Start: start,
		Facts:      Facts{MacOSVersion: "26.6.2", Build: "25G1", Model: "Mac16,5", Kernel: "25.6.0"},
		Sampler:    &Sampler{},
		Reconciles: recs,
		Pod: func() (Pod, bool) {
			return Pod{Namespace: "mac-system", Name: "skiff-abc", UID: "u-1", Container: "skiff", Start: start, ContainerStart: start}, running
		},
	}, recs
}

// /metrics/resource is what metrics-server reads: the kubelet's names,
// samples with timestamps, and the pod's series only while it runs.
func TestResourceMetrics(t *testing.T) {
	onMac(t)
	p, _ := pages(true)
	h := p.Handlers()["/metrics/resource"]
	resp, body := get(t, h, "/metrics/resource")
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content type %q", ct)
	}
	fams := parse(t, body)
	for _, name := range []string{"node_cpu_usage_seconds_total", "node_memory_working_set_bytes",
		"container_cpu_usage_seconds_total", "container_memory_working_set_bytes", "container_start_time_seconds",
		"pod_cpu_usage_seconds_total", "pod_memory_working_set_bytes"} {
		f := fams[name]
		if f == nil {
			t.Fatalf("no %s in\n%s", name, body)
		}
		if f.GetMetric()[0].TimestampMs == nil {
			t.Errorf("%s has no timestamp; metrics-server needs one", name)
		}
	}
	if c := fams["container_cpu_usage_seconds_total"].GetMetric()[0]; label(c, "pod") != "skiff-abc" || label(c, "namespace") != "mac-system" || label(c, "container") != "skiff" {
		t.Errorf("container labels %v", c.GetLabel())
	}
	if f := fams["resource_scrape_error"]; f == nil || value(f, 0) != 0 {
		t.Errorf("resource_scrape_error: %v", f)
	}

	p, _ = pages(false)
	_, body = get(t, p.Handlers()["/metrics/resource"], "/metrics/resource")
	fams = parse(t, body)
	if fams["container_cpu_usage_seconds_total"] != nil || fams["pod_memory_working_set_bytes"] != nil {
		t.Error("pod series without a running pod")
	}
	if fams["node_cpu_usage_seconds_total"] == nil {
		t.Error("node series missing without a pod")
	}
}

func TestMetricsPage(t *testing.T) {
	onMac(t)
	p, recs := pages(true)
	recs.Observe("MacFile", "a", "Applied")
	recs.Observe("MacFile", "b", "Failed")
	recs.Observe("MacFile", "b", "Failed")
	recs.Observe("HomebrewCask", "c", "Applied")
	recs.Forget("HomebrewCask", "c")

	_, body := get(t, p.Handlers()["/metrics"], "/metrics")
	fams := parse(t, body)
	for _, name := range []string{"skiff_build_info", "skiff_mac_info", "skiff_mac_cpu_seconds_total", "skiff_mac_memory_total_bytes",
		"skiff_mac_memory_used_bytes", "skiff_mac_filesystem_size_bytes", "skiff_mac_filesystem_avail_bytes", "skiff_mac_load",
		"skiff_mac_boot_time_seconds", "process_cpu_seconds_total", "skiff_reconciler_running"} {
		if fams[name] == nil {
			t.Errorf("no %s", name)
		}
	}
	if fams["skiff_mac_read_error"] != nil {
		t.Errorf("read errors:\n%s", body)
	}
	if m := fams["skiff_mac_info"].GetMetric()[0]; label(m, "macos_version") != "26.6.2" || label(m, "model") != "Mac16,5" {
		t.Errorf("mac info labels %v", m.GetLabel())
	}
	if v := label(fams["skiff_build_info"].GetMetric()[0], "version"); v != "v1.2.3" {
		t.Errorf("version %q", v)
	}

	// Two MacFiles (one Applied, one Failed); the cask is forgotten.
	res := map[string]float64{}
	for _, m := range fams["skiff_resources"].GetMetric() {
		res[label(m, "kind")+"/"+label(m, "phase")] = m.GetGauge().GetValue()
	}
	if len(res) != 2 || res["MacFile/Applied"] != 1 || res["MacFile/Failed"] != 1 {
		t.Errorf("skiff_resources %v", res)
	}
	tot := map[string]float64{}
	for _, m := range fams["skiff_reconciles_total"].GetMetric() {
		tot[label(m, "kind")+"/"+label(m, "phase")] = m.GetCounter().GetValue()
	}
	if tot["MacFile/Failed"] != 2 || tot["MacFile/Applied"] != 1 || tot["HomebrewCask/Applied"] != 1 {
		t.Errorf("skiff_reconciles_total %v", tot)
	}
	if f := fams["skiff_last_applied_timestamp_seconds"]; f == nil || len(f.GetMetric()) != 2 || value(f, 0) != 2000 {
		t.Errorf("last applied: %v", f)
	}
}

func TestStatsSummary(t *testing.T) {
	onMac(t)
	p, _ := pages(true)
	resp, body := get(t, p.Handlers()["/stats/summary"], "/stats/summary")
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	var s summary
	if err := json.Unmarshal([]byte(body), &s); err != nil {
		t.Fatal(err)
	}
	n := s.Node
	if n.NodeName != "mac-test" || n.CPU == nil || n.Memory == nil || n.Fs == nil || n.StartTime == "" {
		t.Fatalf("node %+v", n)
	}
	if *n.Memory.WorkingSetBytes == 0 || *n.Memory.AvailableBytes == 0 || *n.Fs.CapacityBytes == 0 {
		t.Errorf("node numbers %s", body)
	}
	if len(s.Pods) != 1 || s.Pods[0].PodRef.UID != "u-1" || len(s.Pods[0].Containers) != 1 || s.Pods[0].Containers[0].Name != "skiff" {
		t.Fatalf("pods %s", body)
	}

	p, _ = pages(false)
	_, body = get(t, p.Handlers()["/stats/summary"], "/stats/summary")
	if !strings.Contains(body, `"pods":[]`) {
		t.Errorf("without a pod: %s", body)
	}
}

func TestEscape(t *testing.T) {
	pg := &page{}
	pg.one("x", "gauge", "h", 1, "l", "a\"b\\c\nd")
	fams := parse(t, pg.b.String())
	if got := label(fams["x"].GetMetric()[0], "l"); got != "a\"b\\c\nd" {
		t.Errorf("label round trip: %q", got)
	}
}
