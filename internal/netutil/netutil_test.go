/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package netutil

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testRegistryHost = "registry.example.com"

func TestDefaultBlockedMetadataCIDRs(t *testing.T) {
	t.Parallel()

	cidrs := DefaultBlockedMetadataCIDRs()
	for _, want := range []string{"169.254.0.0/16", "100.100.100.200/32", "fd00:ec2::254/128"} {
		if !slices.Contains(cidrs, want) {
			t.Errorf("DefaultBlockedMetadataCIDRs() missing %q", want)
		}
	}
	cidrs[0] = "0.0.0.0/0"
	if slices.Contains(DefaultBlockedMetadataCIDRs(), "0.0.0.0/0") {
		t.Fatal("DefaultBlockedMetadataCIDRs() returned aliased slice")
	}
}

func TestValidateTargetURLDefaultBlocksSSRF(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")

	blocked := []string{
		"",
		"file:///etc/passwd",
		"ftp://registry.example.com/file",
		"gopher://127.0.0.1:6379/_INFO",
		"https:///missing-host",
		"https://169.254.169.254/latest/meta-data/",
		"https://[::ffff:169.254.169.254]/latest/meta-data/",
		"https://100.100.100.200/latest/meta-data/",
		"https://[::ffff:100.100.100.200]/latest/meta-data/",
		"https://[fd00:ec2::254]/latest/meta-data/",
		"https://[fe80::1]/",
		"https://[fe80::1%25eth0]/",
		"https://0.0.0.0/",
		"https://0.1.2.3/",
		"https://192.0.0.1/",
		"https://240.0.0.1/",
		"https://255.255.255.255/",
		"https://[64:ff9b::169.254.169.254]/",
		"https://[64:ff9b:1::1]/",
		"https://[::169.254.169.254]/",
		"https://[::127.0.0.1]/",
		"https://[::ffff:0:10.0.0.1]/",
		"https://100.64.0.1/v2/",
		"https://198.18.0.1/v2/",
		"https://[::]/",
		"https://224.0.0.1/",
		"https://127.0.0.1:5000/v2/",
		"https://[::1]:5000/v2/",
		"https://[::ffff:127.0.0.1]/v2/",
		"https://localhost:5000/v2/",
		"https://sub.localhost/v2/",
		"https://localhost.localdomain/v2/",
		"https://metadata/computeMetadata/v1/",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://metadata.goog/computeMetadata/v1/",
		"https://kubernetes/api",
		"https://kubernetes.default/api",
		"https://kubernetes.default.svc/api",
		"https://kubernetes.default.svc.cluster.local/api",
		"https://10.96.0.1:443/api",
		"https://zot.devbox-system.svc/v2/",
		"https://zot.devbox-system.svc.cluster.local:5000/v2/",
		"https://harbor.cluster.local/v2/",
		"https://secret.corp.internal/v2/",
		"https://redis/v2/",
		"https://10.0.0.5/v2/",
		"https://172.16.1.10/v2/",
		"https://192.168.1.5/v2/",
		"https://[fd12:3456:789a::1]/v2/",
		"https://[::ffff:10.0.0.5]/v2/",
		"https://2130706433/",
		"https://0177.0.0.1/",
		"https://127.1/",
		"https://0x7f.0.0.1/",
		"https://169.254.43518/",
	}
	for _, raw := range blocked {
		if err := ValidateTargetURL(raw, SafeTransportOptions{}); err == nil {
			t.Errorf("ValidateTargetURL(%q) = nil, want error", raw)
		}
	}

	allowed := []string{
		"https://nvcr.io/v2/nvidia/pytorch/manifests/25.08",
		"https://ghcr.io/v2/scclabs/devbox/manifests/v0.9.0",
		"https://storage.googleapis.com/bucket/upload?X-Goog-Signature=secret",
		"https://1.1.1.1/v2/",
		"https://[2606:4700:4700::1111]/v2/",
	}
	for _, raw := range allowed {
		if err := ValidateTargetURL(raw, SafeTransportOptions{}); err != nil {
			t.Errorf("ValidateTargetURL(%q) = %v, want nil", raw, err)
		}
	}

	// Verify presigned query secrets are never echoed in error messages.
	secretURL := "https://169.254.169.254/latest/meta-data/?X-Amz-Signature=TOPSECRETTOKEN123"
	err := ValidateTargetURL(secretURL, SafeTransportOptions{})
	if err == nil {
		t.Fatal("expected metadata URL to be rejected")
	}
	if strings.Contains(err.Error(), "TOPSECRETTOKEN123") {
		t.Fatalf("error message leaked presigned query credential: %v", err)
	}
}

func TestValidateTargetURLAllowlistsAndInClusterRegistry(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")

	opts := SafeTransportOptions{
		AllowedHosts: []string{
			"zot.devbox-system.svc.cluster.local:5000",
			"https://10.243.147.247:8443/v2/",
			"localhost:5555",
		},
		AllowedInternalHosts: []string{
			"*.corp.internal",
			"*.svc.cluster.local",
		},
		RequireHTTPS: true,
	}

	// Explicit in-cluster Zot on allowed port and corporate LAN IP work.
	for _, okURL := range []string{
		"https://zot.devbox-system.svc.cluster.local:5000/v2/team/app/manifests/v1",
		"https://10.243.147.247:8443/v2/",
		"https://localhost:5555/v2/",
		"https://harbor.corp.internal/v2/",
		"https://registry.ns.svc.cluster.local/v2/",
	} {
		if err := ValidateTargetURL(okURL, opts); err != nil {
			t.Errorf("ValidateTargetURL(%q) = %v, want nil", okURL, err)
		}
	}

	// Plain HTTP rejected when RequireHTTPS=true, wrong port rejected,
	// always-blocked k8s/metadata rejected even under wildcards, unlisted private IP rejected.
	for _, badURL := range []string{
		"http://zot.devbox-system.svc.cluster.local:5000/v2/",
		"https://10.243.147.247:9090/metrics",
		"https://localhost:6443/api",
		"https://127.0.0.1:5555/v2/",
		"https://kubernetes.default.svc.cluster.local/api",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://10.96.0.1/api",
		"https://169.254.169.254/latest/meta-data/",
		"https://10.0.0.99/v2/",
	} {
		if err := ValidateTargetURL(badURL, opts); err == nil {
			t.Errorf("ValidateTargetURL(%q) = nil, want error", badURL)
		}
	}
}

func TestNewSafeTransportDialAndIPPinning(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	// Default options block loopback httptest server.
	strictClient := &http.Client{Transport: NewSafeTransport(SafeTransportOptions{})}
	if resp, err := strictClient.Get(srv.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatal("default SafeTransport unexpectedly allowed loopback")
	}

	// AllowLoopback permits httptest server.
	loopbackClient := &http.Client{Transport: NewSafeTransport(SafeTransportOptions{
		AllowLoopback:         true,
		ResponseHeaderTimeout: 5 * time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	})}
	resp, err := loopbackClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("AllowLoopback SafeTransport failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Explicit AllowedHosts permits exact loopback host:port without AllowLoopback.
	srvAddr := srv.Listener.Addr().String()
	explicitClient := &http.Client{Transport: NewSafeTransport(SafeTransportOptions{
		AllowedHosts: []string{srvAddr},
	})}
	resp, err = explicitClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("explicit AllowedHosts SafeTransport failed: %v", err)
	}
	_ = resp.Body.Close()

	// DNS rebinding / IP pinning: AllowedHosts pointing to a real local server via
	// custom lookup must resolve once and pin the validated IP.
	host, port, err := net.SplitHostPort(srvAddr)
	if err != nil {
		t.Fatal(err)
	}
	var lookups atomic.Int32
	pinnedTransport := NewSafeTransport(SafeTransportOptions{
		AllowedHosts:  []string{"zot.devbox-system.svc.cluster.local:" + port},
		AllowLoopback: true,
		LookupIPAddr: func(_ context.Context, h string) ([]net.IPAddr, error) {
			lookups.Add(1)
			if h != "zot.devbox-system.svc.cluster.local" {
				return nil, &net.DNSError{Name: h, Err: "not found"}
			}
			return []net.IPAddr{{IP: net.ParseIP(host)}}, nil
		},
	})
	pinnedClient := &http.Client{Transport: pinnedTransport}
	resp, err = pinnedClient.Get("http://zot.devbox-system.svc.cluster.local:" + port + "/v2/")
	if err != nil {
		t.Fatalf("pinned in-cluster transport failed: %v", err)
	}
	_ = resp.Body.Close()
	if lookups.Load() != 1 {
		t.Fatalf("expected 1 DNS lookup for pinned dial, got %d", lookups.Load())
	}

	// DNS returning a forbidden IP alongside a valid IP must reject the entire dial.
	mixedTransport := NewSafeTransport(SafeTransportOptions{
		AllowedHosts: []string{testRegistryHost},
		LookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("10.243.147.247")},
				{IP: net.ParseIP("169.254.169.254")},
			}, nil
		},
	})
	if _, dialErr := mixedTransport.DialContext(context.Background(), "tcp", testRegistryHost+":443"); dialErr == nil {
		t.Fatal("expected mixed DNS response containing IMDS IP to be rejected")
	}

	// Non-loopback AllowedHost resolving to 127.0.0.1 must be blocked when AllowLoopback=false.
	rebindLoopback := NewSafeTransport(SafeTransportOptions{
		AllowedHosts: []string{testRegistryHost},
		LookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		},
	})
	if _, dialErr := rebindLoopback.DialContext(context.Background(), "tcp", testRegistryHost+":443"); dialErr == nil {
		t.Fatal("expected DNS rebinding of AllowedHost to 127.0.0.1 to be rejected")
	}

	// AllowedHost resolving to KUBERNETES_SERVICE_HOST must ALWAYS be blocked.
	k8sRebind := NewSafeTransport(SafeTransportOptions{
		AllowedHosts: []string{"zot.devbox-system.svc.cluster.local"},
		LookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("10.96.0.1")}}, nil
		},
	})
	if _, dialErr := k8sRebind.DialContext(context.Background(), "tcp", "zot.devbox-system.svc.cluster.local:5000"); dialErr == nil {
		t.Fatal("expected AllowedHost resolving to KUBERNETES_SERVICE_HOST to be rejected")
	}

	// Unlisted public host resolving to RFC1918 private IP must be blocked.
	privateRebind := NewSafeTransport(SafeTransportOptions{
		LookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("10.20.30.40")}}, nil
		},
	})
	if _, dialErr := privateRebind.DialContext(context.Background(), "tcp", "evil-cdn.example.com:443"); dialErr == nil {
		t.Fatal("expected unlisted host resolving to RFC1918 IP to be rejected")
	}
}

func TestSafeTransportHardeningFixes(t *testing.T) {
	// #38 #1: NewSafeTransport disables ambient HTTP_PROXY/HTTPS_PROXY.
	var proxyHit atomic.Bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxySrv.Close()
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("NO_PROXY", "")

	tr := NewSafeTransport(SafeTransportOptions{})
	if tr.Proxy != nil {
		t.Fatal("NewSafeTransport().Proxy must be nil to prevent HTTP_PROXY SSRF bypass")
	}
	client := &http.Client{Transport: tr}
	if resp, err := client.Get("http://169.254.169.254/latest/meta-data/"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected metadata request to fail even when HTTP_PROXY is set")
	}
	if proxyHit.Load() {
		t.Fatal("NewSafeTransport sent request through HTTP_PROXY instead of enforcing DialContext")
	}

	// #38 #2: Unconditionally blocked special-purpose CIDRs remain blocked even
	// when AllowLoopback=true or explicitly in AllowedHosts, while ::1 still works
	// when loopback is allowed, and CGNAT/benchmarking follow private IP policy.
	optsAllowAll := SafeTransportOptions{
		AllowLoopback: true,
		AllowedHosts: []string{
			"0.1.2.3",
			"192.0.0.1",
			"240.0.0.1",
			"64:ff9b::169.254.169.254",
			"64:ff9b:1::1",
			"::169.254.169.254",
			"::ffff:0:10.0.0.1",
			"100.100.100.200",
			"100.64.1.2",
			"198.18.0.1",
		},
	}
	for _, mustBlock := range []string{
		"https://0.1.2.3/",
		"https://192.0.0.1/",
		"https://240.0.0.1/",
		"https://[64:ff9b::169.254.169.254]/",
		"https://[64:ff9b:1::1]/",
		"https://[::169.254.169.254]/",
		"https://[::ffff:0:10.0.0.1]/",
		"https://100.100.100.200/",
	} {
		if err := ValidateTargetURL(mustBlock, optsAllowAll); err == nil {
			t.Errorf("ValidateTargetURL(%q) = nil, want unconditional block", mustBlock)
		}
	}
	for _, allowedPrivate := range []string{
		"https://[::1]:5000/v2/",
		"https://100.64.1.2/v2/",
		"https://198.18.0.1/v2/",
	} {
		if err := ValidateTargetURL(allowedPrivate, optsAllowAll); err != nil {
			t.Errorf("ValidateTargetURL(%q) = %v, want nil", allowedPrivate, err)
		}
	}

	// #38 #6a: DNS KUBERNETES_SERVICE_HOST is always blocked even if allowlisted.
	t.Setenv("KUBERNETES_SERVICE_HOST", "K8S-API.Cluster.Example.Com.")
	k8sOpts := SafeTransportOptions{
		AllowedHosts:         []string{"k8s-api.cluster.example.com"},
		AllowedInternalHosts: []string{"*.example.com"},
	}
	if err := ValidateTargetURL("https://k8s-api.cluster.example.com:6443/api", k8sOpts); err == nil {
		t.Fatal("expected DNS KUBERNETES_SERVICE_HOST to be unconditionally blocked")
	}

	// #38 #6b: ExtraBlockedCIDRs accepts bare IPs and fails closed on invalid entries.
	bareIPOpts := SafeTransportOptions{
		ExtraBlockedCIDRs: []string{"203.0.113.5", "2001:db8::1"},
	}
	if err := ValidateTargetURL("https://203.0.113.5/v2/", bareIPOpts); err == nil {
		t.Fatal("expected bare IPv4 in ExtraBlockedCIDRs to be blocked")
	}
	if err := ValidateTargetURL("https://[2001:db8::1]/v2/", bareIPOpts); err == nil {
		t.Fatal("expected bare IPv6 in ExtraBlockedCIDRs to be blocked")
	}
	if err := ValidateTargetURL("https://203.0.113.6/v2/", bareIPOpts); err != nil {
		t.Fatalf("expected adjacent IP not in ExtraBlockedCIDRs to be allowed, got %v", err)
	}

	badCIDROpts := SafeTransportOptions{ExtraBlockedCIDRs: []string{"not-a-valid-cidr"}}
	if err := ValidateTargetURL("https://1.1.1.1/v2/", badCIDROpts); err == nil {
		t.Fatal("expected invalid ExtraBlockedCIDRs to fail closed in ValidateTargetURL")
	}
	badCIDRTr := NewSafeTransport(badCIDROpts)
	if _, err := badCIDRTr.DialContext(context.Background(), "tcp", "1.1.1.1:443"); err == nil {
		t.Fatal("expected invalid ExtraBlockedCIDRs to fail closed in DialContext")
	}

	// #38 #6c: port-pinned hostPattern must not match empty port.
	pat, ok := parseHostPattern("localhost:5000")
	if !ok {
		t.Fatal("parseHostPattern failed")
	}
	if pat.matches("localhost", "") {
		t.Fatal("port-pinned hostPattern matched empty port")
	}
	if !pat.matches("localhost", "5000") {
		t.Fatal("port-pinned hostPattern failed to match exact port")
	}
}

func TestSafeCheckRedirect(t *testing.T) {
	t.Parallel()

	// Cross-origin redirect must strip Authorization, Cookie, and Proxy-Authorization.
	var gotAuth, gotCookie, gotProxyAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotProxyAuth = r.Header.Get("Proxy-Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/same" {
			http.Redirect(w, r, "/same-dest", http.StatusFound)
			return
		}
		if r.URL.Path == "/same-dest" {
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, target.URL+"/blob", http.StatusFound)
	}))
	defer origin.Close()

	opts := SafeTransportOptions{AllowLoopback: true}
	client := &http.Client{
		Transport:     NewSafeTransport(opts),
		CheckRedirect: SafeCheckRedirect(opts),
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, origin.URL+"/cross", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer top-secret")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("Proxy-Authorization", "Basic secret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("cross-origin redirect failed: %v", err)
	}
	_ = resp.Body.Close()
	if gotAuth != "" || gotCookie != "" || gotProxyAuth != "" {
		t.Fatalf("cross-origin redirect leaked headers: auth=%q cookie=%q proxyAuth=%q", gotAuth, gotCookie, gotProxyAuth)
	}

	// Same-origin redirect keeps Authorization.
	req2, err := http.NewRequestWithContext(context.Background(), http.MethodGet, origin.URL+"/same", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Authorization", "Bearer keep-me")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("same-origin redirect failed: %v", err)
	}
	_ = resp2.Body.Close()
	if gotAuth != "Bearer keep-me" {
		t.Fatalf("same-origin redirect dropped Authorization: got %q", gotAuth)
	}

	// Direct callback checks: HTTPS downgrade, hop limit, and SSRF target.
	check := SafeCheckRedirect(SafeTransportOptions{MaxRedirects: 2})
	httpsPrev := &http.Request{URL: mustParseURL(t, "https://registry.example.com/v2/")}
	httpNext := &http.Request{URL: mustParseURL(t, "http://cdn.example.com/blob"), Header: http.Header{}}
	if err := check(httpNext, []*http.Request{httpsPrev}); err == nil {
		t.Fatal("expected HTTPS-to-HTTP downgrade redirect to fail")
	}

	imdsNext := &http.Request{URL: mustParseURL(t, "https://169.254.169.254/latest/meta-data/"), Header: http.Header{}}
	if err := check(imdsNext, []*http.Request{httpsPrev}); err == nil {
		t.Fatal("expected redirect to metadata IP to fail")
	}

	okNext := &http.Request{URL: mustParseURL(t, "https://cdn.example.com/blob"), Header: http.Header{}}
	if err := check(okNext, []*http.Request{httpsPrev, httpsPrev}); err == nil {
		t.Fatal("expected exceeding MaxRedirects to fail")
	}
}

func TestSanitizeURL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"https://registry.example.com/v2/team/app", "https://registry.example.com/v2/team/app"},
		{
			"https://user:s3cr3t@s3.amazonaws.com/bucket/key?X-Amz-Signature=deadbeef&X-Amz-Credential=ak#frag",
			"https://s3.amazonaws.com/bucket/key",
		},
		{
			"https://storage.googleapis.com/bucket/upload?X-Goog-Signature=abc123",
			"https://storage.googleapis.com/bucket/upload",
		},
		{
			"/v2/team/app/blobs/uploads/123?_state=secret&digest=sha256:abc",
			"/v2/team/app/blobs/uploads/123",
		},
		{
			"https://user:p@ss@bad host/path?token=secret#frag",
			"https://bad host/path",
		},
		{
			"//user:secret@s3.amazonaws.com/bucket/key?X-Amz-Signature=deadbeef#frag",
			"//s3.amazonaws.com/bucket/key",
		},
		{
			"//user:p@ss@bad host/bucket/key?token=secret#frag",
			"//bad host/bucket/key",
		},
		{
			"user:secret@registry.example.com/v2/repo@sha256:abc?token=secret#frag",
			"registry.example.com/v2/repo@sha256:abc",
		},
		{
			"user:p@ss@registry.example.com:5000",
			"registry.example.com:5000",
		},
		{
			"registry.example.com/v2/repo@sha256:abc?token=secret",
			"registry.example.com/v2/repo@sha256:abc",
		},
		{
			"https://user:secret@host/path\r\nInjected: 1\x00\x1b[31m\x7f?secret=1",
			"https://host/pathInjected: 1[31m",
		},
		{
			"\x00//user:secret@host/path?token=1",
			"//host/path",
		},
	}
	for _, tc := range cases {
		if got := SanitizeURL(tc.in); got != tc.want {
			t.Errorf("SanitizeURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNewCappedTransport(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exact":
			_, _ = w.Write([]byte("1234567890"))
		case "/known-large":
			_, _ = w.Write([]byte("12345678901"))
		case "/chunked-large":
			flusher, _ := w.(http.Flusher)
			for range 4 {
				_, _ = w.Write([]byte("1234"))
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	}))
	defer srv.Close()

	base := NewSafeTransport(SafeTransportOptions{AllowLoopback: true})
	client := &http.Client{Transport: NewCappedTransport(base, 10)}

	// Exact limit succeeds.
	resp, err := client.Get(srv.URL + "/exact")
	if err != nil {
		t.Fatalf("/exact failed: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "1234567890" {
		t.Fatalf("/exact body=%q err=%v", body, err)
	}

	// Known Content-Length > limit fails immediately.
	if resp, err := client.Get(srv.URL + "/known-large"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected /known-large to fail on Content-Length")
	}

	// Chunked body > limit fails during read.
	resp, err = client.Get(srv.URL + "/chunked-large")
	if err != nil {
		t.Fatalf("/chunked-large request failed early: %v", err)
	}
	_, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr == nil {
		t.Fatal("expected /chunked-large read to exceed limit")
	}
}

func TestIsLoopbackHost(t *testing.T) {
	t.Parallel()

	for _, h := range []string{"localhost", "localhost:5000", "foo.localhost", "localhost.localdomain", "127.0.0.1", "127.0.0.1:5000", "::1", "[::1]:5000", "::ffff:127.0.0.1"} {
		if !IsLoopbackHost(h) {
			t.Errorf("IsLoopbackHost(%q) = false, want true", h)
		}
	}
	for _, h := range []string{"", testRegistryHost, "10.0.0.1:5000", "169.254.169.254"} {
		if IsLoopbackHost(h) {
			t.Errorf("IsLoopbackHost(%q) = true, want false", h)
		}
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestNewSafeTransportZeroResponseHeaderTimeoutUnset(t *testing.T) {
	tr := NewSafeTransport(SafeTransportOptions{})
	if tr.ResponseHeaderTimeout != 0 {
		t.Fatalf("ResponseHeaderTimeout = %v, want 0 when unset", tr.ResponseHeaderTimeout)
	}
	tr2 := NewSafeTransport(SafeTransportOptions{ResponseHeaderTimeout: 15 * time.Second})
	if tr2.ResponseHeaderTimeout != 15*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 15s", tr2.ResponseHeaderTimeout)
	}
}
