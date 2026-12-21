package tools

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestValidateExternalURLBlocksInternalAddresses(t *testing.T) {
	blocked := []string{
		"http://localhost/x",
		"http://LOCALHOST:8080/x",
		"http://metadata/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://instance-data/x",
		"http://127.0.0.1/x",
		"http://127.8.8.8/x",
		"http://10.0.0.1/x",
		"http://172.16.0.1/x",
		"http://172.31.255.255/x",
		"http://192.168.1.1/x",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0/x",
		"http://[::1]/x",
		"http://[fe80::1]/x",
		"http://[fc00::1]/x",
		"http://[fd12::1]/x",
		"file:///etc/passwd",
	}
	for _, raw := range blocked {
		if err := validateExternalURL(context.Background(), raw); err == nil {
			t.Errorf("expected block for %q", raw)
		}
	}
	allowed := []string{
		"https://example.com/x",
		"https://8.8.8.8/dns-query",
		"https://100.64.0.1/x", // shared address space, not RFC1918
	}
	for _, raw := range allowed {
		if err := validateExternalURLWithLookup(context.Background(), raw, func(ctx context.Context, host string) ([]net.IP, error) {
			if host == "example.com" {
				return []net.IP{net.ParseIP("93.184.216.34")}, nil
			}
			return resolveHostIPs(ctx, host)
		}); err != nil {
			t.Errorf("unexpected block for %q: %v", raw, err)
		}
	}
}

func TestHTTPGetBlocksPrivateTarget(t *testing.T) {
	// No network needed: the address check fires before any dial.
	for _, raw := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost:9000/admin",
	} {
		if _, _, _, _, err := httpGetDetails(context.Background(), raw); err == nil {
			t.Errorf("expected httpGet to block %q", raw)
		}
	}
}

func TestExternalURLRejectsMixedPublicPrivateDNSAnswers(t *testing.T) {
	err := validateExternalURLWithLookup(context.Background(), "https://public-name.example/x", func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("127.0.0.1")}, nil
	})
	if err == nil {
		t.Fatal("public host name bypassed private DNS address check")
	}
}

func TestWebProxyUsesUpstreamDNSAndChecksRedirects(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", "http://127.0.0.1/private")
			w.WriteHeader(302)
			return
		}
		fmt.Fprint(w, "resolved upstream")
	}))
	defer proxy.Close()
	body, _, _, _, err := httpGetDetails(context.Background(), "http://public.invalid/", proxy.URL)
	if err != nil || string(body) != "resolved upstream" {
		t.Fatalf("proxy fetch: %q %v", body, err)
	}
	_, _, _, _, err = httpGetDetails(context.Background(), "http://public.invalid/redirect", proxy.URL)
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("redirect escaped policy: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatal("private redirect reached proxy")
	}
	// Exercise the public tool entry point, not only its HTTP helper.
	ctx := rgCtx(t, t.TempDir())
	ctx.HostNetworkAllowed = true
	ctx.Sandbox.NetworkProxy = proxy.URL
	ctx.Args = map[string]any{"url": "http://public.invalid/"}
	out, err := executeToolText(NewWebFetchTool(), ctx)
	if err != nil || !strings.Contains(out, "resolved upstream") {
		t.Fatalf("WebFetch proxy wiring: %q %v", out, err)
	}
	ctx.HostNetworkAllowed = false
	if _, err := executeToolText(NewWebFetchTool(), ctx); err == nil {
		t.Fatal("proxy bypassed network permission")
	}
}

func TestWebFetchRetriesInterruptedReadThroughSameProxy(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "public.invalid" || r.Method != http.MethodGet {
			t.Errorf("unexpected proxied request %s %s", r.Method, r.URL)
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "200")
			fmt.Fprint(w, "incomplete")
			return
		}
		fmt.Fprint(w, "complete page")
	}))
	defer proxy.Close()
	ctx := rgCtx(t, t.TempDir())
	ctx.HostNetworkAllowed = true
	ctx.Sandbox.NetworkProxy = proxy.URL
	out, err := NewWebFetchTool().Execute(ctx, map[string]any{"url": "http://public.invalid/page"})
	if err != nil || calls.Load() != 2 || !strings.Contains(out.Text, "complete page") || strings.Contains(out.Text, "incomplete") {
		t.Fatalf("calls=%d, result=%q, err=%v", calls.Load(), out.Text, err)
	}
}
