// Package v1alpha1 is the skiff.kurpuis.com API: one kind per thing a Mac
// can be told to be.
//
// Every kind has the same frame. spec.nodeSelector picks Macs by their Node
// labels (empty: every Mac). Each Mac that is selected applies the resource
// and reports on it in status.nodes, under its own node name, with
// server-side apply, so any number of Macs can report on one resource
// without overwriting each other.
//
// +kubebuilder:object:generate=false
// +groupName=skiff.kurpuis.com
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const Group = "skiff.kurpuis.com"

var GroupVersion = schema.GroupVersion{Group: Group, Version: "v1alpha1"}

// Ensure says whether the thing should exist.
// +kubebuilder:validation:Enum=present;absent
type Ensure string

const (
	Present Ensure = "present"
	Absent  Ensure = "absent"
)

// Target is in every spec.
type Target struct {
	// NodeSelector picks the Macs this applies to, by Node label. Empty means
	// every Mac.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
}

// Phase is one Mac's result for one resource.
// +kubebuilder:validation:Enum=Applied;Pending;Failed;Conflict;Disabled;RequiresRoot
type Phase string

const (
	// Applied: the Mac matches the spec.
	Applied Phase = "Applied"
	// Pending: not applied yet, or retrying.
	Pending Phase = "Pending"
	// Failed: applying failed. Message says why; it is retried.
	Failed Phase = "Failed"
	// Conflict: another resource of a kind that allows one per Mac already
	// applies to this Mac. The oldest one wins.
	Conflict Phase = "Conflict"
	// Disabled: this Mac's local config turns the kind off.
	Disabled Phase = "Disabled"
	// RequiresRoot: skiff is running unprivileged (dev mode) and cannot make
	// this change. Message says what it would change.
	RequiresRoot Phase = "RequiresRoot"
)

// NodeStatus is one Mac's report.
type NodeStatus struct {
	// Name is the Mac's Node name.
	Name string `json:"name"`
	// ObservedGeneration is the generation this report is for.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	Phase              Phase `json:"phase"`
	// +optional
	Message string `json:"message,omitempty"`
	// LastTransitionTime is when Phase last changed.
	LastTransitionTime metav1.Time `json:"lastTransitionTime,omitempty"`
}

// Status is in every kind.
type Status struct {
	// Nodes has one entry per Mac the resource applies to.
	// +listType=map
	// +listMapKey=name
	// +optional
	Nodes []NodeStatus `json:"nodes,omitempty"`
}

// Lifecycle is in kinds whose removal can be undone on the Mac.
type Lifecycle struct {
	// Ensure is present (the default) or absent.
	// +kubebuilder:default=present
	// +optional
	Ensure Ensure `json:"ensure,omitempty"`
	// RemoveOnDelete undoes the change when the resource is deleted or stops
	// selecting the Mac: uninstall the package, delete the file, unload the
	// service. Off by default: deleting a resource then just stops managing
	// it. A Mac that is offline at the time catches up when it is back.
	// +optional
	RemoveOnDelete bool `json:"removeOnDelete,omitempty"`
}

// KeyRef points at one key of a Secret or ConfigMap in the resource's
// namespace.
type KeyRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// ContentSource is where file or script content comes from. Exactly one of
// the fields is set.
type ContentSource struct {
	// +optional
	SecretKeyRef *KeyRef `json:"secretKeyRef,omitempty"`
	// +optional
	ConfigMapKeyRef *KeyRef `json:"configMapKeyRef,omitempty"`
}
