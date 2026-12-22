package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestBuild(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(manifest, []byte(`{
		"plugin_id": "community.playback-reporting",
		"version": "__VERSION__",
		"checksum": "__CHECKSUM__",
		"silo_api_version": "v1",
		"presentation": {"display_name": "Playback Reporting"}
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dist := filepath.Join(dir, "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	wantSums := map[string]string{}
	for _, p := range Platforms {
		content := []byte("binary-" + p)
		sum := sha256.Sum256(content)
		wantSums[p] = hex.EncodeToString(sum[:])
		var name string
		switch p {
		case "linux/amd64":
			name = "plugin-linux-amd64"
		case "linux/arm64":
			name = "plugin-linux-arm64"
		case "darwin/arm64":
			name = "plugin-darwin-arm64"
		}
		if err := os.WriteFile(filepath.Join(dist, name), content, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	idx, err := Build(manifest, "v1.2.3", "Brady3035/silo-plugin-playback-reporting", dist)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Plugins) != 1 {
		t.Fatalf("got %d plugins, want 1", len(idx.Plugins))
	}
	pkg := idx.Plugins[0]
	if pkg.Manifest.Version != "1.2.3" || pkg.Manifest.Checksum != "" {
		t.Fatalf("manifest version=%q checksum=%q", pkg.Manifest.Version, pkg.Manifest.Checksum)
	}
	if len(pkg.Manifest.SupportedPlatforms) != len(Platforms) {
		t.Fatalf("supported_platforms = %d, want %d", len(pkg.Manifest.SupportedPlatforms), len(Platforms))
	}
	for p, want := range wantSums {
		bin, ok := pkg.Binaries[p]
		if !ok || bin.Checksum != want {
			t.Fatalf("binary %s = %+v, want checksum %s", p, bin, want)
		}
	}
}
