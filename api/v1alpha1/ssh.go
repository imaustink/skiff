package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---- SSH ------------------------------------------------------------------
//
// The server (sshd drop-in, host keys, trusted user CAs), each user's
// authorized keys and key pairs, client config, and known hosts. Turning
// Remote Login on or off is MacRemoteAccess.

// MacSSHServer configures sshd with a drop-in,
// /etc/ssh/sshd_config.d/000-skiff.conf. sshd takes the first value it reads
// for most options and reads this file before macOS's own, so it wins.
//
// On macOS sshd starts for each connection, so a change applies to the next
// login without a restart. The config is checked with `sshd -t` before it is
// kept; a config sshd rejects is rolled back and reported as Failed.
//
// The port is not here: launchd owns the listening socket (port 22) and SIP
// protects its plist.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=sshserver,categories=skiff
// +kubebuilder:printcolumn:name="Passwords",type=boolean,JSONPath=`.spec.passwordAuthentication`
// +kubebuilder:printcolumn:name="Root Login",type=string,JSONPath=`.spec.permitRootLogin`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacSSHServer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacSSHServerSpec `json:"spec"`
	Status            Status           `json:"status,omitempty"`
}

// Fields left out are not written, so sshd's (and macOS's) defaults apply.
// With removeOnDelete, deleting the resource deletes the drop-in.
type MacSSHServerSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// PasswordAuthentication allows logging in with a password.
	// +optional
	PasswordAuthentication *bool `json:"passwordAuthentication,omitempty"`
	// KbdInteractiveAuthentication is the other way passwords get in (PAM).
	// Turn it off too to make keys the only way.
	// +optional
	KbdInteractiveAuthentication *bool `json:"kbdInteractiveAuthentication,omitempty"`
	// +optional
	PubkeyAuthentication *bool `json:"pubkeyAuthentication,omitempty"`
	// +kubebuilder:validation:Enum=yes;no;prohibit-password;forced-commands-only
	// +optional
	PermitRootLogin string `json:"permitRootLogin,omitempty"`
	// +optional
	PermitEmptyPasswords *bool `json:"permitEmptyPasswords,omitempty"`
	// AllowUsers, AllowGroups, DenyUsers and DenyGroups take sshd patterns
	// (user@host works). Empty lists are not written.
	// +optional
	AllowUsers []string `json:"allowUsers,omitempty"`
	// +optional
	AllowGroups []string `json:"allowGroups,omitempty"`
	// +optional
	DenyUsers []string `json:"denyUsers,omitempty"`
	// +optional
	DenyGroups []string `json:"denyGroups,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxAuthTries *int32 `json:"maxAuthTries,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	LoginGraceTimeSeconds *int32 `json:"loginGraceTimeSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	ClientAliveIntervalSeconds *int32 `json:"clientAliveIntervalSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	ClientAliveCountMax *int32 `json:"clientAliveCountMax,omitempty"`
	// +optional
	X11Forwarding *bool `json:"x11Forwarding,omitempty"`
	// +kubebuilder:validation:Enum=yes;no;local;remote;all
	// +optional
	AllowTCPForwarding string `json:"allowTcpForwarding,omitempty"`
	// +optional
	AllowAgentForwarding *bool `json:"allowAgentForwarding,omitempty"`
	// +kubebuilder:validation:Enum=yes;no;clientspecified
	// +optional
	GatewayPorts string `json:"gatewayPorts,omitempty"`
	// AuthorizedKeysFile replaces where sshd looks for users' keys
	// (.ssh/authorized_keys by default).
	// +optional
	AuthorizedKeysFile []string `json:"authorizedKeysFile,omitempty"`
	// Banner is shown before login. Written to /etc/ssh/skiff-banner.
	// +optional
	Banner string `json:"banner,omitempty"`
	// TrustedUserCAKeys are CA public keys ("ssh-ed25519 AAAA… comment"):
	// a user certificate signed by one of them logs in without an
	// authorized_keys entry. Written to /etc/ssh/skiff-user-ca.pub.
	// +optional
	TrustedUserCAKeys []string `json:"trustedUserCAKeys,omitempty"`
	// ExtraConfig is appended as is, for anything not modelled above
	// (Match blocks go here, and must come last).
	// +optional
	ExtraConfig string `json:"extraConfig,omitempty"`
}

// MacSSHHostKey installs one of sshd's host keys from a Secret, so a Mac
// keeps its SSH identity across a reinstall and clients can pin it in
// known_hosts ahead of time.
//
// The key type (ed25519, ecdsa, rsa) comes from the key itself and picks the
// file: /etc/ssh/ssh_host_<type>_key, plus its .pub. Each Mac needs its own
// key, so select one Mac per resource (kubernetes.io/hostname). Deleting
// the resource leaves the key in place.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=sshhostkey,categories=skiff
// +kubebuilder:printcolumn:name="Secret",type=string,JSONPath=`.spec.privateKeyFrom.secretKeyRef.name`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacSSHHostKey struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacSSHHostKeySpec `json:"spec"`
	Status            Status            `json:"status,omitempty"`
}

type MacSSHHostKeySpec struct {
	Target `json:",inline"`
	// PrivateKeyFrom is an OpenSSH private key without a passphrase.
	PrivateKeyFrom ContentSource `json:"privateKeyFrom"`
}

// MacSSHAuthorizedKeys manages keys in a user's ~/.ssh/authorized_keys.
//
// Each resource owns a marked block in the file, so several resources can
// add keys for the same user, and keys added by hand stay unless one of
// them sets exclusive.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=authorizedkeys,categories=skiff
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="Exclusive",type=boolean,JSONPath=`.spec.exclusive`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacSSHAuthorizedKeys struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacSSHAuthorizedKeysSpec `json:"spec"`
	Status            Status                   `json:"status,omitempty"`
}

type MacSSHAuthorizedKeysSpec struct {
	Target `json:",inline"`
	// Ensure absent removes this resource's block; removeOnDelete does the
	// same when the resource is deleted.
	Lifecycle `json:",inline"`
	// User whose file this is. "$(CONSOLE_USER)" is whoever is logged in.
	User string `json:"user"`
	// Keys are authorized_keys lines, options included
	// (`from="10.0.0.0/8" ssh-ed25519 AAAA… laptop`).
	// +optional
	Keys []string `json:"keys,omitempty"`
	// KeysFrom reads more lines from Secret or ConfigMap keys.
	// +optional
	KeysFrom []ContentSource `json:"keysFrom,omitempty"`
	// GitHubUsers adds the public keys at https://github.com/<user>.keys.
	// When GitHub can't be reached, the keys last fetched are kept.
	// +optional
	GitHubUsers []string `json:"githubUsers,omitempty"`
	// Exclusive removes every key that no skiff resource put there: keys
	// added by hand, or by another tool.
	// +optional
	Exclusive bool `json:"exclusive,omitempty"`
}

// MacSSHKey puts an SSH key pair in a user's ~/.ssh: from a Secret, or
// generated on the Mac so the private key never leaves it.
//
// A generated key is made once and never replaced. Its public key is in
// this Mac's status message, ready to add to GitHub or another host.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=sshkey,categories=skiff
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="Name",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="Generate",type=boolean,JSONPath=`.spec.generate`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacSSHKey struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacSSHKeySpec `json:"spec"`
	Status            Status        `json:"status,omitempty"`
}

type MacSSHKeySpec struct {
	Target `json:",inline"`
	// Ensure absent, or removeOnDelete on delete, removes both files.
	Lifecycle `json:",inline"`
	// User whose ~/.ssh this goes in. "$(CONSOLE_USER)" works.
	User string `json:"user"`
	// Name is the file name in ~/.ssh: id_ed25519 by default. The public
	// key goes next to it with .pub.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+$`
	// +optional
	Name string `json:"name,omitempty"`
	// PrivateKeyFrom is an OpenSSH private key in a Secret. Set this or
	// generate.
	// +optional
	PrivateKeyFrom *ContentSource `json:"privateKeyFrom,omitempty"`
	// PublicKey is only needed for a private key with a passphrase, which
	// skiff can't read the public half of.
	// +optional
	PublicKey string `json:"publicKey,omitempty"`
	// Generate makes an ed25519 key on the Mac if there is none.
	// +optional
	Generate bool `json:"generate,omitempty"`
	// Comment for a generated key: <user>@<node name> by default.
	// +optional
	Comment string `json:"comment,omitempty"`
}

// MacSSHConfig is SSH client config: Host profiles and options, for one
// user (~/.ssh/config.d/skiff-<name>.conf, included from ~/.ssh/config) or
// for everyone (/etc/ssh/ssh_config.d/050-skiff-<name>.conf, read before
// macOS's own).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=sshconfig,categories=skiff
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacSSHConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacSSHConfigSpec `json:"spec"`
	Status            Status           `json:"status,omitempty"`
}

type MacSSHConfigSpec struct {
	Target `json:",inline"`
	// Ensure absent, or removeOnDelete on delete, removes the file.
	Lifecycle `json:",inline"`
	// User is whose config this is. Empty: system-wide.
	// +optional
	User string `json:"user,omitempty"`
	// Hosts become Host blocks, in order. ssh uses the first value it finds
	// for each option, so put specific hosts before wildcards.
	// +optional
	Hosts []SSHHost `json:"hosts,omitempty"`
	// ExtraConfig is appended as is (Match blocks, say).
	// +optional
	ExtraConfig string `json:"extraConfig,omitempty"`
}

type SSHHost struct {
	// Host is one or more patterns: "nas", "*.home.arpa !bastion.home.arpa".
	Host string `json:"host"`
	// +optional
	HostName string `json:"hostName,omitempty"`
	// +optional
	User string `json:"user,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`
	// IdentityFile, with ~ for the user's home: ~/.ssh/id_ed25519.
	// +optional
	IdentityFile string `json:"identityFile,omitempty"`
	// +optional
	IdentitiesOnly *bool `json:"identitiesOnly,omitempty"`
	// +optional
	ProxyJump string `json:"proxyJump,omitempty"`
	// +optional
	ForwardAgent *bool `json:"forwardAgent,omitempty"`
	// Options are any other ssh_config options, written as "Key value",
	// sorted by key: {ServerAliveInterval: "30", UseKeychain: "yes"}.
	// +optional
	Options map[string]string `json:"options,omitempty"`
}

// MacSSHKnownHosts manages entries in known_hosts: a user's
// ~/.ssh/known_hosts, or /etc/ssh/ssh_known_hosts for everyone. Pinning
// host keys here means the first connection is not a leap of faith.
//
// Like MacSSHAuthorizedKeys, each resource owns a marked block.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=knownhosts,categories=skiff
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacSSHKnownHosts struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacSSHKnownHostsSpec `json:"spec"`
	Status            Status               `json:"status,omitempty"`
}

type MacSSHKnownHostsSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// User is whose known_hosts this is. Empty: system-wide.
	// +optional
	User string `json:"user,omitempty"`
	// Entries are known_hosts lines: "nas.home.arpa,192.168.1.10
	// ssh-ed25519 AAAA…", or "@cert-authority *.home.arpa ssh-ed25519 AAAA…"
	// to trust host certificates from a CA.
	Entries []string `json:"entries"`
	// Exclusive removes every entry no skiff resource put there.
	// +optional
	Exclusive bool `json:"exclusive,omitempty"`
}
