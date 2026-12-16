package browser

import (
	"strings"
	"testing"

	"github.com/rendoarsandi/chrome-control/internal/errs"
)

func TestValidateExecCDPMethodPolicy(t *testing.T) {
	rejectedCases := []struct {
		method              string
		wantRecoveryContain string
	}{
		{"DOM.setFileInputFiles", "upload()"},
		{"Page.setDownloadBehavior", "downloads()"},
		{"Network.getAllCookies", "cookies()"},
		{"Network.getCookies", "cookies()"},
		{"Network.setCookie", "cookies()"},
		{"Network.setCookies", "cookies()"},
		{"Network.deleteCookies", "cookies()"},
		{"Network.clearBrowserCookies", "cookies()"},
		{"Storage.getCookies", "cookies()"},
		{"Storage.setCookies", "cookies()"},
		{"Storage.clearCookies", "cookies()"},
		{"Browser.setDownloadBehavior", "list_tabs()"},
		{"Browser.close", "list_tabs()"},
		{"Target.createTarget", "list_tabs()"},
		{"Target.attachToTarget", "list_tabs()"},
		// Deny-by-default for arbitrary state-mutating / host-access / unapproved methods
		{"Page.addScriptToEvaluateOnNewDocument", "CDP"},
		{"Page.setInterceptFileChooserDialog", "CDP"},
		{"IO.read", "CDP"},
		{"SystemInfo.getInfo", "CDP"},
		{"Fetch.enable", "CDP"},
		{"Storage.clearDataForOrigin", "CDP"},
		{"Emulation.", "CDP"},
		{"Emulation.bad.method", "CDP"},
	}

	for _, tc := range rejectedCases {
		t.Run("reject_"+tc.method, func(t *testing.T) {
			err := ValidateExecCDPMethod(tc.method, false)
			if err == nil {
				t.Fatalf("expected %q to be rejected, got nil", tc.method)
			}
			desc := errs.Describe(err)
			if desc.Code != "CDP_SCOPE_INVALID" {
				t.Fatalf("method %q: got code %q, want CDP_SCOPE_INVALID", tc.method, desc.Code)
			}
			if !strings.Contains(desc.Recovery, tc.wantRecoveryContain) {
				t.Fatalf("method %q: recovery %q does not contain %q", tc.method, desc.Recovery, tc.wantRecoveryContain)
			}
		})
	}

	// Runtime.enable and Debugger.enable obey AllowConsoleMessages.
	for _, m := range []string{"Runtime.enable", "Debugger.enable"} {
		err := ValidateExecCDPMethod(m, false)
		desc := errs.Describe(err)
		if err == nil || desc.Code != "CONSOLE_MESSAGES_DISABLED" {
			t.Fatalf("method %q with AllowConsoleMessages=false: got %v, want CONSOLE_MESSAGES_DISABLED", m, err)
		}
		if err := ValidateExecCDPMethod(m, true); err != nil {
			t.Fatalf("method %q with AllowConsoleMessages=true: expected nil, got %v", m, err)
		}
	}

	allowedMethods := []string{
		"DOM.getDocument",
		"DOM.describeNode",
		"DOM.querySelector",
		"Page.getLayoutMetrics",
		"Page.getFrameTree",
		"CSS.getComputedStyleForNode",
		"CSS.getMatchedStylesForNode",
		"Accessibility.getFullAXTree",
		"Performance.getMetrics",
		"Overlay.highlightNode",
		"Emulation.setDeviceMetricsOverride",
		"Emulation.setEmulatedMedia",
		"Emulation.setTimezoneOverride",
		"Network.emulateNetworkConditions",
		"Network.setCacheDisabled",
	}
	for _, m := range allowedMethods {
		t.Run("allow_"+m, func(t *testing.T) {
			if err := ValidateExecCDPMethod(m, false); err != nil {
				t.Fatalf("expected %q to be allowed, got %v", m, err)
			}
		})
	}
}
