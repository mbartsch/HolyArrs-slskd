package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestConfiguredValidatesSettings(t *testing.T) {
	valid := func(t *testing.T) {
		t.Setenv("HOLYARRS_PLUGIN_TARGET", "http://holyarrs:8080")
		t.Setenv("HOLYARRS_PLUGIN_TOKEN", "token")
		t.Setenv("HOLYARRS_PLUGIN_SETTING_URL", " http://slskd:5030/prefix/ ")
		t.Setenv("HOLYARRS_PLUGIN_SETTING_API_KEY", "secret")
		t.Setenv("HOLYARRS_PLUGIN_SETTING_DOWNLOAD_DIR", "/downloads/")
		t.Setenv("HOLYARRS_PLUGIN_SETTING_KEEP_SEARCHES", "true")
		t.Setenv("HOLYARRS_PLUGIN_DATA", t.TempDir())
	}
	t.Run("valid", func(t *testing.T) {
		valid(t)
		p, err := configured()
		if err != nil {
			t.Fatal(err)
		}
		if p.slskd.base != "http://slskd:5030/prefix" || p.downloadDir != "/downloads" || !p.keepSearches || p.minBitrate != 0 {
			t.Fatalf("configured %+v", p)
		}
	})
	for _, tc := range []struct{ env, value, want string }{
		{"HOLYARRS_PLUGIN_SETTING_URL", "ftp://slskd:5030", "slskd server URL"},
		{"HOLYARRS_PLUGIN_SETTING_URL", "http://user:secret@slskd:5030", "slskd server URL"},
		{"HOLYARRS_PLUGIN_SETTING_URL", "http://slskd:5030/?key=secret", "slskd server URL"},
		{"HOLYARRS_PLUGIN_SETTING_URL", "http:///path", "slskd server URL"},
		{"HOLYARRS_PLUGIN_TARGET", "", "plugin target"},
		{"HOLYARRS_PLUGIN_SETTING_API_KEY", " ", "API key"},
		{"HOLYARRS_PLUGIN_TOKEN", "", "API key"},
		{"HOLYARRS_PLUGIN_SETTING_DOWNLOAD_DIR", "downloads", "Download directory"},
		{"HOLYARRS_PLUGIN_SETTING_DOWNLOAD_DIR", `/C:\downloads`, "Download directory"},
		{"HOLYARRS_PLUGIN_SETTING_DOWNLOAD_DIR", "/down\x01loads", "Download directory"},
		{"HOLYARRS_PLUGIN_DATA", "", "data directory"},
	} {
		t.Run(tc.env+"="+tc.value, func(t *testing.T) {
			valid(t)
			t.Setenv(tc.env, tc.value)
			_, err := configured()
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("error %v, want %q without secrets", err, tc.want)
			}
		})
	}
	t.Run("corrupt state", func(t *testing.T) {
		valid(t)
		dir := t.TempDir()
		t.Setenv("HOLYARRS_PLUGIN_DATA", dir)
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := configured(); err == nil || !strings.Contains(err.Error(), "restore state.json") {
			t.Fatalf("error %v", err)
		}
	})
}

// The plugin catalog refuses longer texts, which is only noticed after a release.
func TestManifestFitsCatalogLimits(t *testing.T) {
	var m struct {
		HowItWorks []string `json:"how_it_works"`
		WhatsNew   string   `json:"whats_new"`
	}
	if err := json.Unmarshal(pluginManifest, &m); err != nil || len(m.HowItWorks) == 0 {
		t.Fatalf("manifest: %+v %v", m, err)
	}
	if n := utf8.RuneCountInString(m.WhatsNew); n == 0 || n > 300 {
		t.Errorf("whats_new has %d characters, limit 300", n)
	}
	for i, step := range m.HowItWorks {
		if n := utf8.RuneCountInString(step); n > 160 {
			t.Errorf("how_it_works step %d has %d characters, limit 160", i+1, n)
		}
	}
}
