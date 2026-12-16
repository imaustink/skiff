// Package pods runs the pods the scheduler binds to this Mac. There is only
// one kind skiff runs: the skiff reconciler itself, from skiff's DaemonSet.
// A pod that is anything else is refused (Failed), never run: nothing in
// the cluster can start a process on a Mac. exec and attach don't exist.
//
// The reconciler runs inside this process. The pod's status follows it:
// Running once started, Ready once its caches have synced, restarts when it
// stops with an error. Deleting the pod stops it, so descheduling skiff
// from a Mac (a DaemonSet selector, deleting the DaemonSet) stops it
// managing that Mac.
package pods

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/virtual-kubelet/virtual-kubelet/log"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
)

// Runner runs the reconciler until ctx ends or it fails. It calls ready
// once it is serving (its caches have synced).
type Runner func(ctx context.Context, ready func()) error

type Config struct {
	Client    kubernetes.Interface
	NodeName  string
	NodeIP    string
	Namespace string
	// Image is the repository a skiff pod's image must be from, such as
	// ghcr.io/imaustink/skiff. Its tag is only a label for now: this Mac
	// runs the skiff it has, and reports that version as the image ID.
	Image   string
	Version string
	Run     Runner
	// Recorder, if nil, writes Events through Client.
	Recorder record.EventRecorder
	// Backoff after the reconciler fails: doubles from Min to Max.
	BackoffMin, BackoffMax time.Duration
}

// ContainerName is the one container a skiff pod has.
const ContainerName = "skiff"

// Manager runs the skiff pod bound to this Mac.
type Manager struct {
	cfg    Config
	lister listersv1.PodLister
	queue  chan string

	mu  sync.Mutex
	cur *running // the skiff pod this Mac runs, if any
}

type running struct {
	uid       types.UID
	ns, name  string
	image     string
	cancel    context.CancelFunc
	done      chan struct{}
	started   metav1.Time // this run of the reconciler
	podStart  metav1.Time
	ready     bool
	restarts  int32
	waiting   string // CrashLoopBackOff while backing off
	lastError string
	lastAt    metav1.Time
	stopped   bool
}

func New(cfg Config) *Manager {
	if cfg.BackoffMin == 0 {
		cfg.BackoffMin = 10 * time.Second
	}
	if cfg.BackoffMax == 0 {
		cfg.BackoffMax = 5 * time.Minute
	}
	return &Manager{cfg: cfg, queue: make(chan string, 64)}
}

// Running reports the pod this Mac runs: namespace, name, ok.
func (m *Manager) Running() (string, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cur == nil || m.cur.stopped {
		return "", "", false
	}
	return m.cur.ns, m.cur.name, true
}

// Info is the skiff pod this Mac runs, for its metrics.
type Info struct {
	Namespace, Name string
	UID             types.UID
	Start           time.Time // the pod's
	ContainerStart  time.Time // this run of the reconciler
}

// Info reports the pod this Mac runs, if any.
func (m *Manager) Info() (Info, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cur == nil || m.cur.stopped {
		return Info{}, false
	}
	return Info{Namespace: m.cur.ns, Name: m.cur.name, UID: m.cur.uid,
		Start: m.cur.podStart.Time, ContainerStart: m.cur.started.Time}, true
}

// Run watches the pods bound to this Mac until ctx ends, then stops the
// reconciler.
func (m *Manager) Run(ctx context.Context) error {
	if m.cfg.Recorder == nil {
		b := record.NewBroadcaster()
		b.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: m.cfg.Client.CoreV1().Events("")})
		defer b.Shutdown()
		m.cfg.Recorder = b.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "skiff", Host: m.cfg.NodeName})
	}
	f := informers.NewSharedInformerFactoryWithOptions(m.cfg.Client, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", m.cfg.NodeName).String()
		}))
	inf := f.Core().V1().Pods()
	m.lister = inf.Lister()
	enqueue := func(o any) {
		if k, err := cache.DeletionHandlingMetaNamespaceKeyFunc(o); err == nil {
			m.enqueue(k)
		}
	}
	if _, err := inf.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: enqueue, UpdateFunc: func(_, o any) { enqueue(o) }, DeleteFunc: enqueue,
	}); err != nil {
		return err
	}
	f.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), inf.Informer().HasSynced) {
		return ctx.Err()
	}
	defer m.stopAll()
	for {
		select {
		case <-ctx.Done():
			return nil
		case k := <-m.queue:
			if err := m.sync(ctx, k); err != nil {
				log.G(ctx).Warnf("pod %s: %v", k, err)
				go func() {
					select {
					case <-ctx.Done():
					case <-time.After(5 * time.Second):
						m.enqueue(k)
					}
				}()
			}
		}
	}
}

func (m *Manager) enqueue(k string) {
	select {
	case m.queue <- k:
	default:
		go func() { m.queue <- k }()
	}
}

// Check says why a pod is not one this Mac runs, or "" if it is.
func (m *Manager) Check(p *corev1.Pod) string {
	switch {
	case p.Namespace != m.cfg.Namespace:
		return fmt.Sprintf("skiff runs only its own pod, in %s", m.cfg.Namespace)
	case len(p.Spec.Containers) != 1 || len(p.Spec.InitContainers) != 0 || len(p.Spec.EphemeralContainers) != 0:
		return "a skiff pod has exactly one container and no others"
	}
	c := p.Spec.Containers[0]
	switch {
	case repository(c.Image) != m.cfg.Image:
		return fmt.Sprintf("skiff runs only %s, not %s", m.cfg.Image, c.Image)
	case c.Name != ContainerName:
		return fmt.Sprintf("a skiff pod's container is named %q", ContainerName)
	case len(c.Command) != 0 || len(c.Args) != 0:
		return "a skiff pod has no command or args: the Mac runs the skiff it has"
	}
	return ""
}

// repository is an image reference without its tag or digest.
func repository(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image
}

func (m *Manager) sync(ctx context.Context, key string) error {
	ns, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return nil
	}
	p, err := m.lister.Pods(ns).Get(name)
	if apierrors.IsNotFound(err) {
		m.stopIf(func(r *running) bool { return r.ns == ns && r.name == name })
		return nil
	} else if err != nil {
		return err
	}

	if p.DeletionTimestamp != nil {
		m.stopIf(func(r *running) bool { return r.uid == p.UID })
		// Nothing of the pod is left on the Mac: let it go.
		zero := int64(0)
		err := m.cfg.Client.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{
			GracePeriodSeconds: &zero, Preconditions: &metav1.Preconditions{UID: &p.UID},
		})
		if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
			return nil
		}
		return err
	}
	if p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
		m.stopIf(func(r *running) bool { return r.uid == p.UID })
		return nil
	}

	if why := m.Check(p); why != "" {
		m.cfg.Recorder.Event(p, corev1.EventTypeWarning, "Refused", why)
		return m.fail(ctx, p, "Refused", why)
	}

	m.mu.Lock()
	cur := m.cur
	if cur != nil && cur.stopped {
		cur = nil
	}
	if cur != nil && cur.uid != p.UID {
		m.mu.Unlock()
		why := fmt.Sprintf("this Mac already runs skiff as %s/%s", cur.ns, cur.name)
		m.cfg.Recorder.Event(p, corev1.EventTypeWarning, "Duplicate", why)
		return m.fail(ctx, p, "Duplicate", why)
	}
	if cur == nil {
		cur = m.start(ctx, p)
	}
	st := m.status(cur, p)
	m.mu.Unlock()
	return m.writeStatus(ctx, p, st)
}

// start runs the reconciler for p. m.mu is held.
func (m *Manager) start(ctx context.Context, p *corev1.Pod) *running {
	rctx, cancel := context.WithCancel(ctx)
	t := now()
	r := &running{uid: p.UID, ns: p.Namespace, name: p.Name, image: p.Spec.Containers[0].Image,
		cancel: cancel, done: make(chan struct{}), podStart: t, started: t}
	// skiff itself restarted (an update, a reboot): the pod carries on, and
	// that counts as a restart of its container.
	if p.Status.StartTime != nil {
		r.podStart = *p.Status.StartTime
	}
	for _, cs := range p.Status.ContainerStatuses {
		if cs.Name == ContainerName && cs.State.Running != nil {
			r.restarts = cs.RestartCount + 1
			r.lastError = "skiff restarted"
			r.lastAt = t
		} else if cs.Name == ContainerName {
			r.restarts = cs.RestartCount
		}
	}
	m.cur = r
	key := p.Namespace + "/" + p.Name
	m.cfg.Recorder.Eventf(p, corev1.EventTypeNormal, "Started", "Started skiff %s on %s", m.cfg.Version, m.cfg.NodeName)
	log.G(ctx).Infof("running skiff pod %s", key)
	go func() {
		defer close(r.done)
		backoff := m.cfg.BackoffMin
		for {
			err := m.cfg.Run(rctx, func() {
				m.mu.Lock()
				r.ready = true
				m.mu.Unlock()
				m.enqueue(key)
			})
			if rctx.Err() != nil {
				return
			}
			if err == nil {
				err = errors.New("stopped")
			}
			m.mu.Lock()
			r.ready = false
			r.restarts++
			r.lastError = err.Error()
			r.lastAt = now()
			r.waiting = "CrashLoopBackOff"
			m.mu.Unlock()
			log.G(ctx).Errorf("skiff reconciler stopped: %v; restarting in %s", err, backoff)
			if p, err := m.lister.Pods(r.ns).Get(r.name); err == nil {
				m.cfg.Recorder.Eventf(p, corev1.EventTypeWarning, "BackOff", "Reconciler stopped: %v; restarting in %s", r.lastError, backoff)
			}
			m.enqueue(key)
			select {
			case <-rctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff *= 2; backoff > m.cfg.BackoffMax {
				backoff = m.cfg.BackoffMax
			}
			m.mu.Lock()
			r.waiting = ""
			r.started = now()
			m.mu.Unlock()
			m.enqueue(key)
		}
	}()
	return r
}

// stopIf stops the reconciler if it runs for a pod that match says is
// going, and waits for it.
func (m *Manager) stopIf(match func(*running) bool) {
	m.mu.Lock()
	r := m.cur
	if r == nil || r.stopped || !match(r) {
		m.mu.Unlock()
		return
	}
	r.stopped = true
	m.mu.Unlock()
	r.cancel()
	<-r.done
	log.L.Infof("stopped skiff pod %s/%s", r.ns, r.name)
}

// now is the time to the second, as the API server keeps it, so a status
// read back compares equal to the one written.
func now() metav1.Time { return metav1.NewTime(time.Now().Truncate(time.Second)) }

func (m *Manager) stopAll() { m.stopIf(func(*running) bool { return true }) }

// status is the PodStatus for p as r runs it. m.mu is held.
func (m *Manager) status(r *running, p *corev1.Pod) corev1.PodStatus {
	cond := func(t corev1.PodConditionType, ok bool) corev1.PodCondition {
		s := corev1.ConditionFalse
		if ok {
			s = corev1.ConditionTrue
		}
		c := corev1.PodCondition{Type: t, Status: s, LastTransitionTime: r.podStart}
		for _, old := range p.Status.Conditions {
			if old.Type == t && old.Status == s {
				c.LastTransitionTime = old.LastTransitionTime
			}
		}
		return c
	}
	cs := corev1.ContainerStatus{
		Name: ContainerName, Image: r.image, ImageID: "skiff://" + m.cfg.Version,
		Ready: r.ready, RestartCount: r.restarts,
	}
	started := r.waiting == ""
	cs.Started = &started
	if started {
		cs.State.Running = &corev1.ContainerStateRunning{StartedAt: r.started}
	} else {
		cs.State.Waiting = &corev1.ContainerStateWaiting{Reason: r.waiting, Message: r.lastError}
	}
	if r.lastError != "" {
		cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{
			ExitCode: 1, Reason: "Error", Message: r.lastError, FinishedAt: r.lastAt,
		}
	}
	return corev1.PodStatus{
		Phase: corev1.PodRunning,
		Conditions: []corev1.PodCondition{
			cond(corev1.PodScheduled, true), cond(corev1.PodInitialized, true),
			cond(corev1.ContainersReady, r.ready), cond(corev1.PodReady, r.ready),
		},
		HostIP: m.cfg.NodeIP, HostIPs: []corev1.HostIP{{IP: m.cfg.NodeIP}},
		PodIP: m.cfg.NodeIP, PodIPs: []corev1.PodIP{{IP: m.cfg.NodeIP}},
		StartTime:         &r.podStart,
		ContainerStatuses: []corev1.ContainerStatus{cs},
		QOSClass:          corev1.PodQOSBestEffort,
	}
}

func (m *Manager) fail(ctx context.Context, p *corev1.Pod, reason, msg string) error {
	return m.writeStatus(ctx, p, corev1.PodStatus{
		Phase: corev1.PodFailed, Reason: reason, Message: msg,
		HostIP: m.cfg.NodeIP, QOSClass: corev1.PodQOSBestEffort,
	})
}

// writeStatus sets p's status if it differs from what it has.
func (m *Manager) writeStatus(ctx context.Context, p *corev1.Pod, st corev1.PodStatus) error {
	if same(p.Status, st) {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur, err := m.cfg.Client.CoreV1().Pods(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if cur.UID != p.UID {
			return nil
		}
		cur.Status = st
		_, err = m.cfg.Client.CoreV1().Pods(p.Namespace).UpdateStatus(ctx, cur, metav1.UpdateOptions{})
		return err
	})
}

// same compares the parts of a status skiff sets.
func same(a, b corev1.PodStatus) bool {
	if a.Phase != b.Phase || a.Reason != b.Reason || a.Message != b.Message || len(a.Conditions) != len(b.Conditions) ||
		len(a.ContainerStatuses) != len(b.ContainerStatuses) || a.PodIP != b.PodIP {
		return false
	}
	for i := range a.Conditions {
		if a.Conditions[i].Type != b.Conditions[i].Type || a.Conditions[i].Status != b.Conditions[i].Status {
			return false
		}
	}
	for i := range a.ContainerStatuses {
		x, y := a.ContainerStatuses[i], b.ContainerStatuses[i]
		if x.Ready != y.Ready || x.RestartCount != y.RestartCount || x.ImageID != y.ImageID || x.Image != y.Image ||
			(x.State.Running == nil) != (y.State.Running == nil) || (x.State.Waiting == nil) != (y.State.Waiting == nil) ||
			(x.State.Running != nil && !x.State.Running.StartedAt.Equal(&y.State.Running.StartedAt)) {
			return false
		}
	}
	return true
}
