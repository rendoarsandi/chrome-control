package config

import "testing"

func mapLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestReadConfigDefaults(t *testing.T) {
	cfg, err := ReadConfig(mapLookup(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Endpoint != "http://127.0.0.1:9222" || !cfg.AutoADB || cfg.ToolMode != "full" || cfg.SnapshotFormat != "compact" || cfg.AllowConsoleMessages || cfg.AllowLocalHTTP || cfg.ActionTimeout != 8000 || cfg.RequestTimeout != 30000 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestReadConfigCustomAndValidation(t *testing.T) {
	cfg, err := ReadConfig(mapLookup(map[string]string{
		"CHROME_CDP_URL":            "ws://127.0.0.1:9333/devtools/browser/1",
		"CHROME_AUTO_ADB":               "0",
		"ANDROID_SERIAL":                "192.168.1.5:39123",
		"CHROME_ALLOWED_ADB_HOSTS":      "192.168.1.50, [::1], adb.internal",
		"CHROME_TOOL_MODE":              "compact",
		"CHROME_SNAPSHOT_FORMAT":        "json",
		"CHROME_ALLOW_CONSOLE_MESSAGES": "1",
		"CHROME_ALLOWED_DIRS":           `["/tmp/exports","/tmp/uploads"]`,
		"CHROME_ALLOW_LOCAL_HTTP":       "1",
		"CHROME_HELPER_FILES":           `["/tmp/a.js"]`,
		"CHROME_HELPER_DIR":             "/tmp/helpers",
		"CHROME_FLOW_DIR":               "/tmp/flows",
		"CHROME_ACTION_TIMEOUT_MS":      "5000",
		"CHROME_REQUEST_TIMEOUT_MS":     "25000",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.AutoADB || cfg.ToolMode != "compact" || cfg.SnapshotFormat != "json" || !cfg.AllowConsoleMessages || !cfg.AllowLocalHTTP || cfg.FlowDir != "/tmp/flows" || cfg.HelperDir != "/tmp/helpers" || len(cfg.HelperFiles) != 1 || len(cfg.AllowedDirs) != 2 || len(cfg.AllowedADBHosts) != 3 || cfg.AllowedADBHosts[0] != "192.168.1.50" || cfg.AllowedADBHosts[1] != "::1" || cfg.AllowedADBHosts[2] != "adb.internal" {
		t.Fatalf("unexpected custom config: %+v", cfg)
	}

	// Colon-separated CHROME_ALLOWED_DIRS should also parse.
	cfg2, err := ReadConfig(mapLookup(map[string]string{
		"CHROME_ALLOWED_DIRS": "/tmp/one:/tmp/two",
	}))
	if err != nil || len(cfg2.AllowedDirs) != 2 || cfg2.AllowedDirs[0] != "/tmp/one" || cfg2.AllowedDirs[1] != "/tmp/two" {
		t.Fatalf("unexpected path-list CHROME_ALLOWED_DIRS: cfg=%+v err=%v", cfg2, err)
	}

	badCases := []map[string]string{
		{"CHROME_CDP_URL": "ftp://127.0.0.1:9222"},
		{"CHROME_AUTO_ADB": "yes"},
		{"CHROME_ALLOWED_ADB_HOSTS": " , , "},
		{"CHROME_ALLOWED_ADB_HOSTS": "bad host"},
		{"CHROME_TOOL_MODE": "minimal"},
		{"CHROME_SNAPSHOT_FORMAT": "yaml"},
		{"CHROME_ALLOW_CONSOLE_MESSAGES": "yes"},
		{"CHROME_ALLOWED_DIRS": `["relative/dir"]`},
		{"CHROME_ALLOWED_DIRS": "relative/dir"},
		{"CHROME_ALLOWED_DIRS": "[not-json"},
		{"CHROME_ALLOW_LOCAL_HTTP": "yes"},
		{"CHROME_HELPER_FILES": "not-json"},
		{"CHROME_HELPER_FILES": `["relative.js"]`},
		{"CHROME_HELPER_DIR": "relative/helpers"},
		{"CHROME_FLOW_DIR": "relative/path"},
		{"CHROME_ACTION_TIMEOUT_MS": "100"},
		{"CHROME_REQUEST_TIMEOUT_MS": "999999"},
	}
	for i, tc := range badCases {
		if _, err := ReadConfig(mapLookup(tc)); err == nil {
			t.Errorf("case %d (%v): expected error, got nil", i, tc)
		}
	}
}
