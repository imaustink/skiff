package pods

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
)

const img = "ghcr.io/imaustink/skiff"

func pod(name, image string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "mac-system", UID: types.UID("uid-" + name)},
		Spec:       corev1.PodSpec{NodeName: "mac-test", Containers: []corev1.Container{{Name: ContainerName, Image: image}}},
	}
}

type harness struct {
	t       *testing.T
	client  *fake.Clientset
	m       *Manager
	runs    atomic.Int32
	running atomic.Int32
	fail    atomic.Bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func start(t *testing.T, objs ...*corev1.Pod) *harness {
	h := &harness{t: t, done: make(chan struct{})}
	h.client = fake.NewSimpleClientset()
	for _, p := range objs {
		if _, err := h.client.CoreV1().Pods(p.Namespace).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	h.m = New(Config{
		Client: h.client, NodeName: "mac-test", NodeIP: "192.0.2.10", Namespace: "mac-system",
		Image: img, Version: "abc123", Recorder: record.NewFakeRecorder(100),
		BackoffMin: 50 * time.Millisecond, BackoffMax: 100 * time.Millisecond,
		Run: func(ctx context.Context, ready func()) error {
			h.runs.Add(1)
			if h.fail.Load() {
				return errors.New("boom")
			}
			h.running.Add(1)
			defer h.running.Add(-1)
			ready()
			<-ctx.Done()
			return nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { defer close(h.done); _ = h.m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-h.done })
	return h
}

func (h *harness) get(name string) *corev1.Pod {
	p, err := h.client.CoreV1().Pods("mac-system").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *harness) eventually(what string, ok func() bool) {
	h.t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", what)
}

func ready(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func TestRunsSkiffPod(t *testing.T) {
	h := start(t, pod("skiff-a", img+":v1"))
	h.eventually("ready", func() bool { return ready(h.get("skiff-a")) })
	p := h.get("skiff-a")
	cs := p.Status.ContainerStatuses[0]
	if p.Status.Phase != corev1.PodRunning || cs.ImageID != "skiff://abc123" || cs.State.Running == nil || p.Status.PodIP != "192.0.2.10" {
		t.Fatalf("status %+v", p.Status)
	}
	if h.running.Load() != 1 {
		t.Fatal("reconciler not running")
	}
	if ns, name, ok := h.m.Running(); !ok || ns != "mac-system" || name != "skiff-a" {
		t.Fatalf("Running() = %s %s %v", ns, name, ok)
	}
}

func TestRefusesOtherPods(t *testing.T) {
	other := pod("nginx", "nginx:latest")
	other.Spec.Containers[0].Name = "nginx"
	cmd := pod("skiff-cmd", img)
	cmd.Spec.Containers[0].Command = []string{"/bin/sh"}
	elsewhere := pod("skiff-x", img)
	elsewhere.Namespace = "default"
	h := start(t, other, cmd, elsewhere)
	for _, p := range []*corev1.Pod{other, cmd, elsewhere} {
		h.eventually(p.Name+" failed", func() bool {
			got, err := h.client.CoreV1().Pods(p.Namespace).Get(context.Background(), p.Name, metav1.GetOptions{})
			return err == nil && got.Status.Phase == corev1.PodFailed && got.Status.Reason == "Refused"
		})
	}
	if h.runs.Load() != 0 {
		t.Fatal("ran a refused pod")
	}
}

func TestDeleteStops(t *testing.T) {
	h := start(t, pod("skiff-a", img))
	h.eventually("running", func() bool { return h.running.Load() == 1 })
	if err := h.client.CoreV1().Pods("mac-system").Delete(context.Background(), "skiff-a", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.running.Load() == 0 })
	if _, _, ok := h.m.Running(); ok {
		t.Fatal("still reports a pod")
	}
}

func TestTerminatingPodIsStoppedAndRemoved(t *testing.T) {
	p := pod("skiff-a", img)
	h := start(t, p)
	h.eventually("running", func() bool { return h.running.Load() == 1 })
	cur := h.get("skiff-a")
	ts := metav1.Now()
	cur.DeletionTimestamp = &ts
	if _, err := h.client.CoreV1().Pods("mac-system").Update(context.Background(), cur, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped and removed", func() bool {
		_, err := h.client.CoreV1().Pods("mac-system").Get(context.Background(), "skiff-a", metav1.GetOptions{})
		return h.running.Load() == 0 && err != nil
	})
}

func TestCrashRestarts(t *testing.T) {
	h := start(t)
	h.fail.Store(true)
	if _, err := h.client.CoreV1().Pods("mac-system").Create(context.Background(), pod("skiff-a", img), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.eventually("a restart recorded", func() bool {
		p := h.get("skiff-a")
		return len(p.Status.ContainerStatuses) == 1 && p.Status.ContainerStatuses[0].RestartCount >= 1 &&
			p.Status.ContainerStatuses[0].LastTerminationState.Terminated != nil
	})
	h.fail.Store(false)
	h.eventually("ready after recovering", func() bool { return ready(h.get("skiff-a")) && h.running.Load() == 1 })
}

func TestOnePodPerMac(t *testing.T) {
	h := start(t, pod("skiff-a", img))
	h.eventually("running", func() bool { return h.running.Load() == 1 })
	if _, err := h.client.CoreV1().Pods("mac-system").Create(context.Background(), pod("skiff-b", img), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.eventually("second refused", func() bool {
		p := h.get("skiff-b")
		return p.Status.Phase == corev1.PodFailed && p.Status.Reason == "Duplicate"
	})
	if h.runs.Load() != 1 {
		t.Fatalf("ran %d times", h.runs.Load())
	}
}

// A pod that was running when skiff itself restarted keeps its start time,
// and the restart counts.
func TestCarriesOnAfterSkiffRestart(t *testing.T) {
	p := pod("skiff-a", img)
	started := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	p.Status = corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &started, ContainerStatuses: []corev1.ContainerStatus{{
		Name: ContainerName, RestartCount: 2, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: started}},
	}}}
	h := start(t, p)
	h.eventually("ready", func() bool { return ready(h.get("skiff-a")) })
	got := h.get("skiff-a").Status
	if !got.StartTime.Equal(&started) || got.ContainerStatuses[0].RestartCount != 3 {
		t.Fatalf("start %v restarts %d", got.StartTime, got.ContainerStatuses[0].RestartCount)
	}
}

func TestRepository(t *testing.T) {
	for in, want := range map[string]string{
		"ghcr.io/imaustink/skiff":             img,
		"ghcr.io/imaustink/skiff:v1":          img,
		"ghcr.io/imaustink/skiff@sha256:abcd": img,
		"localhost:5001/skiff":                "localhost:5001/skiff",
		"localhost:5001/skiff:v2":             "localhost:5001/skiff",
	} {
		if got := repository(in); got != want {
			t.Errorf("repository(%q) = %q", in, got)
		}
	}
}

// Once the pod is steady, its status isn't written again: a write that
// echoes back as an update must compare equal.
func TestStatusSettles(t *testing.T) {
	h := start(t, pod("skiff-a", img))
	h.eventually("ready", func() bool { return ready(h.get("skiff-a")) })
	count := func() int {
		n := 0
		for _, a := range h.client.Actions() {
			if a.GetVerb() == "update" && a.GetSubresource() == "status" {
				n++
			}
		}
		return n
	}
	time.Sleep(200 * time.Millisecond)
	before := count()
	time.Sleep(500 * time.Millisecond)
	if after := count(); after != before {
		t.Fatalf("status written %d more times while steady", after-before)
	}
}
