package v1alpha1

import "k8s.io/apimachinery/pkg/runtime/schema"

// KindInfo describes a kind to the controller.
type KindInfo struct {
	Kind   string
	Plural string
	// OnePerMac kinds set something a Mac has one of; when several select a
	// Mac, the oldest wins and the rest report Conflict.
	OnePerMac bool
	// Order is when a pass reconciles the kind, low first: taps before the
	// packages in them, packages before the services that run them.
	Order int
}

func (k KindInfo) GVR() schema.GroupVersionResource { return GroupVersion.WithResource(k.Plural) }

var Kinds = []KindInfo{
	{Kind: "MacHostname", Plural: "machostnames", OnePerMac: true, Order: 0},
	{Kind: "MacTimeZone", Plural: "mactimezones", OnePerMac: true, Order: 0},
	{Kind: "MacPowerSettings", Plural: "macpowersettings", OnePerMac: true, Order: 0},
	{Kind: "MacSoftwareUpdate", Plural: "macsoftwareupdates", OnePerMac: true, Order: 0},
	{Kind: "MacFirewall", Plural: "macfirewalls", OnePerMac: true, Order: 0},
	{Kind: "MacRemoteAccess", Plural: "macremoteaccesses", OnePerMac: true, Order: 0},
	{Kind: "MacRosetta", Plural: "macrosettas", Order: 0},
	{Kind: "MacNVRAM", Plural: "macnvrams", Order: 0},
	{Kind: "MacTimeMachine", Plural: "mactimemachines", OnePerMac: true, Order: 0},
	// Accounts before the files and services that belong to them.
	{Kind: "MacUser", Plural: "macusers", Order: 5},
	{Kind: "MacGroup", Plural: "macgroups", Order: 6},
	{Kind: "HomebrewTap", Plural: "homebrewtaps", Order: 10},
	{Kind: "HomebrewFormula", Plural: "homebrewformulas", Order: 20},
	{Kind: "HomebrewCask", Plural: "homebrewcasks", Order: 20},
	{Kind: "MacWireGuard", Plural: "macwireguards", Order: 25},
	{Kind: "MacAppStoreApp", Plural: "macappstoreapps", Order: 30},
	{Kind: "MacPrinter", Plural: "macprinters", Order: 30},
	{Kind: "MacFile", Plural: "macfiles", Order: 40},
	{Kind: "MacSudoers", Plural: "macsudoers", Order: 40},
	// After files, so a managed .npmrc or pip.conf is there first.
	{Kind: "MacUserPackage", Plural: "macuserpackages", Order: 42},
	{Kind: "MacDownload", Plural: "macdownloads", Order: 40},
	{Kind: "MacSSHHostKey", Plural: "macsshhostkeys", Order: 45},
	{Kind: "MacSSHServer", Plural: "macsshservers", OnePerMac: true, Order: 45},
	{Kind: "MacSSHKey", Plural: "macsshkeys", Order: 45},
	{Kind: "MacSSHAuthorizedKeys", Plural: "macsshauthorizedkeys", Order: 45},
	{Kind: "MacSSHKnownHosts", Plural: "macsshknownhosts", Order: 45},
	{Kind: "MacSSHConfig", Plural: "macsshconfigs", Order: 45},
	{Kind: "MacDefaults", Plural: "macdefaults", Order: 50},
	{Kind: "MacLaunchService", Plural: "maclaunchservices", Order: 60},
	{Kind: "MacLoginItem", Plural: "macloginitems", Order: 60},
	{Kind: "MacScript", Plural: "macscripts", Order: 70},
}
