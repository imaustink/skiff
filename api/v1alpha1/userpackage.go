package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// MacUserPackage installs a package with a user's own package manager: a
// global npm package, a pipx app, a `cargo install` or `go install` tool,
// or a VS Code extension. It runs as that user, with the manager skiff
// finds for them (or Command), and checks the manager's own list.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=userpackage;userpkg,categories=skiff
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="Manager",type=string,JSONPath=`.spec.manager`
// +kubebuilder:printcolumn:name="Package",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="Ensure",type=string,JSONPath=`.spec.ensure`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacUserPackage struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacUserPackageSpec `json:"spec"`
	Status            Status             `json:"status,omitempty"`
}

// PackageManager is a user-level package manager.
// +kubebuilder:validation:Enum=npm;pipx;cargo;go;vscode
type PackageManager string

const (
	ManagerNPM    PackageManager = "npm"
	ManagerPipx   PackageManager = "pipx"
	ManagerCargo  PackageManager = "cargo"
	ManagerGo     PackageManager = "go"
	ManagerVSCode PackageManager = "vscode"
)

type MacUserPackageSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// User whose package it is. "$(CONSOLE_USER)" works.
	// +kubebuilder:validation:MinLength=1
	User string `json:"user"`
	// Manager installs it. skiff looks for it where it's usually installed:
	// npm in nvm's default Node, then Homebrew's; pipx, cargo (~/.cargo/bin)
	// and go from Homebrew or their installers; vscode is the `code`
	// command in Visual Studio Code.app.
	Manager PackageManager `json:"manager"`
	// Name is the package as the manager lists it: an npm package
	// (@scope/name), a pipx or cargo package, the package path to `go
	// install` (golang.org/x/tools/cmd/goimports), or a VS Code extension
	// (publisher.extension).
	// +kubebuilder:validation:Pattern=`^[^-\s][^\s]*$`
	Name string `json:"name"`
	// Version to install; empty is the latest. An installed package is left
	// at whatever version it has.
	// +kubebuilder:validation:Pattern=`^[^-\s][^\s]*$`
	// +optional
	Version string `json:"version,omitempty"`
	// Source installs from somewhere other than the registry: a git URL
	// (cargo, npm, pipx), a tarball or a path (npm, pipx), or a .vsix file
	// (vscode). Name is still what the package is called once installed.
	// Not for go: put a version in Version.
	// +kubebuilder:validation:Pattern=`^[^-\s][^\s]*$`
	// +optional
	Source string `json:"source,omitempty"`
	// Command is the package manager's path, when it isn't where skiff
	// looks: /Users/alice/.volta/bin/npm.
	// +kubebuilder:validation:Pattern=`^/`
	// +optional
	Command string `json:"command,omitempty"`
}
