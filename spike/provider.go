package main

// A mock provider: pods "run" in memory and write a log line every few
// seconds. Enough to exercise lifecycle, status, logs and the namespace guard
// against a real API server, without touching launchd.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/errdefs"
	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type mockPod struct {
	pod  *corev1.Pod
	logs map[string]*bytes.Buffer
	stop context.CancelFunc
}

type mockProvider struct {
	mu        sync.Mutex
	pods      map[string]*mockPod
	notify    func(*corev1.Pod)
	client    kubernetes.Interface
	namespace string
}

func newMockProvider(client kubernetes.Interface, namespace string) *mockProvider {
	return &mockProvider{pods: map[string]*mockPod{}, client: client, namespace: namespace, notify: func(*corev1.Pod) {}}
}

func key(ns, name string) string { return ns + "/" + name }

func (p *mockProvider) CreatePod(ctx context.Context, pod *corev1.Pod) error {
	pod = pod.DeepCopy()
	now := metav1.Now()
	mp := &mockPod{pod: pod, logs: map[string]*bytes.Buffer{}}

	// Second layer behind the admission policy.
	if pod.Namespace != p.namespace {
		pod.Status = corev1.PodStatus{
			Phase: corev1.PodFailed, Reason: "NotAllowed",
			Message: fmt.Sprintf("only pods in %s run on this node", p.namespace),
		}
		p.store(mp)
		return nil
	}

	// Resolve env from Secrets/ConfigMaps by GET, with the node's own identity.
	// The Node authorizer allows exactly the objects this pod references, so no
	// list/watch RBAC (and no cluster-wide Secret informer) is needed.
	env := map[string]string{}
	var resolveErr error
	for _, c := range pod.Spec.Containers {
		for _, e := range c.Env {
			v, err := p.resolveEnv(ctx, pod.Namespace, e)
			if err != nil {
				resolveErr = err
				break
			}
			env[e.Name] = v
		}
	}

	runCtx, cancel := context.WithCancel(context.Background())
	mp.stop = cancel
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &now, HostIP: pod.Status.HostIP}
	if resolveErr != nil {
		pod.Status.Phase = corev1.PodFailed
		pod.Status.Reason = "CreateContainerConfigError"
		pod.Status.Message = resolveErr.Error()
	} else {
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
			{Type: corev1.PodInitialized, Status: corev1.ConditionTrue},
			{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
		}
	}
	for _, c := range pod.Spec.Containers {
		buf := &bytes.Buffer{}
		mp.logs[c.Name] = buf
		fmt.Fprintf(buf, "%s started %v env=%v\n", now.Format(time.RFC3339), c.Command, redact(env))
		st := corev1.ContainerStatus{Name: c.Name, Image: c.Image, ImageID: "mock://" + c.Image, Ready: resolveErr == nil, ContainerID: "mock://" + string(pod.UID) + "/" + c.Name}
		if resolveErr == nil {
			st.State.Running = &corev1.ContainerStateRunning{StartedAt: now}
		} else {
			st.State.Waiting = &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError", Message: resolveErr.Error()}
		}
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, st)
	}
	p.store(mp)

	if resolveErr == nil {
		go func() {
			t := time.NewTicker(5 * time.Second)
			defer t.Stop()
			for n := 1; ; n++ {
				select {
				case <-runCtx.Done():
					return
				case ts := <-t.C:
					p.mu.Lock()
					for _, b := range mp.logs {
						fmt.Fprintf(b, "%s tick %d\n", ts.Format(time.RFC3339), n)
					}
					p.mu.Unlock()
				}
			}
		}()
	}
	return nil
}

func (p *mockProvider) resolveEnv(ctx context.Context, ns string, e corev1.EnvVar) (string, error) {
	if e.ValueFrom == nil {
		return e.Value, nil
	}
	switch {
	case e.ValueFrom.SecretKeyRef != nil:
		r := e.ValueFrom.SecretKeyRef
		s, err := p.client.CoreV1().Secrets(ns).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("secret %s: %w", r.Name, err)
		}
		return string(s.Data[r.Key]), nil
	case e.ValueFrom.ConfigMapKeyRef != nil:
		r := e.ValueFrom.ConfigMapKeyRef
		cm, err := p.client.CoreV1().ConfigMaps(ns).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("configmap %s: %w", r.Name, err)
		}
		return cm.Data[r.Key], nil
	}
	return "", nil // fieldRef etc.: out of scope for the spike
}

func redact(env map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range env {
		if strings.Contains(strings.ToLower(k), "secret") {
			v = fmt.Sprintf("<%d bytes>", len(v))
		}
		out[k] = v
	}
	return out
}

func (p *mockProvider) store(mp *mockPod) {
	p.mu.Lock()
	p.pods[key(mp.pod.Namespace, mp.pod.Name)] = mp
	cb, pod := p.notify, mp.pod.DeepCopy()
	p.mu.Unlock()
	cb(pod)
}

func (p *mockProvider) UpdatePod(ctx context.Context, pod *corev1.Pod) error { return nil }

func (p *mockProvider) DeletePod(ctx context.Context, pod *corev1.Pod) error {
	p.mu.Lock()
	mp, ok := p.pods[key(pod.Namespace, pod.Name)]
	if ok {
		delete(p.pods, key(pod.Namespace, pod.Name))
	}
	cb := p.notify
	p.mu.Unlock()
	if !ok {
		return errdefs.NotFound("pod not found")
	}
	if mp.stop != nil {
		mp.stop()
	}
	done := mp.pod.DeepCopy()
	now := metav1.Now()
	done.Status.Phase = corev1.PodSucceeded
	for i := range done.Status.ContainerStatuses {
		done.Status.ContainerStatuses[i].Ready = false
		done.Status.ContainerStatuses[i].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", FinishedAt: now}}
	}
	cb(done)
	return nil
}

func (p *mockProvider) GetPod(ctx context.Context, ns, name string) (*corev1.Pod, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mp, ok := p.pods[key(ns, name)]
	if !ok {
		return nil, errdefs.NotFound("pod not found")
	}
	return mp.pod.DeepCopy(), nil
}

func (p *mockProvider) GetPodStatus(ctx context.Context, ns, name string) (*corev1.PodStatus, error) {
	pod, err := p.GetPod(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	return &pod.Status, nil
}

func (p *mockProvider) GetPods(ctx context.Context) ([]*corev1.Pod, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*corev1.Pod
	for _, mp := range p.pods {
		out = append(out, mp.pod.DeepCopy())
	}
	return out, nil
}

func (p *mockProvider) NotifyPods(ctx context.Context, cb func(*corev1.Pod)) {
	p.mu.Lock()
	p.notify = cb
	p.mu.Unlock()
}

func (p *mockProvider) GetContainerLogs(ctx context.Context, ns, pod, ctr string, opts api.ContainerLogOpts) (io.ReadCloser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	mp, ok := p.pods[key(ns, pod)]
	if !ok {
		return nil, errdefs.NotFound("pod not found")
	}
	b, ok := mp.logs[ctr]
	if !ok {
		return nil, errdefs.NotFound("container not found")
	}
	lines := strings.SplitAfter(b.String(), "\n")
	if opts.Tail > 0 && opts.Tail < len(lines) {
		lines = lines[len(lines)-opts.Tail-1:]
	}
	return io.NopCloser(strings.NewReader(strings.Join(lines, ""))), nil
}
