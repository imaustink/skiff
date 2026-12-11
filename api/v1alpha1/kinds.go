package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ---- Homebrew -------------------------------------------------------------

// HomebrewTap adds a Homebrew tap.
//
// Homebrew runs as the user who owns its prefix, never as root.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=brewtap,categories=skiff
// +kubebuilder:printcolumn:name="Tap",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="Ensure",type=string,JSONPath=`.spec.ensure`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type HomebrewTap struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              HomebrewTapSpec `json:"spec"`
	Status            Status          `json:"status,omitempty"`
}

type HomebrewTapSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// Name is user/repo, as `brew tap` takes it.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`
	Name string `json:"name"`
	// URL clones the tap from somewhere other than GitHub.
	// +optional
	URL string `json:"url,omitempty"`
	// Trusted lets Homebrew load the tap's formulae and casks (`brew trust
	// --tap`). Homebrew 7 refuses to install from a third-party tap that
	// isn't trusted. False leaves the trust as it is; with removeOnDelete,
	// the tap is untrusted along with being untapped. Ignored by a Homebrew
	// without `brew trust`, which loads every tap.
	// +optional
	Trusted bool `json:"trusted,omitempty"`
}

// HomebrewFormula installs a Homebrew formula.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=brewformula;formula,categories=skiff
// +kubebuilder:printcolumn:name="Formula",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="Ensure",type=string,JSONPath=`.spec.ensure`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type HomebrewFormula struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              HomebrewFormulaSpec `json:"spec"`
	Status            Status              `json:"status,omitempty"`
}

type HomebrewFormulaSpec struct {
	HomebrewPackageSpec `json:",inline"`
	// Service runs the formula's service, as `brew services` does: started
	// keeps it loaded (a LaunchAgent of the user who owns Homebrew, so it
	// needs them logged in) and restarts it if it exited with an error;
	// stopped unloads it. Empty leaves it alone. With removeOnDelete, the
	// service is stopped before the formula is uninstalled.
	// +kubebuilder:validation:Enum=started;stopped
	// +optional
	Service ServiceState `json:"service,omitempty"`
}

// ServiceState is whether a Homebrew service should run.
type ServiceState string

const (
	ServiceStarted ServiceState = "started"
	ServiceStopped ServiceState = "stopped"
)

// HomebrewCask installs a Homebrew cask (a Mac app).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=brewcask;cask,categories=skiff
// +kubebuilder:printcolumn:name="Cask",type=string,JSONPath=`.spec.name`
// +kubebuilder:printcolumn:name="Ensure",type=string,JSONPath=`.spec.ensure`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type HomebrewCask struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              HomebrewCaskSpec `json:"spec"`
	Status            Status           `json:"status,omitempty"`
}

type HomebrewCaskSpec struct {
	HomebrewPackageSpec `json:",inline"`
	// Adopt takes over an app that's already installed outside Homebrew
	// (dragged to /Applications, or from the vendor's installer), with
	// `brew install --adopt`. Without it, Homebrew refuses to install over
	// the app and the resource fails. Homebrew adopts an app that updates
	// itself (Chrome, Slack…) whatever its version, and any other app only
	// if it's the cask's version; otherwise it still fails, and the message
	// says how to replace it.
	// +optional
	Adopt bool `json:"adopt,omitempty"`
}

type HomebrewPackageSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// Name is the formula or cask, with its tap if it is not a core one
	// (user/repo/name).
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/)?[A-Za-z0-9_.@+-]+$`
	Name string `json:"name"`
	// Upgrade keeps it at the latest version: `brew upgrade` when outdated.
	// Otherwise whatever version is installed is left alone.
	// +optional
	Upgrade bool `json:"upgrade,omitempty"`
}

// MacAppStoreApp installs an App Store app with `mas`. The Mac's console
// user must be signed in to the App Store, and `mas` must be installed (a
// HomebrewFormula named mas will do).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=masapp,categories=skiff
// +kubebuilder:printcolumn:name="App ID",type=integer,JSONPath=`.spec.appID`
// +kubebuilder:printcolumn:name="Ensure",type=string,JSONPath=`.spec.ensure`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacAppStoreApp struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacAppStoreAppSpec `json:"spec"`
	Status            Status             `json:"status,omitempty"`
}

type MacAppStoreAppSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// AppID is the number in the app's App Store URL (id497799835).
	// +kubebuilder:validation:Minimum=1
	AppID int64 `json:"appID"`
}

// ---- Preferences and files ------------------------------------------------

// MacDefaults sets preference keys, as `defaults write` does.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macdefaults,categories=skiff
// +kubebuilder:printcolumn:name="Domain",type=string,JSONPath=`.spec.domain`
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacDefaults struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacDefaultsSpec `json:"spec"`
	Status            Status          `json:"status,omitempty"`
}

type MacDefaultsSpec struct {
	Target `json:",inline"`
	// Domain is the preference domain, com.apple.dock, or NSGlobalDomain.
	// +kubebuilder:validation:MinLength=1
	Domain string `json:"domain"`
	// User whose preferences these are. Empty means the system-wide domain
	// (/Library/Preferences), which needs root. "$(CONSOLE_USER)" is the user
	// logged in at the screen.
	// +optional
	User string `json:"user,omitempty"`
	// CurrentHost writes the per-host domain (defaults -currentHost).
	// +optional
	CurrentHost bool `json:"currentHost,omitempty"`
	// Settings are the keys to set (or delete, with ensure: absent).
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=key
	Settings []DefaultsSetting `json:"settings"`
	// Restart lists processes to `killall` (as the user) after a change, so
	// it takes effect: Dock, Finder, SystemUIServer.
	// +optional
	Restart []string `json:"restart,omitempty"`
}

type DefaultsSetting struct {
	Key string `json:"key"`
	// Value is any JSON value: string, bool, number, array or object. Whole
	// numbers are integers unless Type says real.
	// +optional
	Value *apiextensionsv1.JSON `json:"value,omitempty"`
	// Type forces a plist type where JSON is ambiguous.
	// +kubebuilder:validation:Enum=string;bool;integer;real;date;data;array;dict
	// +optional
	Type string `json:"type,omitempty"`
	// Ensure absent deletes the key.
	// +kubebuilder:default=present
	// +optional
	Ensure Ensure `json:"ensure,omitempty"`
}

// MacFile manages a file's content, mode and owner.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macfile,categories=skiff
// +kubebuilder:printcolumn:name="Path",type=string,JSONPath=`.spec.path`
// +kubebuilder:printcolumn:name="Ensure",type=string,JSONPath=`.spec.ensure`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacFile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacFileSpec `json:"spec"`
	Status            Status      `json:"status,omitempty"`
}

type MacFileSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// Path is absolute. Paths under /System and /usr (except /usr/local) are
	// refused; SIP protects most of them anyway.
	// +kubebuilder:validation:Pattern=`^/`
	Path string `json:"path"`
	// Content is the file's text. Set exactly one of content, contentBase64
	// and contentFrom.
	// +optional
	Content *string `json:"content,omitempty"`
	// +optional
	ContentBase64 *string `json:"contentBase64,omitempty"`
	// ContentFrom reads the content from a Secret or ConfigMap key. Reading a
	// Secret needs a RoleBinding for this Mac (deploy/access).
	// +optional
	ContentFrom *ContentSource `json:"contentFrom,omitempty"`
	// Mode in octal, "0644" by default.
	// +kubebuilder:validation:Pattern=`^0?[0-7]{3,4}$`
	// +optional
	Mode string `json:"mode,omitempty"`
	// Owner and Group are names; root and wheel by default.
	// +optional
	Owner string `json:"owner,omitempty"`
	// +optional
	Group string `json:"group,omitempty"`
}

// ---- launchd and scripts --------------------------------------------------

// MacLaunchService installs and loads a launchd daemon (system) or agent
// (a user's).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=launchservice,categories=skiff
// +kubebuilder:printcolumn:name="Label",type=string,JSONPath=`.spec.label`
// +kubebuilder:printcolumn:name="Scope",type=string,JSONPath=`.spec.scope`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacLaunchService struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacLaunchServiceSpec `json:"spec"`
	Status            Status               `json:"status,omitempty"`
}

type MacLaunchServiceSpec struct {
	Target    `json:",inline"`
	Lifecycle `json:",inline"`
	// Label is the launchd label, reverse-DNS. com.kurpuis.skiff.* is taken.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9_.-]*$`
	Label string `json:"label"`
	// Scope is system (a LaunchDaemon, as root or UserName) or user (a
	// LaunchAgent in User's ~/Library/LaunchAgents, loaded while they are
	// logged in).
	// +kubebuilder:validation:Enum=system;user
	// +kubebuilder:default=system
	// +optional
	Scope string `json:"scope,omitempty"`
	// User is whose agent this is (scope user), or who a daemon runs as
	// (scope system; root when empty). "$(CONSOLE_USER)" works.
	// +optional
	User string `json:"user,omitempty"`
	// +kubebuilder:validation:MinItems=1
	ProgramArguments []string `json:"programArguments"`
	// Environment is written into the plist, which anyone on the Mac can
	// read. Do not put secrets here.
	// +optional
	Environment map[string]string `json:"environment,omitempty"`
	// +optional
	WorkingDirectory string `json:"workingDirectory,omitempty"`
	// +optional
	RunAtLoad *bool `json:"runAtLoad,omitempty"`
	// KeepAlive restarts it whenever it exits.
	// +optional
	KeepAlive bool `json:"keepAlive,omitempty"`
	// StartInterval runs it every N seconds.
	// +optional
	StartInterval int `json:"startInterval,omitempty"`
	// StartCalendarInterval runs it at times, cron-like.
	// +optional
	StartCalendarInterval []CalendarInterval `json:"startCalendarInterval,omitempty"`
	// +optional
	StandardOutPath string `json:"standardOutPath,omitempty"`
	// +optional
	StandardErrorPath string `json:"standardErrorPath,omitempty"`
}

// CalendarInterval fields left out match every value.
type CalendarInterval struct {
	// +optional
	Minute *int `json:"minute,omitempty"`
	// +optional
	Hour *int `json:"hour,omitempty"`
	// +optional
	Day *int `json:"day,omitempty"`
	// +optional
	Weekday *int `json:"weekday,omitempty"`
	// +optional
	Month *int `json:"month,omitempty"`
}

// MacScript runs a script: once, again when it changes, or on an interval.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macscript,categories=skiff
// +kubebuilder:printcolumn:name="Run",type=string,JSONPath=`.spec.run`
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.user`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacScript struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacScriptSpec `json:"spec"`
	Status            Status        `json:"status,omitempty"`
}

type MacScriptSpec struct {
	Target `json:",inline"`
	// Script is run with Interpreter. Set script or scriptFrom.
	// +optional
	Script string `json:"script,omitempty"`
	// +optional
	ScriptFrom *ContentSource `json:"scriptFrom,omitempty"`
	// Interpreter runs the script from a file, /bin/sh by default.
	// +optional
	Interpreter []string `json:"interpreter,omitempty"`
	// Run is onChange (the default: once per distinct script and spec),
	// once (once ever, for this resource), or interval.
	// +kubebuilder:validation:Enum=onChange;once;interval
	// +kubebuilder:default=onChange
	// +optional
	Run string `json:"run,omitempty"`
	// Interval for run: interval, as a Go duration ("1h").
	// +optional
	Interval string `json:"interval,omitempty"`
	// User runs it as someone other than root. "$(CONSOLE_USER)" works.
	// +optional
	User string `json:"user,omitempty"`
	// +optional
	Env map[string]string `json:"env,omitempty"`
	// Creates skips the run while this path exists.
	// +optional
	Creates string `json:"creates,omitempty"`
	// Unless skips the run when this command exits 0.
	// +optional
	Unless []string `json:"unless,omitempty"`
	// TimeoutSeconds, 600 by default.
	// +optional
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// ---- System settings (one per Mac) ----------------------------------------
//
// These kinds set something a Mac has only one of. When two resources of
// the same kind select a Mac, the oldest applies and the others report
// Conflict.

// MacHostname sets the computer, local (Bonjour) and host names.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=machostname,categories=skiff
// +kubebuilder:printcolumn:name="Computer Name",type=string,JSONPath=`.spec.computerName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacHostname struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacHostnameSpec `json:"spec"`
	Status            Status          `json:"status,omitempty"`
}

// Fields left out are left alone. "$(NODE_NAME)" and "$(SERIAL)" are
// replaced, so one resource can name every Mac.
type MacHostnameSpec struct {
	Target `json:",inline"`
	// +optional
	ComputerName string `json:"computerName,omitempty"`
	// LocalHostName is the Bonjour name: letters, digits and hyphens.
	// +optional
	LocalHostName string `json:"localHostName,omitempty"`
	// +optional
	HostName string `json:"hostName,omitempty"`
}

// MacTimeZone sets the time zone and network time.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mactimezone,categories=skiff
// +kubebuilder:printcolumn:name="Time Zone",type=string,JSONPath=`.spec.timeZone`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacTimeZone struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacTimeZoneSpec `json:"spec"`
	Status            Status          `json:"status,omitempty"`
}

type MacTimeZoneSpec struct {
	Target `json:",inline"`
	// TimeZone is an IANA name, America/Los_Angeles.
	// +optional
	TimeZone string `json:"timeZone,omitempty"`
	// NetworkTime turns automatic time on or off.
	// +optional
	NetworkTime *bool `json:"networkTime,omitempty"`
	// TimeServer, time.apple.com by default.
	// +optional
	TimeServer string `json:"timeServer,omitempty"`
}

// MacFirewall configures the application firewall.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macfirewall,categories=skiff
// +kubebuilder:printcolumn:name="Enabled",type=boolean,JSONPath=`.spec.enabled`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacFirewall struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacFirewallSpec `json:"spec"`
	Status            Status          `json:"status,omitempty"`
}

// Fields left out are left alone.
type MacFirewallSpec struct {
	Target `json:",inline"`
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// StealthMode ignores pings and probes of closed ports.
	// +optional
	StealthMode *bool `json:"stealthMode,omitempty"`
	// BlockAll blocks every incoming connection but essential services.
	// +optional
	BlockAll *bool `json:"blockAll,omitempty"`
	// AllowSigned lets built-in signed software accept connections.
	// +optional
	AllowSigned *bool `json:"allowSigned,omitempty"`
	// AllowSignedDownloaded lets downloaded signed software accept them.
	// +optional
	AllowSignedDownloaded *bool `json:"allowSignedDownloaded,omitempty"`
}

// MacRemoteAccess turns Remote Login (SSH) and Screen Sharing on or off.
// Turning Remote Login on or off needs Full Disk Access for skiff.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macremoteaccess,categories=skiff
// +kubebuilder:printcolumn:name="SSH",type=boolean,JSONPath=`.spec.remoteLogin`
// +kubebuilder:printcolumn:name="Screen Sharing",type=boolean,JSONPath=`.spec.screenSharing`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacRemoteAccess struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacRemoteAccessSpec `json:"spec"`
	Status            Status              `json:"status,omitempty"`
}

// Fields left out are left alone.
type MacRemoteAccessSpec struct {
	Target `json:",inline"`
	// +optional
	RemoteLogin *bool `json:"remoteLogin,omitempty"`
	// +optional
	ScreenSharing *bool `json:"screenSharing,omitempty"`
}

// MacPowerSettings sets pmset values, separately on power adapter and on
// battery.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macpower,categories=skiff
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacPowerSettings struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacPowerSettingsSpec `json:"spec"`
	Status            Status               `json:"status,omitempty"`
}

type MacPowerSettingsSpec struct {
	Target `json:",inline"`
	// AC applies on the power adapter (pmset -c).
	// +optional
	AC *PowerProfile `json:"ac,omitempty"`
	// Battery applies on battery (pmset -b). Ignored on Macs without one.
	// +optional
	Battery *PowerProfile `json:"battery,omitempty"`
}

// PowerProfile fields left out are left alone. Minutes, 0 meaning never.
type PowerProfile struct {
	// +kubebuilder:validation:Minimum=0
	// +optional
	SleepMinutes *int `json:"sleepMinutes,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	DisplaySleepMinutes *int `json:"displaySleepMinutes,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	DiskSleepMinutes *int `json:"diskSleepMinutes,omitempty"`
	// WakeOnNetwork is "wake for network access" (womp).
	// +optional
	WakeOnNetwork *bool `json:"wakeOnNetwork,omitempty"`
	// +optional
	PowerNap *bool `json:"powerNap,omitempty"`
	// RestartAfterPowerFailure (autorestart).
	// +optional
	RestartAfterPowerFailure *bool `json:"restartAfterPowerFailure,omitempty"`
	// LowPowerMode (lowpowermode).
	// +optional
	LowPowerMode *bool `json:"lowPowerMode,omitempty"`
}

// MacSoftwareUpdate sets the automatic update settings.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=macsoftwareupdate,categories=skiff
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MacSoftwareUpdate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MacSoftwareUpdateSpec `json:"spec"`
	Status            Status                `json:"status,omitempty"`
}

// Fields left out are left alone.
type MacSoftwareUpdateSpec struct {
	Target `json:",inline"`
	// AutomaticCheck checks for updates.
	// +optional
	AutomaticCheck *bool `json:"automaticCheck,omitempty"`
	// AutomaticDownload downloads them in the background.
	// +optional
	AutomaticDownload *bool `json:"automaticDownload,omitempty"`
	// InstallMacOSUpdates installs macOS updates.
	// +optional
	InstallMacOSUpdates *bool `json:"installMacOSUpdates,omitempty"`
	// InstallSecurityResponses installs Rapid Security Responses and system
	// data files.
	// +optional
	InstallSecurityResponses *bool `json:"installSecurityResponses,omitempty"`
	// InstallAppUpdates installs App Store app updates.
	// +optional
	InstallAppUpdates *bool `json:"installAppUpdates,omitempty"`
}
