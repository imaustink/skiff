package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---- accounts --------------------------------------------------------------

// MacUser makes a local user account, or manages one that exists: name,
// shell, admin rights, hidden from the login window.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macuser,categories=skiff
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="Admin",type=boolean,JSONPath=`.spec.admin`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacUser struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacUserSpec `json:"spec"`
	Status            Status      `json:"status,omitempty"`
}

type MacUserSpec struct {
	Target `json:",inline"`
	// Ensure absent deletes the account (sysadminctl -deleteUser -keepHome:
	// the home folder stays). removeOnDelete does the same, but only for an
	// account skiff created. Accounts with a uid below 501, and whoever is
	// logged in at the screen, are never deleted.
	Lifecycle `json:",inline"`
	// Name is the short (account) name.
	// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_.-]{0,31}$`
	Name string `json:"name"`
	// RealName is the full name shown at login.
	// +optional
	RealName string `json:"realName,omitempty"`
	// UID for a new account; the next free one from 501 when empty.
	// +kubebuilder:validation:Minimum=501
	// +optional
	UID int32 `json:"uid,omitempty"`
	// Shell, /bin/zsh for a new account when empty.
	// +kubebuilder:validation:Pattern=`^/`
	// +optional
	Shell string `json:"shell,omitempty"`
	// Admin adds the user to the admin group, or removes them. Unset leaves
	// it alone.
	// +optional
	Admin *bool `json:"admin,omitempty"`
	// Hidden hides the account from the login window and Users & Groups.
	// +optional
	Hidden *bool `json:"hidden,omitempty"`
	// PasswordFrom is the password a new account gets. It is only used when
	// skiff creates the account, never to change an existing one's. It is
	// handed to sysadminctl on stdin, never on its command line. Without it
	// a new account has no password and can't log in until one is set.
	// +optional
	PasswordFrom *ContentSource `json:"passwordFrom,omitempty"`
}

// MacGroup makes a local group, or manages the members of one that exists
// (admin, say).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macgroup,categories=skiff
// +kubebuilder:printcolumn:name="Group",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacGroup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacGroupSpec `json:"spec"`
	Status            Status       `json:"status,omitempty"`
}

type MacGroupSpec struct {
	Target `json:",inline"`
	// Ensure absent and removeOnDelete delete the group, but only a group
	// skiff created; for one that existed they just stop managing it.
	Lifecycle `json:",inline"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`
	Name string `json:"name"`
	// RealName for a new group.
	// +optional
	RealName string `json:"realName,omitempty"`
	// Members are user short names to add.
	// +optional
	Members []string `json:"members,omitempty"`
	// Exclusive removes members that aren't listed. Off by default, so a
	// resource for admin adds people without taking anyone out.
	// +optional
	Exclusive bool `json:"exclusive,omitempty"`
}

// MacSudoers writes a drop-in to /etc/sudoers.d, checked with visudo before
// it is installed: a file sudo rejects is never put in place.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macsudoers,categories=skiff
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacSudoers struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacSudoersSpec `json:"spec"`
	Status            Status         `json:"status,omitempty"`
}

type MacSudoersSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// Rules are sudoers lines, written to /etc/sudoers.d/skiff-<resource
	// name>, root:wheel 0440. Example: "alice ALL=(ALL) NOPASSWD:
	// /usr/bin/pmset".
	// +kubebuilder:validation:MinItems=1
	Rules []string `json:"rules"`
}

// ---- system ------------------------------------------------------------------

// MacRosetta installs Rosetta 2 on Apple silicon. On an Intel Mac it does
// nothing. It can't be uninstalled.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macrosetta,categories=skiff
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacRosetta struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacRosettaSpec `json:"spec"`
	Status            Status         `json:"status,omitempty"`
}

type MacRosettaSpec struct {
	Target `json:",inline"`
}

// MacNVRAM sets firmware variables with nvram. Apple silicon refuses most
// variables (boot-args needs reduced security); the ones that work are
// things like StartupMute.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macnvram,categories=skiff
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacNVRAM struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacNVRAMSpec `json:"spec"`
	Status            Status       `json:"status,omitempty"`
}

type MacNVRAMSpec struct {
	Target `json:",inline"`
	// Variables to set, written as nvram prints them: bytes that aren't
	// printable as %xx. StartupMute: "%01" silences the startup chime.
	// +optional
	Variables map[string]string `json:"variables,omitempty"`
	// Delete removes these variables.
	// +optional
	Delete []string `json:"delete,omitempty"`
}

// MacTimeMachine configures Time Machine: destinations, exclusions, and
// automatic backups. skiff needs Full Disk Access for tmutil.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mactimemachine,categories=skiff
// +kubebuilder:printcolumn:name="Enabled",type=boolean,JSONPath=`.spec.enabled`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacTimeMachine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacTimeMachineSpec `json:"spec"`
	Status            Status             `json:"status,omitempty"`
}

type MacTimeMachineSpec struct {
	Target `json:",inline"`
	// Enabled turns automatic backups on or off. Unset leaves it alone.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// Destinations to back up to. Each is added if missing.
	// +optional
	Destinations []TimeMachineDestination `json:"destinations,omitempty"`
	// ExclusiveDestinations removes destinations that aren't listed.
	// +optional
	ExclusiveDestinations bool `json:"exclusiveDestinations,omitempty"`
	// Exclusions are paths left out of every backup (fixed paths, so they
	// stay excluded if the folder is deleted and made again).
	// +optional
	Exclusions []string `json:"exclusions,omitempty"`
}

// TimeMachineDestination is a network share or a local volume. Set one.
type TimeMachineDestination struct {
	// URL of an SMB share, with the user and no password:
	// smb://timemachine@nas.local/TimeMachine.
	// +kubebuilder:validation:Pattern=`^smb://[^:@/\s]+@[^/\s]+/\S+$`
	// +optional
	URL string `json:"url,omitempty"`
	// PasswordFrom is the share's password, handed to tmutil on stdin.
	// +optional
	PasswordFrom *ContentSource `json:"passwordFrom,omitempty"`
	// Volume is a mounted disk, /Volumes/Backup.
	// +kubebuilder:validation:Pattern=`^/Volumes/[^/]+$`
	// +optional
	Volume string `json:"volume,omitempty"`
}

// ---- apps and devices ----------------------------------------------------

// MacLoginItem opens an app when a user logs in, with a LaunchAgent skiff
// owns (com.kurpuis.skiff.login.<resource name>), so it shows in Login
// Items & Extensions as skiff.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macloginitem,categories=skiff
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="App",type=string,JSONPath=`.spec.application`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacLoginItem struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacLoginItemSpec `json:"spec"`
	Status            Status           `json:"status,omitempty"`
}

type MacLoginItemSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// User whose login opens the app. "$(CONSOLE_USER)" works.
	User string `json:"user"`
	// Application is a path to a .app, or a name looked up in
	// /Applications and the user's ~/Applications: "Slack".
	// +kubebuilder:validation:MinLength=1
	Application string `json:"application"`
	// Hidden opens it in the background, without a window.
	// +optional
	Hidden bool `json:"hidden,omitempty"`
}

// MacPrinter adds a printer queue with lpadmin. The default model,
// "everywhere", is driverless IPP Everywhere, which AirPrint printers speak.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macprinter,categories=skiff
// +kubebuilder:printcolumn:name="Queue",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="URI",type=string,JSONPath=`.spec.uri`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacPrinter struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacPrinterSpec `json:"spec"`
	Status            Status         `json:"status,omitempty"`
}

type MacPrinterSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// Name is the queue name.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_-]{1,127}$`
	Name string `json:"name"`
	// URI: ipp://, ipps://, lpd://, socket:// or dnssd://.
	// +kubebuilder:validation:Pattern=`^(ipps?|lpd|socket|dnssd)://\S+$`
	URI string `json:"uri"`
	// Model is "everywhere" (the default), or a PPD path or driver name as
	// lpadmin -m takes it.
	// +optional
	Model string `json:"model,omitempty"`
	// Description is the name people see.
	// +optional
	Description string `json:"description,omitempty"`
	// +optional
	Location string `json:"location,omitempty"`
	// Options are lpadmin -o settings, like media: na_letter_8.5x11in.
	// +optional
	Options map[string]string `json:"options,omitempty"`
	// Default makes it the default printer.
	// +optional
	Default bool `json:"default,omitempty"`
	// Shared shares it with the network. Off by default.
	// +optional
	Shared bool `json:"shared,omitempty"`
}
