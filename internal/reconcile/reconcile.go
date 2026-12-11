// Package reconcile has one reconciler per kind: each makes the Mac match a
// resource and says how that went.
package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/imaustink/skiff/api/v1alpha1"
	"github.com/imaustink/skiff/internal/config"
	"github.com/imaustink/skiff/internal/run"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Env is what a reconciler gets to work with.
type Env struct {
	Ctx       context.Context
	NodeName  string
	Namespace string
	Client    kubernetes.Interface

	// Root prefixes paths skiff writes in dev mode, so tests do not touch the
	// real filesystem. Empty in production.
	Root string

	// State is this resource's scratch record on the Mac (MacScript keeps
	// its last run here). It survives restarts.
	State    json.RawMessage
	SetState func(json.RawMessage)
}

// Dev reports whether skiff runs unprivileged, with paths under Root.
func (e *Env) Dev() bool { return e.Root != "" }

// Path maps an absolute path on the Mac to where skiff writes it.
func (e *Env) Path(p string) string {
	if e.Root == "" {
		return p
	}
	return filepath.Join(e.Root, p)
}

// Result is one reconcile's outcome.
type Result struct {
	Phase   v1alpha1.Phase
	Message string
	// Undo, with RemoveOnDelete, is kept on the Mac and handed back to Undo
	// when the resource is deleted or stops selecting the Mac.
	Undo           json.RawMessage
	RemoveOnDelete bool
	// After asks to be reconciled again this soon even if nothing changes
	// (MacScript intervals). Zero: the normal resync, or backoff on Failed.
	After time.Duration
}

// Reconciler handles one kind.
type Reconciler interface {
	Kind() string
	Apply(env *Env, obj *unstructured.Unstructured) Result
	Undo(env *Env, undo json.RawMessage) error
}

// All returns a reconciler for every kind in the API.
func All() []Reconciler {
	b := &brew{}
	return []Reconciler{
		&brewTap{b}, &brewPackage{b, false}, &brewPackage{b, true}, &masApp{b},
		&defaultsKind{}, &softwareUpdate{}, &file{}, &launchService{}, &script{},
		&hostname{}, &timeZone{}, &firewall{}, &remoteAccess{}, &power{},
		&sshServer{}, &sshHostKey{}, &authorizedKeys{}, &sshKey{}, &sshConfig{}, &knownHosts{}, &wireGuard{},
		&macUser{}, &macGroup{}, &sudoers{}, &rosetta{}, &nvram{}, &timeMachine{}, &printer{}, &loginItem{},
		&userPackage{},
		&download{},
	}
}

func decode[T any](obj *unstructured.Unstructured) (*T, error) {
	var t T
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &t); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", obj.GetKind(), err)
	}
	return &t, nil
}

func applied(msg string, args ...any) Result {
	return Result{Phase: v1alpha1.Applied, Message: fmt.Sprintf(msg, args...)}
}

func failed(err error) Result {
	if errors.Is(err, run.ErrNeedsRoot) {
		return Result{Phase: v1alpha1.RequiresRoot, Message: err.Error()}
	}
	return Result{Phase: v1alpha1.Failed, Message: err.Error()}
}

// needsRoot is the result for changes skiff would make if it could.
func needsRoot(changes []string) Result {
	return Result{Phase: v1alpha1.RequiresRoot, Message: "would " + strings.Join(changes, "; ")}
}

func ensureOf(e v1alpha1.Ensure) v1alpha1.Ensure {
	if e == "" {
		return v1alpha1.Present
	}
	return e
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// lookupUser resolves a spec's user field. Empty means root; in dev mode
// (no root) it means skiff's own user, so dev runs still do something.
func lookupUser(name string) (*run.User, error) {
	if name == "" {
		if run.Root() {
			return nil, nil
		}
		return run.Self(), nil
	}
	return run.Lookup(name)
}

// content resolves inline text, base64 or a Secret/ConfigMap key.
func content(env *Env, text, b64 *string, from *v1alpha1.ContentSource) ([]byte, error) {
	set := 0
	for _, ok := range []bool{text != nil, b64 != nil, from != nil} {
		if ok {
			set++
		}
	}
	if set != 1 {
		return nil, errors.New("set exactly one of content, contentBase64 and contentFrom")
	}
	switch {
	case text != nil:
		return []byte(*text), nil
	case b64 != nil:
		return decodeBase64(*b64)
	case from.SecretKeyRef != nil:
		s, err := env.Client.CoreV1().Secrets(env.Namespace).Get(env.Ctx, from.SecretKeyRef.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", from.SecretKeyRef.Name, err)
		}
		v, ok := s.Data[from.SecretKeyRef.Key]
		if !ok {
			return nil, fmt.Errorf("secret %s has no key %s", from.SecretKeyRef.Name, from.SecretKeyRef.Key)
		}
		return v, nil
	case from.ConfigMapKeyRef != nil:
		cm, err := env.Client.CoreV1().ConfigMaps(env.Namespace).Get(env.Ctx, from.ConfigMapKeyRef.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("configmap %s: %w", from.ConfigMapKeyRef.Name, err)
		}
		if v, ok := cm.Data[from.ConfigMapKeyRef.Key]; ok {
			return []byte(v), nil
		}
		if v, ok := cm.BinaryData[from.ConfigMapKeyRef.Key]; ok {
			return v, nil
		}
		return nil, fmt.Errorf("configmap %s has no key %s", from.ConfigMapKeyRef.Name, from.ConfigMapKeyRef.Key)
	}
	return nil, errors.New("contentFrom needs secretKeyRef or configMapKeyRef")
}

// skiffOwn reports whether a launchd label (or plist name without .plist) is
// skiff's own daemon or under it: com.kurpuis.skiff, com.kurpuis.skiff.*.
// com.kurpuis.skiff-test is someone else's.
func skiffOwn(label string) bool {
	return label == config.DaemonLabel || strings.HasPrefix(label, config.DaemonLabel+".")
}
