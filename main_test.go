package main

import (
	"encoding/json"
	goruntime "runtime"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestParseConfig(t *testing.T) {
	entry := func(key string, m map[string]any) *pluginv1.ConfigEntry {
		s, err := structpb.NewStruct(m)
		if err != nil {
			t.Fatal(err)
		}
		return &pluginv1.ConfigEntry{Key: key, Value: s}
	}
	cfg := parseConfig([]*pluginv1.ConfigEntry{
		nil,
		entry("connection", map[string]any{"api_key": "  sa_secret  ", "base_url": " http://silo:8080/ "}),
		entry("features", map[string]any{"track_clients": true}),
		entry("reports", map[string]any{"min_play_seconds": 999999.0, "ignored": "TestUser\nkids/Guest"}),
		entry("colors", map[string]any{"movies": "#112233", "palette": "#abcdef"}),
	})
	if cfg.APIKey != "sa_secret" || cfg.BaseURL != "http://silo:8080" || !cfg.TrackClients {
		t.Fatalf("connection/features: %+v", cfg)
	}
	if cfg.Options.MinSeconds != 86400 || len(cfg.Options.Ignore) != 2 {
		t.Fatalf("options: %+v", cfg.Options)
	}
	if cfg.Options.Colors["movies"] != "#112233" || len(cfg.Options.Palette) != 1 {
		t.Fatalf("colors: %+v", cfg.Options)
	}
}

func TestWithPlatform(t *testing.T) {
	out := withPlatform(manifestJSON)
	var doc struct {
		PluginID           string `json:"plugin_id"`
		SupportedPlatforms []struct {
			OS   string `json:"os"`
			Arch string `json:"arch"`
		} `json:"supported_platforms"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if doc.PluginID != "community.playback-reporting" {
		t.Fatalf("plugin_id = %q", doc.PluginID)
	}
	if len(doc.SupportedPlatforms) != 1 || doc.SupportedPlatforms[0].OS != goruntime.GOOS || doc.SupportedPlatforms[0].Arch != goruntime.GOARCH {
		t.Fatalf("supported_platforms = %+v", doc.SupportedPlatforms)
	}
}
