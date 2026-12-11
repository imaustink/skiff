// Package config is skiff's on-disk configuration and the paths it uses.
package config

import (
	"fmt"
	"os"
	"path/filepath"

	"sigs.k8s.io/yaml"
)

const (
	// DaemonLabel is skiff's own launchd job.
	DaemonLabel = "com.kurpuis.skiff"
	// ManagedLabel is the node label and taint key.
	ManagedLabel = "skiff.kurpuis.com/managed"
	// DefaultKubeletPort is the kubelet API's port, on loopback.
	DefaultKubeletPort = 10260
	// DefaultImage is the repository skiff's DaemonSet pods come from.
	DefaultImage = "ghcr.io/imaustink/skiff"
	// DefaultPath is where `skiff join` writes the config in system mode.
	DefaultPath = "/etc/skiff/config.yaml"
)

type Config struct {
	// Server is the API server URL, https://host:6443.
	Server string `json:"server"`
	// NodeName is the Node object's name, mac-<hostname> by default.
	NodeName string `json:"nodeName"`
	// NodeIP is the InternalIP the Node reports. Nothing connects to it.
	NodeIP string `json:"nodeIP"`
	// Namespace holds the resources this Mac watches.
	Namespace string `json:"namespace"`
	// DisabledKinds are kinds this Mac refuses to apply (MacScript, say).
	// They report Disabled. This is the Mac's own say, whatever is in git.
	DisabledKinds []string `json:"disabledKinds,omitempty"`
	// ResyncMinutes re-applies everything this often to correct drift.
	ResyncMinutes int `json:"resyncMinutes,omitempty"`

	// KubeletPort is where the kubelet API (kubectl logs) listens, on
	// loopback; the API server reaches it through the k3s tunnel. -1 turns
	// it off. Default 10260: not the kubelet's 10250, which a Mac running
	// ferry (or any kubelet) already has.
	KubeletPort int `json:"kubeletPort,omitempty"`
	// Image is the repository skiff's own pod comes from. Pods bound to
	// this Mac with any other image are refused. Default
	// ghcr.io/imaustink/skiff.
	Image string `json:"image,omitempty"`
	// Root prefixes every path below. Empty in production; a scratch dir for
	// dev mode, which runs unprivileged and writes nothing outside it.
	Root string `json:"root,omitempty"`
}

func (c *Config) Defaults() {
	if c.Namespace == "" {
		c.Namespace = "mac-system"
	}
	if c.ResyncMinutes == 0 {
		c.ResyncMinutes = 15
	}
	if c.KubeletPort == 0 {
		c.KubeletPort = DefaultKubeletPort
	}
	if c.Image == "" {
		c.Image = DefaultImage
	}
}

func (c *Config) Validate() error {
	switch {
	case c.Server == "":
		return fmt.Errorf("config: server is required")
	case c.NodeName == "":
		return fmt.Errorf("config: nodeName is required")
	case c.NodeIP == "":
		return fmt.Errorf("config: nodeIP is required")
	}
	return nil
}

// Dev reports whether this is a dev-mode (unprivileged) install.
func (c *Config) Dev() bool { return c.Root != "" }

func (c *Config) path(p string) string { return filepath.Join(c.Root, p) }

func (c *Config) EtcDir() string   { return c.path("/etc/skiff") }
func (c *Config) StateDir() string { return c.path("/var/lib/skiff") }
func (c *Config) PKIDir() string   { return c.path("/var/lib/skiff/pki") }
func (c *Config) LogDir() string   { return c.path("/var/log/skiff") }

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.UnmarshalStrict(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Defaults()
	return &c, c.Validate()
}

// Save writes the config. Settings left at their default aren't written,
// so a later skiff's default applies to them.
func (c *Config) Save(path string) error {
	out := *c
	if out.KubeletPort == DefaultKubeletPort {
		out.KubeletPort = 0
	}
	if out.Image == DefaultImage {
		out.Image = ""
	}
	b, err := yaml.Marshal(&out)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}
