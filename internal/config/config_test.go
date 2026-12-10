package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Defaults aren't written, so a later default reaches Macs joined earlier.
func TestSaveLeavesDefaultsOut(t *testing.T) {
	c := &Config{Server: "https://k:6443", NodeName: "mac-a", NodeIP: "192.0.2.1"}
	c.Defaults()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := c.Save(p); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), "kubeletPort") || strings.Contains(string(b), "image") {
		t.Fatalf("saved defaults:\n%s", b)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.KubeletPort != DefaultKubeletPort || got.Image != DefaultImage {
		t.Fatalf("loaded %d %q", got.KubeletPort, got.Image)
	}
}
