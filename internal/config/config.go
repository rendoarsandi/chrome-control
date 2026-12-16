package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds validated runtime configuration for chrome-control-mcp.
type Config struct {
	Endpoint             string
	AutoADB              bool
	Serial               string
	AllowedADBHosts      []string
	Package              string
	Socket               string
	ToolMode             string
	SnapshotFormat       string
	AllowConsoleMessages bool
	AllowedDirs          []string
	AllowLocalHTTP       bool
	HelperFiles          []string
	HelperDir            string
	FlowDir              string
	ActionTimeout        int // milliseconds
	RequestTimeout       int // milliseconds
}

// ReadConfig parses configuration from an environment lookup function (or os.LookupEnv if nil).
func ReadConfig(lookup func(string) (string, bool)) (Config, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	get := func(key string) (string, bool) {
		v, ok := lookup(key)
		if !ok || v == "" {
			return "", false
		}
		return v, true
	}

	readInt := func(key string, fallback, minVal, maxVal int) (int, error) {
		raw, ok := lookup(key)
		if !ok || raw == "" {
			return fallback, nil
		}
		v, err := strconv.Atoi(raw)
		if err != nil || v < minVal || v > maxVal {
			return 0, fmt.Errorf("%s must be an integer between %d and %d.", key, minVal, maxVal)
		}
		return v, nil
	}

	endpoint := "http://127.0.0.1:9222"
	if v, ok := get("CHROME_CDP_URL"); ok {
		endpoint = v
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https" && parsed.Scheme != "ws" && parsed.Scheme != "wss") || parsed.Host == "" {
		return Config{}, fmt.Errorf("CHROME_CDP_URL must be an HTTP or WebSocket CDP endpoint.")
	}

	autoADB := true
	if v, ok := get("CHROME_AUTO_ADB"); ok {
		if v != "0" && v != "1" {
			return Config{}, fmt.Errorf("CHROME_AUTO_ADB must be 0 or 1.")
		}
		autoADB = v != "0"
	}

	toolMode := "full"
	if v, ok := get("CHROME_TOOL_MODE"); ok {
		if v != "full" && v != "compact" {
			return Config{}, fmt.Errorf("CHROME_TOOL_MODE must be full or compact.")
		}
		toolMode = v
	}

	snapshotFormat := "compact"
	if v, ok := get("CHROME_SNAPSHOT_FORMAT"); ok {
		if v != "compact" && v != "json" {
			return Config{}, fmt.Errorf("CHROME_SNAPSHOT_FORMAT must be compact or json.")
		}
		snapshotFormat = v
	}

	allowConsoleMessages := false
	if v, ok := get("CHROME_ALLOW_CONSOLE_MESSAGES"); ok {
		if v != "0" && v != "1" {
			return Config{}, fmt.Errorf("CHROME_ALLOW_CONSOLE_MESSAGES must be 0 or 1.")
		}
		allowConsoleMessages = v == "1"
	}

	var allowedDirs []string
	if raw, ok := get("CHROME_ALLOWED_DIRS"); ok {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "[") {
			if err := json.Unmarshal([]byte(trimmed), &allowedDirs); err != nil {
				return Config{}, fmt.Errorf("CHROME_ALLOWED_DIRS must be a JSON array or path-list of absolute directory paths.")
			}
		} else {
			for _, part := range filepath.SplitList(trimmed) {
				part = strings.TrimSpace(part)
				if part != "" {
					allowedDirs = append(allowedDirs, part)
				}
			}
		}
		if len(allowedDirs) > 32 {
			return Config{}, fmt.Errorf("CHROME_ALLOWED_DIRS supports at most 32 directory paths.")
		}
		for i, d := range allowedDirs {
			if !strings.HasPrefix(d, "/") || len(d) > 4096 {
				return Config{}, fmt.Errorf("CHROME_ALLOWED_DIRS entries must be absolute directory paths.")
			}
			allowedDirs[i] = filepath.Clean(d)
		}
	}

	allowLocalHTTP := false
	if v, ok := get("CHROME_ALLOW_LOCAL_HTTP"); ok {
		if v != "0" && v != "1" {
			return Config{}, fmt.Errorf("CHROME_ALLOW_LOCAL_HTTP must be 0 or 1.")
		}
		allowLocalHTTP = v == "1"
	}

	var helperFiles []string
	if raw, ok := get("CHROME_HELPER_FILES"); ok {
		if err := json.Unmarshal([]byte(raw), &helperFiles); err != nil {
			return Config{}, fmt.Errorf("CHROME_HELPER_FILES must be a JSON array of at most five paths.")
		}
		if len(helperFiles) > 5 {
			return Config{}, fmt.Errorf("CHROME_HELPER_FILES must be a JSON array of at most five paths.")
		}
		for i, p := range helperFiles {
			if !strings.HasPrefix(p, "/") || len(p) > 4096 {
				return Config{}, fmt.Errorf("CHROME_HELPER_FILES entries must be absolute file paths.")
			}
			helperFiles[i] = filepath.Clean(p)
		}
	}

	helperDir := ""
	if v, ok := get("CHROME_HELPER_DIR"); ok {
		if !strings.HasPrefix(v, "/") || len(v) > 4096 {
			return Config{}, fmt.Errorf("CHROME_HELPER_DIR must be an absolute directory path.")
		}
		helperDir = filepath.Clean(v)
	}

	flowDir := ""
	if v, ok := get("CHROME_FLOW_DIR"); ok {
		if !strings.HasPrefix(v, "/") || len(v) > 4096 {
			return Config{}, fmt.Errorf("CHROME_FLOW_DIR must be an absolute directory path.")
		}
		flowDir = filepath.Clean(v)
	}

	actionTimeout, err := readInt("CHROME_ACTION_TIMEOUT_MS", 8000, 1000, 30000)
	if err != nil {
		return Config{}, err
	}
	requestTimeout, err := readInt("CHROME_REQUEST_TIMEOUT_MS", 30000, 10000, 60000)
	if err != nil {
		return Config{}, err
	}

	pkg := "com.android.chrome"
	if v, ok := get("CHROME_ANDROID_PACKAGE"); ok {
		pkg = v
	}
	socket := "chrome_devtools_remote"
	if v, ok := get("CHROME_DEVTOOLS_SOCKET"); ok {
		socket = v
	}
	serial, _ := get("ANDROID_SERIAL")

	var allowedADBHosts []string
	if raw, ok := get("CHROME_ALLOWED_ADB_HOSTS"); ok {
		for _, part := range strings.Split(raw, ",") {
			h := strings.TrimSpace(part)
			if h == "" {
				continue
			}
			if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
				h = h[1 : len(h)-1]
			}
			if h == "" || strings.ContainsAny(h, " \t\r\n/") {
				return Config{}, fmt.Errorf("CHROME_ALLOWED_ADB_HOSTS must be a comma-separated list of hostnames or IP addresses.")
			}
			allowedADBHosts = append(allowedADBHosts, h)
		}
		if len(allowedADBHosts) == 0 {
			return Config{}, fmt.Errorf("CHROME_ALLOWED_ADB_HOSTS must be a comma-separated list of hostnames or IP addresses.")
		}
	}

	return Config{
		Endpoint:             endpoint,
		AutoADB:              autoADB,
		Serial:               serial,
		AllowedADBHosts:      allowedADBHosts,
		Package:              pkg,
		Socket:               socket,
		ToolMode:             toolMode,
		SnapshotFormat:       snapshotFormat,
		AllowConsoleMessages: allowConsoleMessages,
		AllowedDirs:          allowedDirs,
		AllowLocalHTTP:       allowLocalHTTP,
		HelperFiles:          helperFiles,
		HelperDir:            helperDir,
		FlowDir:              flowDir,
		ActionTimeout:        actionTimeout,
		RequestTimeout:       requestTimeout,
	}, nil
}
