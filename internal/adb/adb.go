package adb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/config"
	"github.com/rendoarsandi/chrome-control/internal/errs"
)

// Runner executes an external command with bounded output and context cancellation.
type Runner func(ctx context.Context, name string, args []string) (stdout, stderr string, err error)

// BytesRunner executes an external command returning bounded raw bytes (e.g. for screencap PNG).
type BytesRunner func(ctx context.Context, name string, args []string) (stdout []byte, stderr string, err error)

// DefaultRunner executes commands via exec.CommandContext using argument arrays.
func DefaultRunner(ctx context.Context, name string, args []string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &limitedWriter{buf: &outBuf, max: 256 * 1024}
	cmd.Stderr = &limitedWriter{buf: &errBuf, max: 64 * 1024}
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// DefaultBytesRunner executes commands via exec.CommandContext with a 16 MiB stdout cap for binary output.
func DefaultBytesRunner(ctx context.Context, name string, args []string) ([]byte, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &limitedWriter{buf: &outBuf, max: 16 * 1024 * 1024}
	cmd.Stderr = &limitedWriter{buf: &errBuf, max: 64 * 1024}
	err := cmd.Run()
	return outBuf.Bytes(), errBuf.String(), err
}

type limitedWriter struct {
	buf *bytes.Buffer
	max int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	rem := w.max - w.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			w.buf.Write(p[:rem])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

// CanForward reports whether the endpoint is a local HTTP/WebSocket address suitable for ADB port forwarding.
func CanForward(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "ws" {
		return false
	}
	host := u.Hostname()
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

var (
	wirelessPattern    = regexp.MustCompile(`^(?:\[[\da-fA-F:]+\]|[\w.-]+):\d{1,5}$`)
	noDevicePattern    = regexp.MustCompile(`(?i)error:\s*no such device\b`)
	mdnsHeader         = regexp.MustCompile(`(?i)^list of discovered`)
	connectFailPattern = regexp.MustCompile(`(?i)\b(?:failed|cannot|unable)\s+to\s+connect\b`)
)

// MDNSService represents a wireless debugging service advertised over mDNS.
type MDNSService struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Address string `json:"address"`
}

// ForwardResult summarizes a successful ADB port-forwarding setup.
type ForwardResult struct {
	Serial string
	Port   int
}

// ResolveOptions controls ADB device selection, wireless target validation, and auto-connect behavior.
type ResolveOptions struct {
	// ConfiguredSerial is the operator-configured ANDROID_SERIAL baseline (trusted).
	ConfiguredSerial string
	// RequestedSerial is an untrusted client-supplied android_serial (e.g. from MCP tool args).
	RequestedSerial string
	// AllowedHosts is an operator-configured allowlist of wireless ADB hosts/IPs (CHROME_ALLOWED_ADB_HOSTS).
	AllowedHosts []string
	// AutoADB reports whether automatic adb disconnect/connect is enabled (CHROME_AUTO_ADB).
	AutoADB bool
	// Reconnect forces disconnect+connect for wireless targets.
	Reconnect bool
}

// ResolveDevice locates and connects to an authorized ADB device (including mDNS wireless discovery
// and port-rotation fallback when an explicit wireless IP:port goes stale).
func ResolveDevice(ctx context.Context, configuredSerial string, run Runner, reconnect bool) (string, error) {
	return ResolveDeviceWithOptions(ctx, ResolveOptions{
		ConfiguredSerial: configuredSerial,
		AutoADB:          true,
		Reconnect:        reconnect,
	}, run)
}

// ResolveDeviceWithOptions locates and connects to an authorized ADB device while validating
// untrusted client-supplied android_serial targets against adb devices, mDNS services,
// the operator-configured ANDROID_SERIAL host, and CHROME_ALLOWED_ADB_HOSTS.
func ResolveDeviceWithOptions(ctx context.Context, opts ResolveOptions, run Runner) (string, error) {
	if run == nil {
		run = DefaultRunner
	}

	runADB := func(timeout time.Duration, args ...string) (string, string, error) {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		tctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return run(tctx, "adb", args)
	}

	requested := strings.TrimSpace(opts.RequestedSerial)
	configured := strings.TrimSpace(opts.ConfiguredSerial)
	serial := configured
	alreadyConnected := false

	if requested != "" {
		isWireless, inDevices, err := validateRequestedTarget(runADB, requested, configured, opts.AllowedHosts)
		if err != nil {
			return "", err
		}
		if isWireless && !opts.AutoADB {
			if inDevices && !opts.Reconnect {
				alreadyConnected = true
			} else {
				return "", errs.New(
					"AUTO_ADB_DISABLED",
					"Connecting or reconnecting wireless ADB targets requires CHROME_AUTO_ADB=1.",
					"Enable CHROME_AUTO_ADB=1 or connect the device manually with adb connect.",
					map[string]any{"target": requested},
				)
			}
		}
		serial = requested
	} else if serial == "" {
		stdout, _, err := runADB(5*time.Second, "devices")
		if err != nil {
			return "", wrapADBError(err)
		}
		devices := parseAuthorizedDevices(stdout)
		if len(devices) != 1 {
			var mdnsServices []MDNSService
			var connectable []MDNSService
			if len(devices) == 0 {
				if mdnsOut, _, merr := runADB(2500*time.Millisecond, "mdns", "services"); merr == nil {
					mdnsServices = parseMDNSServices(mdnsOut)
					connectable = connectableMDNSServices(mdnsServices)
					if opts.AutoADB && len(connectable) > 0 && uniqueMDNSDevice(connectable) {
						for _, svc := range connectable {
							cOut, cStderr, cErr := runADB(5*time.Second, "connect", svc.Address)
							if adbConnectFailed(cOut, cStderr, cErr) {
								continue
							}
							if dOut, _, dErr := runADB(5*time.Second, "devices"); dErr == nil {
								updated := parseAuthorizedDevices(dOut)
								if len(updated) == 1 {
									devices = updated
									serial = updated[0]
									alreadyConnected = true
									break
								}
								if len(updated) > 1 {
									devices = updated
									break
								}
							}
						}
					}
				}
			}

			if serial == "" {
				msg := "No authorized ADB device is connected."
				recovery := "Pair and connect wireless debugging, then check adb devices. See the README Termux setup."
				if len(devices) > 1 {
					msg = "Multiple authorized ADB devices are connected."
					recovery = "Set ANDROID_SERIAL to the intended device serial from adb devices."
				} else if len(connectable) > 0 {
					recovery = fmt.Sprintf(`Discovered wireless ADB services via mDNS. Call browser_status or app_status with android_serial set to the connect address (e.g. %q).`, connectable[0].Address)
				} else if len(mdnsServices) > 0 {
					recovery = fmt.Sprintf(`Discovered wireless ADB services via mDNS. Call browser_status or app_status with android_serial set to the connect address (e.g. %q).`, mdnsServices[0].Address)
				}
				details := map[string]any{"devices": devices}
				if devices == nil {
					details["devices"] = []string{}
				}
				if len(mdnsServices) > 0 {
					details["mdns_services"] = mdnsServices
				}
				return "", errs.New("ADB_DEVICE_REQUIRED", msg, recovery, details)
			}
		} else {
			serial = devices[0]
		}
	} else {
		_, _, isWireless, parseErr := parseWirelessTarget(serial)
		if isWireless && parseErr != nil {
			return "", parseErr
		}
		if isWireless && !opts.AutoADB {
			alreadyConnected = true
		}
	}

	_, _, isWireless, parseErr := parseWirelessTarget(serial)
	if isWireless && parseErr != nil {
		return "", parseErr
	}
	if isWireless && !alreadyConnected {
		if opts.Reconnect {
			_, stderr, err := runADB(5*time.Second, "disconnect", serial)
			if err != nil {
				if ctx.Err() != nil || (!noDevicePattern.MatchString(stderr) && !noDevicePattern.MatchString(err.Error())) {
					return "", wrapADBError(err)
				}
			}
		}
		out, stderr, err := runADB(5*time.Second, "connect", serial)
		if adbConnectFailed(out, stderr, err) {
			connected := false
			if mdnsOut, _, merr := runADB(2500*time.Millisecond, "mdns", "services"); merr == nil {
				var sameHostSvcs []MDNSService
				for _, svc := range connectableMDNSServices(parseMDNSServices(mdnsOut)) {
					if sameHost(svc.Address, serial) && !sameEndpoint(svc.Address, serial) {
						sameHostSvcs = append(sameHostSvcs, svc)
					}
				}
				if len(sameHostSvcs) > 0 && uniqueMDNSDevice(sameHostSvcs) {
					for _, cand := range sameHostSvcs {
						cOut, cStderr, cErr := runADB(5*time.Second, "connect", cand.Address)
						if !adbConnectFailed(cOut, cStderr, cErr) {
							serial = cand.Address
							connected = true
							break
						}
					}
				}
			}
			if !connected {
				if err == nil {
					detail := strings.TrimSpace(out + " " + stderr)
					if detail == "" {
						detail = "adb connect failed"
					}
					err = errors.New(detail)
				}
				return "", wrapADBError(err)
			}
		}
	}
	return serial, nil
}

// ForwardChrome wakes Chrome on the target Android device and establishes local ADB port forwarding.
func ForwardChrome(ctx context.Context, cfg config.Config, run Runner, reconnect bool) (ForwardResult, error) {
	return ForwardChromeWithOptions(ctx, cfg, ResolveOptions{
		ConfiguredSerial: cfg.Serial,
		AllowedHosts:     cfg.AllowedADBHosts,
		AutoADB:          cfg.AutoADB,
		Reconnect:        reconnect,
	}, run)
}

// ForwardChromeWithOptions wakes Chrome on the target Android device using explicit ResolveOptions
// and establishes local ADB port forwarding.
func ForwardChromeWithOptions(ctx context.Context, cfg config.Config, opts ResolveOptions, run Runner) (ForwardResult, error) {
	if run == nil {
		run = DefaultRunner
	}
	if !CanForward(cfg.Endpoint) {
		return ForwardResult{}, errs.New(
			"CDP_UNAVAILABLE",
			"The configured remote CDP endpoint is unreachable.",
			"Check CHROME_CDP_URL and the forwarding tunnel on the machine running this server.",
			nil,
		)
	}
	u, _ := url.Parse(cfg.Endpoint)

	serial, err := ResolveDeviceWithOptions(ctx, opts, run)
	if err != nil {
		return ForwardResult{}, err
	}

	runADB := func(timeout time.Duration, args ...string) (string, string, error) {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		tctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return run(tctx, "adb", args)
	}

	if _, _, err := runADB(5*time.Second,
		"-s", serial, "shell", "am", "start",
		"-a", "android.intent.action.MAIN",
		"-c", "android.intent.category.LAUNCHER",
		"-p", cfg.Package,
	); err != nil {
		return ForwardResult{}, wrapADBError(err)
	}

	portStr := u.Port()
	if portStr == "" {
		portStr = "80"
	}
	if _, _, err := runADB(5*time.Second, "-s", serial, "forward", "tcp:"+portStr, "localabstract:"+cfg.Socket); err != nil {
		return ForwardResult{}, wrapADBError(err)
	}
	port, _ := strconv.Atoi(portStr)
	return ForwardResult{Serial: serial, Port: port}, nil
}

func parseAuthorizedDevices(stdout string) []string {
	var devices []string
	for _, line := range strings.Split(stdout, "\n") {
		parts := strings.Fields(strings.TrimSpace(line))
		if len(parts) >= 2 && parts[1] == "device" {
			devices = append(devices, parts[0])
		}
	}
	return devices
}

func parseMDNSServices(stdout string) []MDNSService {
	var svcs []MDNSService
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || mdnsHeader.MatchString(line) {
			continue
		}
		parts := strings.Fields(line)
		var addr string
		for _, p := range parts {
			if wirelessPattern.MatchString(p) {
				addr = p
				break
			}
		}
		if addr != "" {
			svcType := ""
			if len(parts) > 1 {
				svcType = parts[1]
			}
			svcs = append(svcs, MDNSService{
				Name:    parts[0],
				Type:    svcType,
				Address: addr,
			})
		}
	}
	return svcs
}

func connectableMDNSServices(services []MDNSService) []MDNSService {
	var out []MDNSService
	seen := make(map[string]bool, len(services))
	for _, svc := range services {
		t := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(svc.Type)), ".")
		if strings.Contains(t, "pairing") {
			continue
		}
		if t != "" && t != "_adb-tls-connect._tcp" && t != "_adb._tcp" {
			continue
		}
		if svc.Address == "" || seen[svc.Address] {
			continue
		}
		seen[svc.Address] = true
		out = append(out, svc)
	}
	return out
}

func adbConnectFailed(stdout, stderr string, err error) bool {
	if err != nil {
		return true
	}
	return connectFailPattern.MatchString(stdout) || connectFailPattern.MatchString(stderr)
}

func targetNotAllowedError(target, reason string) error {
	msg := fmt.Sprintf("ADB target %q is not allowed.", target)
	if reason != "" {
		msg = fmt.Sprintf("ADB target %q is not allowed: %s", target, reason)
	}
	return errs.New(
		"ADB_TARGET_NOT_ALLOWED",
		msg,
		"Use an already authorized device from adb devices, an endpoint advertised by adb mdns services, or configure ANDROID_SERIAL / CHROME_ALLOWED_ADB_HOSTS in the MCP server environment.",
		map[string]any{"target": target},
	)
}

func parseWirelessTarget(serial string) (host string, port int, isWireless bool, err error) {
	s := strings.TrimSpace(serial)
	if s == "" {
		return "", 0, false, nil
	}
	h, pStr, splitErr := net.SplitHostPort(s)
	if splitErr != nil {
		if wirelessPattern.MatchString(s) {
			return "", 0, true, targetNotAllowedError(s, "invalid host:port format.")
		}
		return "", 0, false, nil
	}
	if h == "" || strings.ContainsAny(h, " \t\r\n") {
		return "", 0, true, targetNotAllowedError(s, "invalid host.")
	}
	p, perr := strconv.ParseUint(pStr, 10, 16)
	if perr != nil || p < 1 || p > 65535 {
		return "", 0, true, targetNotAllowedError(s, "port must be between 1 and 65535.")
	}
	return h, int(p), true, nil
}

func validateRequestedTarget(
	runADB func(timeout time.Duration, args ...string) (string, string, error),
	requested, configured string,
	allowedHosts []string,
) (isWireless bool, inDevices bool, err error) {
	host, _, wireless, parseErr := parseWirelessTarget(requested)
	if parseErr != nil {
		return true, false, parseErr
	}

	if !wireless {
		if configured != "" && requested == configured {
			return false, true, nil
		}
		stdout, _, derr := runADB(5*time.Second, "devices")
		if derr != nil {
			return false, false, wrapADBError(derr)
		}
		for _, dev := range parseAuthorizedDevices(stdout) {
			if dev == requested {
				return false, true, nil
			}
		}
		return false, false, targetNotAllowedError(requested, "device is not an authorized entry in adb devices.")
	}

	// Wireless target: check adb devices first so we also know if it is already connected.
	if stdout, _, derr := runADB(5*time.Second, "devices"); derr == nil {
		for _, dev := range parseAuthorizedDevices(stdout) {
			if dev == requested || sameEndpoint(dev, requested) {
				return true, true, nil
			}
		}
	}

	// Allow same host as operator-configured ANDROID_SERIAL (wireless port rotation).
	if configured != "" && sameHost(requested, configured) {
		return true, false, nil
	}

	// Allow explicit operator-configured host allowlist (CHROME_ALLOWED_ADB_HOSTS).
	if hostAllowed(host, allowedHosts) {
		return true, false, nil
	}

	// Allow connectable endpoints advertised by adb mdns services.
	if mdnsOut, _, merr := runADB(2500*time.Millisecond, "mdns", "services"); merr == nil {
		for _, svc := range connectableMDNSServices(parseMDNSServices(mdnsOut)) {
			if svc.Address == requested || sameEndpoint(svc.Address, requested) {
				return true, false, nil
			}
		}
	}

	return true, false, targetNotAllowedError(requested, "not an authorized ADB device, mDNS-discovered wireless endpoint, or allowlisted host.")
}

func hostsEqual(a, b string) bool {
	ha := strings.TrimSpace(a)
	hb := strings.TrimSpace(b)
	if strings.HasPrefix(ha, "[") && strings.HasSuffix(ha, "]") {
		ha = ha[1 : len(ha)-1]
	}
	if strings.HasPrefix(hb, "[") && strings.HasSuffix(hb, "]") {
		hb = hb[1 : len(hb)-1]
	}
	if ha == "" || hb == "" {
		return false
	}
	if ipA, ipB := net.ParseIP(ha), net.ParseIP(hb); ipA != nil && ipB != nil {
		return ipA.Equal(ipB)
	}
	return strings.EqualFold(ha, hb)
}

func hostAllowed(host string, allowedHosts []string) bool {
	for _, allowed := range allowedHosts {
		if hostsEqual(host, allowed) {
			return true
		}
	}
	return false
}

func sameHost(a, b string) bool {
	ha, _, errA := net.SplitHostPort(strings.TrimSpace(a))
	hb, _, errB := net.SplitHostPort(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return false
	}
	return hostsEqual(ha, hb)
}

func sameEndpoint(a, b string) bool {
	ha, pa, okA, errA := parseWirelessTarget(a)
	hb, pb, okB, errB := parseWirelessTarget(b)
	if errA != nil || errB != nil || !okA || !okB {
		return false
	}
	return pa == pb && hostsEqual(ha, hb)
}

func uniqueMDNSDevice(services []MDNSService) bool {
	if len(services) <= 1 {
		return len(services) == 1
	}
	first := services[0].Name
	if first == "" {
		return false
	}
	for _, s := range services[1:] {
		if s.Name != first {
			return false
		}
	}
	return true
}

func wrapADBError(err error) error {
	var ce *errs.ControlError
	if errors.As(err, &ce) {
		return ce
	}
	return errs.New(
		"ADB_FAILED",
		fmt.Sprintf("ADB setup failed: %s", err.Error()),
		"Check adb devices and keep Chrome open. If the wireless port changed, call browser_status with android_serial set to the current address (IP:port). Pair again only if authorization was revoked.",
		nil,
	)
}
