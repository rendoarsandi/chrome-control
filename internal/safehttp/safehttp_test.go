package safehttp

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIsBlockedAddr(t *testing.T) {
	blocked := []string{
		// IPv4 loopback
		"127.0.0.1",
		"127.0.0.2",
		"127.255.255.254",
		// IPv6 loopback
		"::1",
		// Link-local (including cloud metadata)
		"169.254.169.254",
		"169.254.0.1",
		"fe80::1",
		"fe80::1%eth0",
		// RFC1918 private
		"10.0.0.1",
		"10.255.255.255",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.0.1",
		"192.168.1.100",
		// IPv6 ULA
		"fc00::1",
		"fd12:3456:789a::1",
		// CGNAT
		"100.64.0.1",
		"100.127.255.254",
		// Unspecified
		"0.0.0.0",
		"0.1.2.3",
		"::",
		// Multicast & broadcast
		"224.0.0.1",
		"239.255.255.250",
		"ff02::1",
		"255.255.255.255",
		// IPv4-mapped IPv6 equivalents
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:10.0.0.1",
		"::ffff:172.16.0.1",
		"::ffff:192.168.1.1",
		"::ffff:100.64.0.1",
		"::ffff:0.0.0.0",
		// NAT64 embedded private/loopback
		"64:ff9b::127.0.0.1",
		"64:ff9b::169.254.169.254",
		"64:ff9b::10.0.0.1",
	}
	for _, raw := range blocked {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("failed to parse test IP %q: %v", raw, err)
		}
		if !IsBlockedAddr(addr) {
			t.Errorf("expected %s to be blocked", raw)
		}
		if err := CheckAddr(addr); err == nil {
			t.Errorf("expected CheckAddr(%s) to return error", raw)
		}
	}

	if !IsBlockedAddr(netip.Addr{}) {
		t.Error("expected invalid Addr to be blocked")
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"172.15.255.254",
		"172.32.0.1",
		"100.63.255.254",
		"100.128.0.1",
		"2606:2800:220:1:248:1893:25c8:1946",
		"::ffff:93.184.216.34",
		"64:ff9b::93.184.216.34",
	}
	for _, raw := range allowed {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("failed to parse public IP %q: %v", raw, err)
		}
		if IsBlockedAddr(addr) {
			t.Errorf("expected public IP %s to be allowed", raw)
		}
		if err := CheckAddr(addr); err != nil {
			t.Errorf("expected CheckAddr(%s) to succeed, got %v", raw, err)
		}
	}
}

func TestNewClientBlocksDirectLoopback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"secret":true}`))
	}))
	defer srv.Close()

	client := NewClient(Options{})
	defer client.CloseIdleConnections()

	resp, err := client.Get(srv.URL + "/internal-probe")
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected loopback request to be blocked, got nil error")
	}
	ce, ok := ExtractControlError(err)
	if !ok {
		t.Fatalf("expected structured ControlError, got %T: %v", err, err)
	}
	if ce.Code != ErrCodeTargetBlocked {
		t.Fatalf("expected error code %q, got %q (%s)", ErrCodeTargetBlocked, ce.Code, ce.Message)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 hits on loopback server, got %d", hits.Load())
	}
}

func TestNewClientAllowLocalOptIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	client := NewClient(Options{AllowLocal: true})
	defer client.CloseIdleConnections()

	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("expected AllowLocal request to succeed, got %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("unexpected body: %q", string(body))
	}
}

// simulatedPublicRedirectTransport returns a synthetic redirect for requests to
// "public.example.test" and delegates all subsequent hops to the real safehttp transport.
type simulatedPublicRedirectTransport struct {
	base     http.RoundTripper
	status   int
	location string
}

func (tr *simulatedPublicRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "public.example.test" {
		return &http.Response{
			StatusCode: tr.status,
			Header:     http.Header{"Location": []string{tr.location}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	}
	return tr.base.RoundTrip(req)
}

func TestNewClientBlocksRedirectsToPrivateTargets(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"leaked":true}`))
	}))
	defer srv.Close()

	statuses := []int{
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
	}
	for _, status := range statuses {
		t.Run(fmt.Sprintf("status_%d_to_loopback", status), func(t *testing.T) {
			client := NewClient(Options{})
			defer client.CloseIdleConnections()
			client.Transport = &simulatedPublicRedirectTransport{
				base:     client.Transport,
				status:   status,
				location: srv.URL + "/internal-probe",
			}
			resp, err := client.Get("https://public.example.test/start")
			if err == nil {
				resp.Body.Close()
				t.Fatalf("expected redirect (%d) to loopback to be blocked", status)
			}
			ce, ok := ExtractControlError(err)
			if !ok || ce.Code != ErrCodeTargetBlocked {
				t.Fatalf("expected %s, got %v", ErrCodeTargetBlocked, err)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 hits on loopback server across all redirect tests, got %d", hits.Load())
	}

	// Redirect to cloud metadata link-local IP must also be rejected at dial time.
	t.Run("redirect_to_metadata_ip", func(t *testing.T) {
		client := NewClient(Options{})
		defer client.CloseIdleConnections()
		client.Transport = &simulatedPublicRedirectTransport{
			base:     client.Transport,
			status:   http.StatusFound,
			location: "http://169.254.169.254/latest/meta-data/",
		}
		resp, err := client.Get("https://public.example.test/meta")
		if err == nil {
			resp.Body.Close()
			t.Fatal("expected redirect to metadata IP to be blocked")
		}
		ce, ok := ExtractControlError(err)
		if !ok || ce.Code != ErrCodeTargetBlocked {
			t.Fatalf("expected %s, got %v", ErrCodeTargetBlocked, err)
		}
	})
}

func TestNewClientBlocksUnsupportedRedirectSchemeAndHopLimit(t *testing.T) {
	t.Run("unsupported_scheme", func(t *testing.T) {
		client := NewClient(Options{AllowLocal: true})
		defer client.CloseIdleConnections()
		client.Transport = &simulatedPublicRedirectTransport{
			base:     client.Transport,
			status:   http.StatusFound,
			location: "file:///etc/passwd",
		}
		resp, err := client.Get("https://public.example.test/file")
		if err == nil {
			resp.Body.Close()
			t.Fatal("expected file:// redirect to be blocked")
		}
		ce, ok := ExtractControlError(err)
		if !ok || ce.Code != ErrCodeRedirectBlocked {
			t.Fatalf("expected %s, got %v", ErrCodeRedirectBlocked, err)
		}
	})

	t.Run("max_redirects_enforced", func(t *testing.T) {
		var hops atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hops.Add(1)
			http.Redirect(w, r, fmt.Sprintf("/hop-%d", n), http.StatusFound)
		}))
		defer srv.Close()

		client := NewClient(Options{AllowLocal: true, MaxRedirects: 3})
		defer client.CloseIdleConnections()
		resp, err := client.Get(srv.URL + "/start")
		if err == nil {
			resp.Body.Close()
			t.Fatal("expected redirect loop to fail with redirect limit")
		}
		ce, ok := ExtractControlError(err)
		if !ok || ce.Code != ErrCodeRedirectLimit {
			t.Fatalf("expected %s, got %v", ErrCodeRedirectLimit, err)
		}
	})
}
