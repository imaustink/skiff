// Package controller watches skiff's resources and hands each one that
// selects this Mac to its reconciler.
//
// One worker, on purpose: Homebrew cannot run twice at once, launchctl and
// defaults are not worth racing, and a Mac has the time. Resources are taken
// in their kind's order (taps before formulae, formulae before services), so
// a pass applied from scratch mostly lands in one go; anything that still
// fails for want of something else is retried with backoff.
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/reconcile"
	"github.com/virtual-kubelet/virtual-kubelet/log"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

type Config struct {
	Client    kubernetes.Interface
	Dynamic   dynamic.Interface
	NodeName  string
	Namespace string
	StateDir  string
	Root      string // dev mode
	// Disabled kinds are reported as Disabled and never applied.
	Disabled map[string]bool
	// Resync re-applies everything this often, to correct drift.
	Resync time.Duration
	// OnSynced, if set, is called once the caches have synced: the
	// reconciler is serving (the skiff pod's Ready).
	OnSynced func()
	// Observe, if set, hears every outcome reported for a resource, and
	// Forget when one is gone or no longer selects this Mac (metrics).
	Observe func(kind, name, phase string)
	Forget  func(kind, name string)
}

type Controller struct {
	cfg   Config
	recs  map[string]reconcile.Reconciler
	kinds map[string]v1alpha1.KindInfo
	inf   map[string]cache.SharedIndexInformer

	mu         sync.Mutex
	nodeLabels labels.Set
	dirty      map[string]bool
	retryAt    map[string]time.Time
	backoff    map[string]time.Duration
	sent       map[string]string // last status written, per key
	wake       chan struct{}

	ledger *ledger
}

func New(cfg Config) (*Controller, error) {
	if cfg.Resync == 0 {
		cfg.Resync = 15 * time.Minute
	}
	c := &Controller{
		cfg: cfg, recs: map[string]reconcile.Reconciler{}, kinds: map[string]v1alpha1.KindInfo{},
		inf: map[string]cache.SharedIndexInformer{}, dirty: map[string]bool{}, retryAt: map[string]time.Time{},
		backoff: map[string]time.Duration{}, sent: map[string]string{}, wake: make(chan struct{}, 1),
	}
	for _, r := range reconcile.All() {
		c.recs[r.Kind()] = r
	}
	for _, k := range v1alpha1.Kinds {
		if c.recs[k.Kind] == nil {
			return nil, fmt.Errorf("no reconciler for %s", k.Kind)
		}
		c.kinds[k.Kind] = k
	}
	l, err := loadLedger(filepath.Join(cfg.StateDir, "ledger.json"))
	if err != nil {
		return nil, err
	}
	c.ledger = l
	return c, nil
}

func key(kind, name string) string { return kind + "/" + name }

func split(k string) (kind, name string) {
	kind, name, _ = strings.Cut(k, "/")
	return
}

func (c *Controller) mark(k string) {
	c.mu.Lock()
	c.dirty[k] = true
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Controller) markAll() {
	for kind, inf := range c.inf {
		for _, o := range inf.GetStore().List() {
			c.mark(key(kind, o.(*unstructured.Unstructured).GetName()))
		}
	}
	for _, k := range c.ledger.keys() {
		c.mark(k)
	}
}

func (c *Controller) Run(ctx context.Context) error {
	// This node's labels decide what selects it.
	nodeFactory := informers.NewSharedInformerFactoryWithOptions(c.cfg.Client, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.FieldSelector = "metadata.name=" + c.cfg.NodeName }))
	nodeInf := nodeFactory.Core().V1().Nodes().Informer()
	onNode := func(obj any) {
		n, ok := obj.(*corev1.Node)
		if !ok {
			return
		}
		c.mu.Lock()
		changed := !labels.Equals(c.nodeLabels, n.Labels)
		c.nodeLabels = labels.Set(n.Labels)
		c.mu.Unlock()
		if changed {
			c.markAll()
		}
	}
	_, _ = nodeInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: onNode, UpdateFunc: func(_, n any) { onNode(n) },
	})

	// Skip kinds whose CRD is not installed, rather than wait on them forever.
	disc := c.cfg.Client.Discovery()
	served := map[string]bool{}
	if rl, err := disc.ServerResourcesForGroupVersion(v1alpha1.GroupVersion.String()); err == nil {
		for _, r := range rl.APIResources {
			served[r.Name] = true
		}
	} else {
		log.G(ctx).Warnf("skiff CRDs not found (%v); install deploy/crds", err)
	}
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(c.cfg.Dynamic, 0, c.cfg.Namespace, nil)
	for _, k := range v1alpha1.Kinds {
		if !served[k.Plural] {
			log.G(ctx).Warnf("%s: CRD not installed; skipping", k.Kind)
			continue
		}
		kind := k.Kind
		inf := factory.ForResource(k.GVR()).Informer()
		_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(o any) { c.onObject(kind, o) },
			UpdateFunc: func(old, o any) {
				// Status writes (ours and other Macs') do not bump the
				// generation; skip them, or every report triggers a pass.
				ou, nu := old.(*unstructured.Unstructured), o.(*unstructured.Unstructured)
				if ou.GetGeneration() != nu.GetGeneration() || !labels.Equals(ou.GetLabels(), nu.GetLabels()) ||
					ou.GetDeletionTimestamp() != nu.GetDeletionTimestamp() {
					c.onObject(kind, o)
				}
			},
			DeleteFunc: func(o any) {
				if d, ok := o.(cache.DeletedFinalStateUnknown); ok {
					o = d.Obj
				}
				c.onObject(kind, o)
				// One-per-Mac: the next oldest may now win.
				if c.kinds[kind].OnePerMac {
					c.markKind(kind)
				}
			},
		})
		c.inf[kind] = inf
	}
	go nodeFactory.Start(ctx.Done())
	factory.Start(ctx.Done())
	syncs := []cache.InformerSynced{nodeInf.HasSynced}
	for _, inf := range c.inf {
		syncs = append(syncs, inf.HasSynced)
	}
	if !cache.WaitForCacheSync(ctx.Done(), syncs...) {
		return ctx.Err()
	}
	log.G(ctx).Infof("controller watching %d kinds in %s", len(c.inf), c.cfg.Namespace)
	if c.cfg.OnSynced != nil {
		c.cfg.OnSynced()
	}
	c.markAll()

	resync := time.NewTicker(c.cfg.Resync)
	defer resync.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		for {
			k, ok := c.next()
			if !ok {
				break
			}
			c.process(ctx, k)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.wake:
		case <-resync.C:
			c.markAll()
		case <-tick.C:
			now := time.Now()
			c.mu.Lock()
			for k, t := range c.retryAt {
				if now.After(t) {
					c.dirty[k] = true
					delete(c.retryAt, k)
				}
			}
			c.mu.Unlock()
		}
	}
}

func (c *Controller) onObject(kind string, o any) {
	if u, ok := o.(*unstructured.Unstructured); ok {
		c.mark(key(kind, u.GetName()))
		if c.kinds[kind].OnePerMac {
			c.markKind(kind)
		}
	}
}

func (c *Controller) markKind(kind string) {
	if inf, ok := c.inf[kind]; ok {
		for _, o := range inf.GetStore().List() {
			c.mark(key(kind, o.(*unstructured.Unstructured).GetName()))
		}
	}
}

// next takes the dirty key that should go first: lowest kind order, then
// name.
func (c *Controller) next() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.dirty) == 0 {
		return "", false
	}
	keys := make([]string, 0, len(c.dirty))
	for k := range c.dirty {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ki, _ := split(keys[i])
		kj, _ := split(keys[j])
		if c.kinds[ki].Order != c.kinds[kj].Order {
			return c.kinds[ki].Order < c.kinds[kj].Order
		}
		return keys[i] < keys[j]
	})
	delete(c.dirty, keys[0])
	return keys[0], true
}

func (c *Controller) get(kind, name string) *unstructured.Unstructured {
	inf, ok := c.inf[kind]
	if !ok {
		return nil
	}
	o, exists, err := inf.GetStore().GetByKey(c.cfg.Namespace + "/" + name)
	if err != nil || !exists {
		return nil
	}
	return o.(*unstructured.Unstructured)
}

func (c *Controller) selects(o *unstructured.Unstructured) (bool, error) {
	sel, found, err := unstructured.NestedMap(o.Object, "spec", "nodeSelector")
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	nodeLabels := c.nodeLabels
	c.mu.Unlock()
	if !found || len(sel) == 0 {
		return true, nil
	}
	var ls metav1.LabelSelector
	b, _ := json.Marshal(sel)
	if err := json.Unmarshal(b, &ls); err != nil {
		return false, err
	}
	s, err := metav1.LabelSelectorAsSelector(&ls)
	if err != nil {
		return false, err
	}
	return s.Matches(nodeLabels), nil
}

func (c *Controller) env(ctx context.Context, k string) *reconcile.Env {
	return &reconcile.Env{
		Ctx: ctx, NodeName: c.cfg.NodeName, Namespace: c.cfg.Namespace, Client: c.cfg.Client, Root: c.cfg.Root,
		State:    c.ledger.get(k).State,
		SetState: func(s json.RawMessage) { c.ledger.update(k, func(e *entry) { e.State = s }) },
	}
}

func (c *Controller) process(ctx context.Context, k string) {
	kind, name := split(k)
	rec := c.recs[kind]
	o := c.get(kind, name)
	lg := log.G(ctx).WithField("resource", k)

	if o == nil || o.GetDeletionTimestamp() != nil {
		c.forget(ctx, k, "deleted")
		return
	}
	ok, err := c.selects(o)
	if err != nil {
		c.report(ctx, o, reconcile.Result{Phase: v1alpha1.Failed, Message: "nodeSelector: " + err.Error()})
		return
	}
	if !ok {
		c.forget(ctx, k, "no longer selects this Mac")
		c.clearReport(ctx, o)
		return
	}
	if c.cfg.Disabled[kind] {
		c.report(ctx, o, reconcile.Result{Phase: v1alpha1.Disabled, Message: kind + " is disabled in this Mac's skiff config"})
		return
	}
	if c.kinds[kind].OnePerMac {
		if w := c.winner(kind); w != nil && w.GetName() != name {
			c.report(ctx, o, reconcile.Result{Phase: v1alpha1.Conflict, Message: fmt.Sprintf("%s %s already applies to this Mac (the oldest wins)", kind, w.GetName())})
			return
		}
	}

	start := time.Now()
	res := rec.Apply(c.env(ctx, k), o.DeepCopy())
	lg.WithField("took", time.Since(start).Round(time.Millisecond)).Infof("%s: %s", res.Phase, res.Message)

	c.ledger.update(k, func(e *entry) {
		e.UID = string(o.GetUID())
		if res.Phase == v1alpha1.Applied {
			e.RemoveOnDelete = res.RemoveOnDelete && res.Undo != nil
			e.Undo = nil
			if e.RemoveOnDelete {
				e.Undo = res.Undo
			}
		}
	})
	c.report(ctx, o, res)
	c.schedule(k, res)
}

// winner is the oldest resource of a one-per-Mac kind that selects this Mac.
func (c *Controller) winner(kind string) *unstructured.Unstructured {
	var best *unstructured.Unstructured
	for _, x := range c.inf[kind].GetStore().List() {
		u := x.(*unstructured.Unstructured)
		if u.GetDeletionTimestamp() != nil {
			continue
		}
		if ok, _ := c.selects(u); !ok {
			continue
		}
		if best == nil {
			best = u
			continue
		}
		ut, bt := u.GetCreationTimestamp().Time, best.GetCreationTimestamp().Time
		if ut.Before(bt) || (ut.Equal(bt) && u.GetName() < best.GetName()) {
			best = u
		}
	}
	return best
}

func (c *Controller) schedule(k string, res reconcile.Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case res.Phase == v1alpha1.Failed:
		b := c.backoff[k]
		if b == 0 {
			b = 15 * time.Second
		} else if b < 10*time.Minute {
			b *= 2
		}
		c.backoff[k] = b
		c.retryAt[k] = time.Now().Add(b)
	case res.After > 0:
		delete(c.backoff, k)
		c.retryAt[k] = time.Now().Add(res.After)
	default:
		delete(c.backoff, k)
		delete(c.retryAt, k)
	}
}

// forget undoes what a resource did, if it asked for that, once it is gone
// or no longer selects this Mac.
func (c *Controller) forget(ctx context.Context, k, why string) {
	if c.cfg.Forget != nil {
		c.cfg.Forget(split(k))
	}
	e, ok := c.ledger.lookup(k)
	if !ok {
		return
	}
	kind, _ := split(k)
	if e.RemoveOnDelete && e.Undo != nil {
		if err := c.recs[kind].Undo(c.env(ctx, k), e.Undo); err != nil {
			log.G(ctx).WithField("resource", k).Warnf("undo (%s) failed, will retry: %v", why, err)
			c.schedule(k, reconcile.Result{Phase: v1alpha1.Failed})
			return
		}
		log.G(ctx).WithField("resource", k).Infof("undone: %s", why)
	}
	c.ledger.remove(k)
	c.mu.Lock()
	delete(c.sent, k)
	delete(c.backoff, k)
	delete(c.retryAt, k)
	c.mu.Unlock()
}

func (c *Controller) gvr(kind string) v1alpha1.KindInfo { return c.kinds[kind] }

// report writes this Mac's entry in status.nodes, by server-side apply with a
// field manager of its own, so other Macs' entries are untouched. Unchanged
// reports are not resent.
func (c *Controller) report(ctx context.Context, o *unstructured.Unstructured, res reconcile.Result) {
	k := key(o.GetKind(), o.GetName())
	if c.cfg.Observe != nil {
		c.cfg.Observe(o.GetKind(), o.GetName(), string(res.Phase))
	}
	msg := res.Message
	if len(msg) > 1024 {
		msg = msg[:1021] + "..."
	}
	sig := fmt.Sprintf("%d|%s|%s", o.GetGeneration(), res.Phase, msg)
	c.mu.Lock()
	same := c.sent[k] == sig
	c.mu.Unlock()
	if same {
		return
	}
	transition := metav1.Now()
	if prev := c.previous(o); prev != nil && prev["phase"] == string(res.Phase) {
		if t, ok := prev["lastTransitionTime"].(string); ok {
			if pt, err := time.Parse(time.RFC3339, t); err == nil {
				transition = metav1.NewTime(pt)
			}
		}
	}
	entry := map[string]any{
		"name": c.cfg.NodeName, "observedGeneration": o.GetGeneration(), "phase": string(res.Phase),
		"lastTransitionTime": transition.UTC().Format(time.RFC3339),
	}
	if msg != "" {
		entry["message"] = msg
	}
	if err := c.apply(ctx, o, []any{entry}); err != nil {
		log.G(ctx).WithField("resource", k).Warnf("status: %v", err)
		return
	}
	c.mu.Lock()
	c.sent[k] = sig
	c.mu.Unlock()
}

func (c *Controller) clearReport(ctx context.Context, o *unstructured.Unstructured) {
	if c.previous(o) == nil {
		return
	}
	if err := c.apply(ctx, o, []any{}); err != nil {
		log.G(ctx).Warnf("clearing status of %s: %v", o.GetName(), err)
	}
}

func (c *Controller) previous(o *unstructured.Unstructured) map[string]any {
	nodes, _, _ := unstructured.NestedSlice(o.Object, "status", "nodes")
	for _, n := range nodes {
		if m, ok := n.(map[string]any); ok && m["name"] == c.cfg.NodeName {
			return m
		}
	}
	return nil
}

func (c *Controller) apply(ctx context.Context, o *unstructured.Unstructured, nodes []any) error {
	patch := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       o.GetKind(),
		"metadata":   map[string]any{"name": o.GetName(), "namespace": o.GetNamespace()},
		"status":     map[string]any{"nodes": nodes},
	}}
	_, err := c.cfg.Dynamic.Resource(c.gvr(o.GetKind()).GVR()).Namespace(o.GetNamespace()).ApplyStatus(ctx, o.GetName(), patch,
		metav1.ApplyOptions{FieldManager: "skiff-" + c.cfg.NodeName, Force: true})
	return err
}

// ---- ledger: what skiff did, kept on the Mac

type entry struct {
	UID            string          `json:"uid,omitempty"`
	RemoveOnDelete bool            `json:"removeOnDelete,omitempty"`
	Undo           json.RawMessage `json:"undo,omitempty"`
	State          json.RawMessage `json:"state,omitempty"`
}

type ledger struct {
	mu      sync.Mutex
	path    string
	Entries map[string]*entry `json:"entries"`
}

func loadLedger(path string) (*ledger, error) {
	l := &ledger{path: path, Entries: map[string]*entry{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, l); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if l.Entries == nil {
		l.Entries = map[string]*entry{}
	}
	return l, nil
}

func (l *ledger) saveLocked() {
	b, _ := json.MarshalIndent(l, "", "  ")
	_ = os.MkdirAll(filepath.Dir(l.path), 0o700)
	tmp := l.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, l.path)
	}
}

func (l *ledger) get(k string) entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.Entries[k]; ok {
		return *e
	}
	return entry{}
}

func (l *ledger) lookup(k string) (entry, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.Entries[k]
	if !ok {
		return entry{}, false
	}
	return *e, true
}

func (l *ledger) update(k string, f func(*entry)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.Entries[k]
	if !ok {
		e = &entry{}
		l.Entries[k] = e
	}
	f(e)
	l.saveLocked()
}

func (l *ledger) remove(k string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.Entries, k)
	l.saveLocked()
}

func (l *ledger) keys() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.Entries))
	for k := range l.Entries {
		out = append(out, k)
	}
	return out
}
