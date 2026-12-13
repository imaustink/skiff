package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// MacWireGuard keeps a WireGuard tunnel up on a Mac, with wireguard-tools
// (`HomebrewFormula wireguard-tools`): /etc/wireguard/<name>.conf, and a
// launchd job that brings the tunnel up at boot and again if it drops.
//
// The private key is generated on the Mac and never leaves it. Its public
// key is in this Mac's status message: give it to the server (a UniFi
// WireGuardPeer, say).
//
// Tunnel addresses differ per Mac, so a resource usually selects one Mac
// (kubernetes/hostname).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macwg,categories=skiff
// +kubebuilder:printcolumn:name="Tunnel",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.spec.addresses[0]`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacWireGuard struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacWireGuardSpec `json:"spec"`
	Status            Status           `json:"status,omitempty"`
}

type MacWireGuardSpec struct {
	Target `json:",inline"`
	// Ensure absent, or removeOnDelete on delete, takes the tunnel down and
	// removes its config and job. The key stays, so the server still knows
	// the Mac if the tunnel comes back; delete it by hand to rotate.
	Lifecycle `json:",inline"`
	// Name of the tunnel: `wg-quick up <name>`, /etc/wireguard/<name>.conf.
	// On macOS the interface itself is a utunN (`sudo wg show` lists it).
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_=+.-]{1,15}$`
	Name string `json:"name"`
	// Addresses of this end of the tunnel, with prefix: 192.168.3.10/32.
	// +kubebuilder:validation:MinItems=1
	Addresses []string `json:"addresses"`
	// DNS servers to use while the tunnel is up. Empty leaves DNS alone.
	// +optional
	DNS []string `json:"dns,omitempty"`
	// +kubebuilder:validation:Minimum=1280
	// +kubebuilder:validation:Maximum=9000
	// +optional
	MTU int32 `json:"mtu,omitempty"`
	// +kubebuilder:validation:MinItems=1
	Peers []WireGuardPeerSpec `json:"peers"`
}

type WireGuardPeerSpec struct {
	// PublicKey of the peer (the server).
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9+/]{42}[AEIMQUYcgkosw480]=$`
	PublicKey string `json:"publicKey"`
	// Endpoint is host:port: vpn.example.com:51820.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// AllowedIPs are the networks reached through this peer. Only these go
	// through the tunnel: 192.168.4.0/24 sends just that subnet.
	// +kubebuilder:validation:MinItems=1
	AllowedIPs []string `json:"allowedIPs"`
	// PersistentKeepaliveSeconds keeps NAT mappings open: 25 is usual
	// behind NAT.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	// +optional
	PersistentKeepaliveSeconds int32 `json:"persistentKeepaliveSeconds,omitempty"`
	// PresharedKeyFrom adds a pre-shared key from a Secret (the Mac needs a
	// secretReaders RoleBinding).
	// +optional
	PresharedKeyFrom *ContentSource `json:"presharedKeyFrom,omitempty"`
}
