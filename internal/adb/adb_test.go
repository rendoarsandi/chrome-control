package adb

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rendoarsandi/chrome-control/internal/config"
	"github.com/rendoarsandi/chrome-control/internal/errs"
)

func TestCanForward(t *testing.T) {
	if !CanForward("http://127.0.0.1:9222") || !CanForward("ws://localhost:9222/dev") || !CanForward("http://[::1]:9222") {
		t.Fatal("expected local endpoints to be forwardable")
	}
	if CanForward("https://127.0.0.1:9222") || CanForward("http://192.168.1.5:9222") {
		t.Fatal("expected remote/https endpoints not to be forwardable")
	}
}

func TestForwardChromeMultipleDevicesRejected(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) > 0 && args[0] == "devices" {
			return "List of devices attached\nSER1\tdevice\nSER2\tdevice\n", "", nil
		}
		return "", "", nil
	}
	_, err := ForwardChromeWithOptions(context.Background(), cfg, ResolveOptions{
		ConfiguredSerial: cfg.Serial,
		AllowedHosts:     cfg.AllowedADBHosts,
		AutoADB:          cfg.AutoADB,
		Reconnect:        false,
	}, runner)
	var ce *errs.ControlError
	if !errors.As(err, &ce) || ce.Code != "ADB_DEVICE_REQUIRED" {
		t.Fatalf("expected ADB_DEVICE_REQUIRED, got %v", err)
	}
}

func TestForwardChromeZeroDevicesMDNS(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) > 0 && args[0] == "devices" {
			return "List of devices attached\n\n", "", nil
		}
		if len(args) >= 2 && args[0] == "mdns" && args[1] == "services" {
			return "List of discovered mdns services\nadb-phone\t_adb-tls-connect._tcp\t192.168.1.42:41234\n", "", nil
		}
		return "", "", nil
	}
	_, err := ForwardChromeWithOptions(context.Background(), cfg, ResolveOptions{
		ConfiguredSerial: cfg.Serial,
		AllowedHosts:     cfg.AllowedADBHosts,
		AutoADB:          cfg.AutoADB,
		Reconnect:        false,
	}, runner)
	var ce *errs.ControlError
	if !errors.As(err, &ce) || ce.Code != "ADB_DEVICE_REQUIRED" {
		t.Fatalf("expected ADB_DEVICE_REQUIRED, got %v", err)
	}
	if !strings.Contains(ce.Recovery, "192.168.1.42:41234") {
		t.Fatalf("expected mDNS address in recovery guidance, got %q", ce.Recovery)
	}
	svcs, ok := ce.Details["mdns_services"].([]MDNSService)
	if !ok || len(svcs) != 1 || svcs[0].Address != "192.168.1.42:41234" {
		t.Fatalf("unexpected mdns_services: %#v", ce.Details["mdns_services"])
	}
}

func TestForwardChromeWirelessReconnect(t *testing.T) {
	cfg, _ := config.ReadConfig(func(k string) (string, bool) {
		if k == "ANDROID_SERIAL" {
			return "192.168.1.50:40123", true
		}
		return "", false
	})
	var calls [][]string
	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) > 0 && args[0] == "disconnect" {
			return "", "error: no such device '192.168.1.50:40123'", errors.New("exit status 1")
		}
		return "connected", "", nil
	}
	res, err := ForwardChromeWithOptions(context.Background(), cfg, ResolveOptions{
		ConfiguredSerial: cfg.Serial,
		AllowedHosts:     cfg.AllowedADBHosts,
		AutoADB:          cfg.AutoADB,
		Reconnect:        true,
	}, runner)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Serial != "192.168.1.50:40123" || res.Port != 9222 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(calls) != 4 || calls[0][0] != "disconnect" || calls[1][0] != "connect" || calls[2][2] != "shell" || calls[3][2] != "forward" {
		t.Fatalf("unexpected adb call sequence: %v", calls)
	}
}

func TestForwardChromeAutoConnectsSingleMDNS(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	connected := false
	var calls [][]string
	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		calls = append(calls, append([]string(nil), args...))
		switch {
		case len(args) > 0 && args[0] == "devices":
			if connected {
				return "List of devices attached\n192.168.1.42:41234\tdevice\n", "", nil
			}
			return "List of devices attached\n\n", "", nil
		case len(args) >= 2 && args[0] == "mdns" && args[1] == "services":
			return "List of discovered mdns services\nadb-phone\t_adb-tls-pairing._tcp\t192.168.1.42:37777\nadb-phone\t_adb-tls-connect._tcp\t192.168.1.42:41234\n", "", nil
		case len(args) >= 2 && args[0] == "connect":
			if args[1] != "192.168.1.42:41234" {
				t.Fatalf("unexpected connect target (must skip pairing service): %q", args[1])
			}
			connected = true
			return "connected to 192.168.1.42:41234", "", nil
		}
		return "", "", nil
	}
	res, err := ForwardChromeWithOptions(context.Background(), cfg, ResolveOptions{
		ConfiguredSerial: cfg.Serial,
		AllowedHosts:     cfg.AllowedADBHosts,
		AutoADB:          cfg.AutoADB,
		Reconnect:        false,
	}, runner)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Serial != "192.168.1.42:41234" || res.Port != 9222 {
		t.Fatalf("unexpected result: %+v", res)
	}
	connectCount := 0
	for _, c := range calls {
		if len(c) > 0 && c[0] == "connect" {
			connectCount++
		}
	}
	if connectCount != 1 {
		t.Fatalf("expected exactly 1 connect call (no duplicate connect), got %d (%v)", connectCount, calls)
	}
}

func TestForwardChromeMultipleMDNSRejected(t *testing.T) {
	cfg, _ := config.ReadConfig(func(string) (string, bool) { return "", false })
	var connectCalled bool
	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		if len(args) > 0 && args[0] == "devices" {
			return "List of devices attached\n\n", "", nil
		}
		if len(args) >= 2 && args[0] == "mdns" && args[1] == "services" {
			return "List of discovered mdns services\nphone-a\t_adb-tls-connect._tcp\t192.168.1.42:41234\nphone-b\t_adb-tls-connect._tcp\t192.168.1.43:41235\n", "", nil
		}
		if len(args) > 0 && args[0] == "connect" {
			connectCalled = true
		}
		return "", "", nil
	}
	_, err := ForwardChromeWithOptions(context.Background(), cfg, ResolveOptions{
		ConfiguredSerial: cfg.Serial,
		AllowedHosts:     cfg.AllowedADBHosts,
		AutoADB:          cfg.AutoADB,
		Reconnect:        false,
	}, runner)
	var ce *errs.ControlError
	if !errors.As(err, &ce) || ce.Code != "ADB_DEVICE_REQUIRED" {
		t.Fatalf("expected ADB_DEVICE_REQUIRED, got %v", err)
	}
	if connectCalled {
		t.Fatal("expected no adb connect call when multiple distinct mDNS devices exist")
	}
}

func TestForwardChromeWirelessPortRotationFallback(t *testing.T) {
	cfg, _ := config.ReadConfig(func(k string) (string, bool) {
		if k == "ANDROID_SERIAL" {
			return "192.168.1.42:39000", true
		}
		return "", false
	})
	var calls [][]string
	runner := func(_ context.Context, _ string, args []string) (string, string, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) >= 2 && args[0] == "connect" {
			if args[1] == "192.168.1.42:39000" {
				return "failed to connect to '192.168.1.42:39000': Connection refused", "", nil
			}
			if args[1] == "192.168.1.42:41234" {
				return "connected to 192.168.1.42:41234", "", nil
			}
		}
		if len(args) >= 2 && args[0] == "mdns" && args[1] == "services" {
			return "List of discovered mdns services\nadb-phone\t_adb-tls-connect._tcp\t192.168.1.42:41234\n", "", nil
		}
		return "", "", nil
	}
	res, err := ForwardChromeWithOptions(context.Background(), cfg, ResolveOptions{
		ConfiguredSerial: cfg.Serial,
		AllowedHosts:     cfg.AllowedADBHosts,
		AutoADB:          cfg.AutoADB,
		Reconnect:        false,
	}, runner)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Serial != "192.168.1.42:41234" || res.Port != 9222 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestResolveDeviceWithOptionsRejectsArbitraryTargetsAndInvalidPorts(t *testing.T) {
	targets := []string{
		"198.51.100.42:5555",
		"127.0.0.1:6379",
		"[::1]:6379",
		"192.168.1.42:0",
		"192.168.1.42:65536",
		"192.168.1.42:99999",
		"192.168.1.42:abc",
		":5555",
		"UNLISTED_USB_SERIAL",
	}
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			var connectOrDisconnectCalled bool
			runner := func(_ context.Context, _ string, args []string) (string, string, error) {
				if len(args) > 0 && (args[0] == "connect" || args[0] == "disconnect") {
					connectOrDisconnectCalled = true
				}
				if len(args) > 0 && args[0] == "devices" {
					return "List of devices attached\nAUTHORIZED_USB_1\tdevice\n", "", nil
				}
				if len(args) >= 2 && args[0] == "mdns" && args[1] == "services" {
					return "List of discovered mdns services\n", "", nil
				}
				return "", "", nil
			}
			_, err := ResolveDeviceWithOptions(context.Background(), ResolveOptions{
				ConfiguredSerial: "AUTHORIZED_USB_1",
				RequestedSerial:  target,
				AutoADB:          true,
				Reconnect:        true,
			}, runner)
			var ce *errs.ControlError
			if !errors.As(err, &ce) || ce.Code != "ADB_TARGET_NOT_ALLOWED" {
				t.Fatalf("target %q: expected ADB_TARGET_NOT_ALLOWED, got %v", target, err)
			}
			if connectOrDisconnectCalled {
				t.Fatalf("target %q: expected no adb connect/disconnect call", target)
			}
		})
	}
}

func TestResolveDeviceWithOptionsAllowsAuthorizedMDNSSameHostAndAllowlist(t *testing.T) {
	t.Run("authorized USB serial", func(t *testing.T) {
		var connectCalled bool
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if len(args) > 0 && args[0] == "connect" {
				connectCalled = true
			}
			if len(args) > 0 && args[0] == "devices" {
				return "List of devices attached\nAUTHORIZED_USB_1\tdevice\nAUTHORIZED_USB_2\tdevice\n", "", nil
			}
			return "", "", nil
		}
		got, err := ResolveDeviceWithOptions(context.Background(), ResolveOptions{
			ConfiguredSerial: "AUTHORIZED_USB_1",
			RequestedSerial:  "AUTHORIZED_USB_2",
			AutoADB:          false,
		}, runner)
		if err != nil || got != "AUTHORIZED_USB_2" {
			t.Fatalf("expected AUTHORIZED_USB_2, got %q err=%v", got, err)
		}
		if connectCalled {
			t.Fatal("expected no adb connect for USB serial")
		}
	})

	t.Run("mDNS discovered wireless endpoint", func(t *testing.T) {
		var connected []string
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			switch {
			case len(args) > 0 && args[0] == "devices":
				return "List of devices attached\n\n", "", nil
			case len(args) >= 2 && args[0] == "mdns" && args[1] == "services":
				return "List of discovered mdns services\nadb-phone\t_adb-tls-connect._tcp\t192.168.1.42:41234\n", "", nil
			case len(args) >= 2 && args[0] == "connect":
				connected = append(connected, args[1])
				return "connected to " + args[1], "", nil
			}
			return "", "", nil
		}
		got, err := ResolveDeviceWithOptions(context.Background(), ResolveOptions{
			RequestedSerial: "192.168.1.42:41234",
			AutoADB:         true,
		}, runner)
		if err != nil || got != "192.168.1.42:41234" {
			t.Fatalf("expected 192.168.1.42:41234, got %q err=%v", got, err)
		}
		if len(connected) != 1 || connected[0] != "192.168.1.42:41234" {
			t.Fatalf("unexpected connect calls: %v", connected)
		}
	})

	t.Run("same-host port rotation against operator ANDROID_SERIAL", func(t *testing.T) {
		var connected []string
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			switch {
			case len(args) > 0 && args[0] == "devices":
				return "List of devices attached\n\n", "", nil
			case len(args) >= 2 && args[0] == "connect":
				connected = append(connected, args[1])
				return "connected to " + args[1], "", nil
			}
			return "", "", nil
		}
		got, err := ResolveDeviceWithOptions(context.Background(), ResolveOptions{
			ConfiguredSerial: "192.168.1.50:39000",
			RequestedSerial:  "192.168.1.50:41999",
			AutoADB:          true,
		}, runner)
		if err != nil || got != "192.168.1.50:41999" {
			t.Fatalf("expected 192.168.1.50:41999, got %q err=%v", got, err)
		}
		if len(connected) != 1 || connected[0] != "192.168.1.50:41999" {
			t.Fatalf("unexpected connect calls: %v", connected)
		}
	})

	t.Run("explicit CHROME_ALLOWED_ADB_HOSTS allowlist", func(t *testing.T) {
		var connected []string
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			switch {
			case len(args) > 0 && args[0] == "devices":
				return "List of devices attached\n\n", "", nil
			case len(args) >= 2 && args[0] == "connect":
				connected = append(connected, args[1])
				return "connected to " + args[1], "", nil
			}
			return "", "", nil
		}
		got, err := ResolveDeviceWithOptions(context.Background(), ResolveOptions{
			RequestedSerial: "10.20.30.40:5555",
			AllowedHosts:    []string{"10.20.30.40"},
			AutoADB:         true,
		}, runner)
		if err != nil || got != "10.20.30.40:5555" {
			t.Fatalf("expected 10.20.30.40:5555, got %q err=%v", got, err)
		}
		if len(connected) != 1 || connected[0] != "10.20.30.40:5555" {
			t.Fatalf("unexpected connect calls: %v", connected)
		}
	})

	t.Run("AutoADB=false rejects wireless connect even when allowlisted", func(t *testing.T) {
		var connectCalled bool
		runner := func(_ context.Context, _ string, args []string) (string, string, error) {
			if len(args) > 0 && (args[0] == "connect" || args[0] == "disconnect") {
				connectCalled = true
			}
			if len(args) > 0 && args[0] == "devices" {
				return "List of devices attached\nAUTHORIZED_USB_1\tdevice\n", "", nil
			}
			return "", "", nil
		}
		_, err := ResolveDeviceWithOptions(context.Background(), ResolveOptions{
			RequestedSerial: "10.20.30.40:5555",
			AllowedHosts:    []string{"10.20.30.40"},
			AutoADB:         false,
		}, runner)
		var ce *errs.ControlError
		if !errors.As(err, &ce) || ce.Code != "AUTO_ADB_DISABLED" {
			t.Fatalf("expected AUTO_ADB_DISABLED, got %v", err)
		}
		if connectCalled {
			t.Fatal("expected no adb connect when AutoADB=false")
		}
	})
}
