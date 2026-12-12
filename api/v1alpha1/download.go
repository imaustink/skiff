package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// MacDownload installs a file or an app from a URL, pinned by its SHA-256:
// a release binary (/usr/local/bin/tool), or a file or .app taken out of a
// .tar.gz or .zip (/Applications/Tool.app). For what isn't in Homebrew or
// the App Store. A new version is a new url and sha256.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macdownload,categories=skiff
// +kubebuilder:printcolumn:name="Path",type=string,JSONPath=`.spec.path`
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.spec.url`,priority=1
// +kubebuilder:printcolumn:name="Ensure",type=string,JSONPath=`.spec.ensure`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacDownload struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacDownloadSpec `json:"spec"`
	Status            Status          `json:"status,omitempty"`
}

type MacDownloadSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// URL to download, https. Redirects are followed (GitHub release assets
	// redirect to their storage).
	// +kubebuilder:validation:Pattern=`^https://`
	URL string `json:"url"`
	// SHA256 of what URL serves, in hex: `shasum -a 256 <file>`. A download
	// that doesn't match is never installed.
	// +kubebuilder:validation:Pattern=`^[a-f0-9]{64}$`
	SHA256 string `json:"sha256"`
	// Path is where it goes, absolute: a file, or an app bundle ending in
	// .app. The same paths as MacFile are refused.
	// +kubebuilder:validation:Pattern=`^/`
	Path string `json:"path"`
	// Extract is the file or directory to take out of the download, a
	// .tar.gz or .zip, and install at Path: "Glyph.app", "tool-1.2/bin/tool".
	// Empty: the download itself is the file. An app always needs it.
	// +kubebuilder:validation:Pattern=`^[^/]`
	// +optional
	Extract string `json:"extract,omitempty"`
	// Mode of a file in octal, "0755" by default. An app keeps the modes in
	// its archive.
	// +kubebuilder:validation:Pattern=`^0?[0-7]{3,4}$`
	// +optional
	Mode string `json:"mode,omitempty"`
	// Owner and Group are names; root and wheel by default. For an app they
	// apply to everything in it.
	// +optional
	Owner string `json:"owner,omitempty"`
	// +optional
	Group string `json:"group,omitempty"`
}
