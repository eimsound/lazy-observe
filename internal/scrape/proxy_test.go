package scrape

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
)

type switchingResolver struct {
	mu      sync.RWMutex
	records map[string][]netip.Addr
}

func (r *switchingResolver) Set(host string, addrs ...netip.Addr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.records == nil {
		r.records = make(map[string][]netip.Addr)
	}
	r.records[host] = addrs
}

func (r *switchingResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.RLock()
	addrs, ok := r.records[host]
	r.mu.RUnlock()
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return addrs, nil
}

func basicProxyAuthHeader(s ProxySettings) string {
	return basicProxyAuthHeaderForOwner(s, 1, 1)
}

func basicProxyAuthHeaderForOwner(s ProxySettings, projectID, targetID int) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(FormatProxyUsername(projectID, targetID)+":"+s.Password))
}

func TestEgressProxyEnforcesPolicyAtDialTimeForHTTPAndHTTPS(t *testing.T) {
	var secretHits atomic.Int32
	secretTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secretHits.Add(1)
		_, _ = io.WriteString(w, "internal_secret_metric 1\n")
	}))
	defer secretTarget.Close()
	secretURL, _ := url.Parse(secretTarget.URL)

	var secretTLSHits atomic.Int32
	secretTLSTarget := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secretTLSHits.Add(1)
		_, _ = io.WriteString(w, "internal_tls_secret 1\n")
	}))
	defer secretTLSTarget.Close()
	secretTLSURL, _ := url.Parse(secretTLSTarget.URL)

	var receivedProxyAuth atomic.Value
	allowedHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedProxyAuth.Store(r.Header.Get("Proxy-Authorization"))
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "allowed_http_metric 1\n")
	}))
	defer allowedHTTP.Close()
	allowedHTTPURL, _ := url.Parse(allowedHTTP.URL)

	allowedHTTPS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "allowed_https_metric 1\n")
	}))
	defer allowedHTTPS.Close()
	allowedHTTPSURL, _ := url.Parse(allowedHTTPS.URL)

	// Allowlist only the two explicitly allowed targets, not the secret targets.
	policy, err := outbound.ParseAllowlist([]string{
		allowedHTTPURL.Host,
		allowedHTTPSURL.Host,
		"allowlisted.internal:" + allowedHTTPURL.Port(),
		"allowlisted-tls.internal:" + allowedHTTPSURL.Port(),
	})
	if err != nil {
		t.Fatal(err)
	}

	resolver := &switchingResolver{}
	// Write-time: "later-rebind.example" is unresolvable (like a not-yet-created K8s service);
	// "public-then-rebind.example" resolves to a public IP at write time.
	resolver.Set("public-then-rebind.example", netip.MustParseAddr("93.184.216.34"))
	resolver.Set("allowlisted.internal", netip.MustParseAddr("127.0.0.1"))
	resolver.Set("allowlisted-tls.internal", netip.MustParseAddr("127.0.0.1"))

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	var blockedMu sync.Mutex
	blockedCounts := map[EgressBlockReason]int{}

	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:   policy,
		Resolver: resolver,
		Logger:   logger,
		OnBlocked: func(reason EgressBlockReason) {
			blockedMu.Lock()
			blockedCounts[reason]++
			blockedMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("StartEgressProxy: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := proxy.Shutdown(ctx); err != nil {
			t.Errorf("proxy.Shutdown: %v", err)
		}
	}()

	// Verify write-time validation still accepts an unresolvable hostname (using default nil resolver
	// behavior) and a public hostname (with resolver).
	store := openTestStore(t)
	if _, err := store.CreateProject(context.Background(), "P1", "p1"); err != nil {
		t.Fatal(err)
	}
	svcNoResolver := NewService(Config{
		Store:          store,
		ConfigPath:     filepath.Join(t.TempDir(), "scrape.yml"),
		OutboundPolicy: policy,
		Proxy:          proxy,
		Logger:         logger,
	})
	if _, err := svcNoResolver.Create(context.Background(), "p1", Input{
		Name:     "unresolvable-at-save",
		URL:      "http://later-rebind.example:" + secretURL.Port() + "/metrics",
		Interval: "15s",
	}); err != nil {
		t.Fatalf("unresolvable hostname should still be saveable at write time: %v", err)
	}
	svcWithResolver := NewService(Config{
		Store:          store,
		ConfigPath:     filepath.Join(t.TempDir(), "scrape2.yml"),
		OutboundPolicy: policy,
		Resolver:       resolver,
		Proxy:          proxy,
		Logger:         logger,
	})
	if _, err := svcWithResolver.Create(context.Background(), "p1", Input{
		Name:     "public-at-save",
		URL:      "http://public-then-rebind.example:" + secretURL.Port() + "/metrics",
		Interval: "15s",
	}); err != nil {
		t.Fatalf("public hostname should be saveable at write time: %v", err)
	}

	// Now rebind both hostnames to loopback/private/metadata at connect time!
	resolver.Set("later-rebind.example", netip.MustParseAddr("127.0.0.1"))
	resolver.Set("public-then-rebind.example", netip.MustParseAddr("127.0.0.1"))
	resolver.Set("private-rebind.example", netip.MustParseAddr("10.0.0.5"))
	resolver.Set("metadata-rebind.example", netip.MustParseAddr("169.254.169.254"))

	settings := proxy.Settings()
	authHeader := basicProxyAuthHeader(settings)

	sendProxyHTTP := func(targetURL string, auth string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, targetURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		proxyParsed, _ := url.Parse(settings.URL)
		tr := &http.Transport{
			Proxy: http.ProxyURL(proxyParsed),
		}
		if auth != "" {
			tr.ProxyConnectHeader = http.Header{"Proxy-Authorization": []string{auth}}
			req.Header.Set("Proxy-Authorization", auth)
		}
		client := &http.Client{
			Transport: tr,
			Timeout:   5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("proxy HTTP request to %s failed: %v", targetURL, err)
		}
		return resp
	}

	// 1. Missing or wrong credentials -> 407 Proxy Authentication Required.
	for _, badAuth := range []string{"", "Basic " + base64.StdEncoding.EncodeToString([]byte("lo-scrape:wrong"))} {
		resp := sendProxyHTTP("http://allowlisted.internal:"+allowedHTTPURL.Port()+"/metrics", badAuth)
		resp.Body.Close()
		if resp.StatusCode != http.StatusProxyAuthRequired {
			t.Fatalf("auth=%q status=%d want 407", badAuth, resp.StatusCode)
		}
	}

	// 2. Rebound hostnames (unresolvable at save time, public at save time, private, metadata) -> 403 Forbidden.
	for _, blockedURL := range []string{
		"http://later-rebind.example:" + secretURL.Port() + "/metrics",
		"http://public-then-rebind.example:" + secretURL.Port() + "/metrics",
		"http://private-rebind.example:9100/metrics",
		"http://metadata-rebind.example:80/latest/meta-data/",
		fmt.Sprintf("http://127.0.0.1:%d/metrics", proxy.Port()),
	} {
		resp := sendProxyHTTP(blockedURL, authHeader)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("blocked target %s status=%d body=%q want 403", blockedURL, resp.StatusCode, string(body))
		}
		if !strings.Contains(string(body), outbound.ErrBlockedAddress.Error()) {
			t.Fatalf("blocked target %s body=%q missing policy reason", blockedURL, string(body))
		}
		if reason := proxy.LastBlockedReason(blockedURL); reason != outbound.ErrBlockedAddress.Error() {
			t.Fatalf("LastBlockedReason(%s)=%q want %q", blockedURL, reason, outbound.ErrBlockedAddress.Error())
		}
	}
	if secretHits.Load() != 0 {
		t.Fatalf("blocked HTTP target was contacted %d times", secretHits.Load())
	}

	// 3. Allowlisted private target succeeds via HTTP and never sees Proxy-Authorization.
	allowedTargetURL := "http://allowlisted.internal:" + allowedHTTPURL.Port() + "/metrics"
	resp := sendProxyHTTP(allowedTargetURL, authHeader)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "allowed_http_metric 1") {
		t.Fatalf("allowlisted HTTP target status=%d body=%q", resp.StatusCode, string(body))
	}
	if leaked, _ := receivedProxyAuth.Load().(string); leaked != "" {
		t.Fatalf("Proxy-Authorization header leaked to upstream target: %q", leaked)
	}

	// 4. HTTPS via CONNECT: unauthenticated CONNECT -> 407.
	connectRaw := func(targetAuthority, hostHeader, auth string) (int, string, net.Conn, *bufio.Reader) {
		t.Helper()
		conn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
		if err != nil {
			t.Fatalf("dial proxy: %v", err)
		}
		var reqBuf strings.Builder
		fmt.Fprintf(&reqBuf, "CONNECT %s HTTP/1.1\r\n", targetAuthority)
		fmt.Fprintf(&reqBuf, "Host: %s\r\n", hostHeader)
		if auth != "" {
			fmt.Fprintf(&reqBuf, "Proxy-Authorization: %s\r\n", auth)
		}
		reqBuf.WriteString("\r\n")
		if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
			conn.Close()
			t.Fatalf("write CONNECT: %v", err)
		}
		br := bufio.NewReader(conn)
		connectResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil {
			conn.Close()
			t.Fatalf("read CONNECT response: %v", err)
		}
		if connectResp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(connectResp.Body)
			connectResp.Body.Close()
			conn.Close()
			return connectResp.StatusCode, string(b), nil, nil
		}
		return connectResp.StatusCode, "", conn, br
	}

	if status, _, _, _ := connectRaw(
		"allowlisted-tls.internal:"+allowedHTTPSURL.Port(),
		proxy.Addr(),
		"",
	); status != http.StatusProxyAuthRequired {
		t.Fatalf("unauthenticated CONNECT status=%d want 407", status)
	}

	// 5. HTTPS via CONNECT to rebound/blocked targets -> 403 (even with vmagent's Host: <proxyAddr> header).
	for _, authority := range []string{
		"later-rebind.example:" + secretTLSURL.Port(),
		"metadata-rebind.example:443",
		fmt.Sprintf("127.0.0.1:%d", proxy.Port()),
	} {
		status, errBody, _, _ := connectRaw(authority, proxy.Addr(), authHeader)
		if status != http.StatusForbidden {
			t.Fatalf("blocked CONNECT %s status=%d body=%q want 403", authority, status, errBody)
		}
	}
	if secretTLSHits.Load() != 0 {
		t.Fatalf("blocked HTTPS target was contacted %d times", secretTLSHits.Load())
	}

	// 6. HTTPS via CONNECT to allowlisted target succeeds end-to-end with vmagent's exact Host: <proxyAddr> wire format.
	status, errBody, tunnelConn, _ := connectRaw(
		"allowlisted-tls.internal:"+allowedHTTPSURL.Port(),
		proxy.Addr(),
		authHeader,
	)
	if status != http.StatusOK || tunnelConn == nil {
		t.Fatalf("allowlisted CONNECT status=%d body=%q", status, errBody)
	}
	tlsConn := tls.Client(tunnelConn, &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // test-only httptest self-signed cert
	})
	if _, err := io.WriteString(
		tlsConn,
		"GET /metrics HTTP/1.1\r\nHost: allowlisted-tls.internal\r\nConnection: close\r\n\r\n",
	); err != nil {
		tlsConn.Close()
		t.Fatalf("write tunneled GET: %v", err)
	}
	tunneledResp, err := http.ReadResponse(bufio.NewReader(tlsConn), nil)
	if err != nil {
		tlsConn.Close()
		t.Fatalf("read tunneled response: %v", err)
	}
	tunneledBody, _ := io.ReadAll(tunneledResp.Body)
	tunneledResp.Body.Close()
	tlsConn.Close()
	if tunneledResp.StatusCode != http.StatusOK || !strings.Contains(string(tunneledBody), "allowed_https_metric 1") {
		t.Fatalf("tunneled HTTPS response status=%d body=%q", tunneledResp.StatusCode, string(tunneledBody))
	}

	// 7. Verify proxy metrics fired and credential never appeared in any logs or string formatting.
	blockedMu.Lock()
	unauthCount := blockedCounts[EgressBlockUnauthorized]
	policyCount := blockedCounts[EgressBlockPolicy]
	blockedMu.Unlock()
	if unauthCount < 3 || policyCount < 7 {
		t.Fatalf("unexpected block counts: unauthorized=%d policy=%d", unauthCount, policyCount)
	}
	if strings.Contains(logBuf.String(), settings.Password) {
		t.Fatalf("proxy password leaked into logs:\n%s", logBuf.String())
	}
	if strings.Contains(settings.String(), settings.Password) ||
		strings.Contains(fmt.Sprintf("%#v", settings), settings.Password) {
		t.Fatalf("proxy password leaked in String()/GoString(): %s / %#v", settings.String(), settings)
	}
}

func TestEgressProxyAllowPrivateStillBlocksMetadataAndSelfPort(t *testing.T) {
	resolver := &switchingResolver{}
	resolver.Set("meta.example", netip.MustParseAddr("169.254.169.254"))
	resolver.Set("meta6.example", netip.MustParseAddr("fd00:ec2::254"))

	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:   outbound.Policy{AllowPrivate: true},
		Resolver: resolver,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed)},
		Timeout:   5 * time.Second,
	}
	for _, target := range []string{
		"http://meta.example:80/latest/meta-data/",
		"http://meta6.example:80/latest/meta-data/",
		fmt.Sprintf("http://127.0.0.1:%d/metrics", proxy.Port()),
	} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request %s err=%v", target, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("AllowPrivate target %s status=%d want 403", target, resp.StatusCode)
		}
	}
}

func TestRenderAndWriteConfigIncludesProxyAuthMode0600AndNeverLogsCredential(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	if _, err := store.CreateProject(ctx, "One", "p1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProject(ctx, "Two", "p2"); err != nil {
		t.Fatal(err)
	}
	a, err := store.CreateScrapeTarget(ctx, meta.ScrapeTargetCreate{
		ProjectSlug: "p1", Name: "node-a", URL: "http://exporter-a.example.com:9100/metrics", Interval: "15s",
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.CreateScrapeTarget(ctx, meta.ScrapeTargetCreate{
		ProjectSlug: "p2", Name: "node-b", URL: "https://exporter-b.example.com:9443/metrics", Interval: "30s",
	})
	if err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	proxy, err := StartEgressProxy(EgressProxyConfig{Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	cfgPath := filepath.Join(t.TempDir(), "scrape", "scrape.yml")
	if err := WriteConfigWithProxy(ctx, store, cfgPath, settings, logger); err != nil {
		t.Fatalf("WriteConfigWithProxy: %v", err)
	}

	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("scrape.yml mode=%#o want 0600", info.Mode().Perm())
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	rendered := string(data)
	if strings.Count(rendered, "proxy_url: "+settings.URL) != 2 {
		t.Fatalf("expected proxy_url on both jobs:\n%s", rendered)
	}
	if strings.Count(rendered, "disable_keepalive: true") != 2 {
		t.Fatalf("expected disable_keepalive: true on both jobs:\n%s", rendered)
	}
	wantUserA := FormatProxyUsername(a.Project.ID, a.ID)
	wantUserB := FormatProxyUsername(b.Project.ID, b.ID)
	if !strings.Contains(rendered, "username: "+wantUserA) ||
		!strings.Contains(rendered, "username: "+wantUserB) ||
		strings.Count(rendered, "password: "+settings.Password) != 2 {
		t.Fatalf("expected per-job proxy_basic_auth on both jobs:\n%s", rendered)
	}
	if !strings.Contains(rendered, "job_name: "+JobName(a)) || !strings.Contains(rendered, "job_name: "+JobName(b)) {
		t.Fatalf("missing job names:\n%s", rendered)
	}

	// Verify Service rollback after failed reload preserves proxy settings on disk.
	svc := NewService(Config{
		Store:      store,
		ConfigPath: cfgPath,
		Proxy:      proxy,
		Logger:     logger,
		Reload: func() error {
			return fmt.Errorf("reload rejected")
		},
	})
	if _, err := svc.Create(ctx, "p1", Input{
		Name: "rolled-back", URL: "http://exporter-c.example.com:9100/metrics", Interval: "15s",
	}); err == nil {
		t.Fatal("expected create to fail on reload error")
	}
	afterRollback, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(afterRollback), "proxy_url: "+settings.URL) != 2 ||
		strings.Count(string(afterRollback), "password: "+settings.Password) != 2 {
		t.Fatalf("rollback dropped proxy settings:\n%s", afterRollback)
	}
	if strings.Contains(logBuf.String(), settings.Password) {
		t.Fatalf("proxy password leaked into service logs:\n%s", logBuf.String())
	}

	// Partial proxy settings must fail closed.
	if _, err := RenderWithProxy(
		[]meta.ScrapeTargetView{a},
		ProxySettings{URL: settings.URL},
	); err == nil {
		t.Fatal("expected partial ProxySettings without credentials to fail")
	}
}

func TestEgressProxyShutdownClosesActiveConnectTunnelsAndListener(t *testing.T) {
	// Upstream TCP listener that holds connections open indefinitely until closed.
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamLn.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := upstreamLn.Accept()
		if acceptErr == nil {
			accepted <- conn
		}
	}()

	policy, err := outbound.ParseAllowlist([]string{upstreamLn.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy: policy,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Establish an active CONNECT tunnel.
	clientConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()
	_, err = fmt.Fprintf(
		clientConn,
		"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		upstreamLn.Addr().String(),
		proxy.Addr(),
		basicProxyAuthHeader(proxy.Settings()),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT err=%v resp=%v", err, resp)
	}
	upstreamConn := <-accepted
	defer upstreamConn.Close()

	// Shutdown must promptly close the active tunnel and release the listener without hanging.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := proxy.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("proxy.Shutdown: %v", err)
	}
	// Listener must no longer accept new connections.
	if dialConn, dialErr := net.DialTimeout("tcp", proxy.Addr(), 200*time.Millisecond); dialErr == nil {
		dialConn.Close()
		t.Fatal("proxy listener still accepting connections after Shutdown")
	}
}

func TestEgressProxyDoesNotFollowRedirectsRejectsPOSTAndClearsBlockOnRecovery(t *testing.T) {
	var redirectHits atomic.Int32
	redirectDest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		_, _ = io.WriteString(w, "should_never_be_scraped 1\n")
	}))
	defer redirectDest.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectDest.URL+"/metrics", http.StatusFound)
	}))
	defer redirector.Close()
	redirectorURL, _ := url.Parse(redirector.URL)

	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "recovered_metric 1\n")
	}))
	defer healthy.Close()
	healthyURL, _ := url.Parse(healthy.URL)

	policy, err := outbound.ParseAllowlist([]string{
		redirectorURL.Host,
		"flapping.internal:" + healthyURL.Port(),
	})
	if err != nil {
		t.Fatal(err)
	}
	resolver := &switchingResolver{}
	resolver.Set("flapping.internal", netip.MustParseAddr("169.254.169.254"))

	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:   policy,
		Resolver: resolver,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed)},
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Proxy must not follow 302 redirects from upstream targets.
	req, _ := http.NewRequest(http.MethodGet, redirector.URL+"/metrics", nil)
	req.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("redirect probe: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("redirect status=%d want 302 passed through", resp.StatusCode)
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("redirect destination was contacted %d times", redirectHits.Load())
	}

	// 2. Non-GET/HEAD/CONNECT methods are refused with 405.
	postReq, _ := http.NewRequest(http.MethodPost, redirector.URL+"/metrics", strings.NewReader("x"))
	postReq.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
	postResp, err := client.Do(postReq)
	if err != nil {
		t.Fatalf("POST probe: %v", err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d want 405", postResp.StatusCode)
	}

	// 3. Blocked target records reason, then clears once DNS recovers to allowlisted IP.
	flappingURL := "http://flapping.internal:" + healthyURL.Port() + "/metrics"
	req1, _ := http.NewRequest(http.MethodGet, flappingURL, nil)
	req1.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatalf("blocked flapping probe: %v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusForbidden {
		t.Fatalf("blocked flapping status=%d want 403", resp1.StatusCode)
	}
	if reason := proxy.LastBlockedReason(flappingURL); reason != outbound.ErrBlockedAddress.Error() {
		t.Fatalf("LastBlockedReason=%q want %q", reason, outbound.ErrBlockedAddress.Error())
	}

	resolver.Set("flapping.internal", netip.MustParseAddr("127.0.0.1"))
	req2, _ := http.NewRequest(http.MethodGet, flappingURL, nil)
	req2.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("recovered flapping probe: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("recovered flapping status=%d want 200", resp2.StatusCode)
	}
	if reason := proxy.LastBlockedReason(flappingURL); reason != "" {
		t.Fatalf("LastBlockedReason should clear after recovery, got %q", reason)
	}
}

func TestZonedIPv6RejectedAtWriteTimeAndProxy(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	if _, err := store.CreateProject(ctx, "ZoneProj", "zone-proj"); err != nil {
		t.Fatal(err)
	}

	// Start proxy with both strict and AllowPrivate policies to test both modes.
	for _, allowPrivate := range []bool{false, true} {
		name := "strict"
		if allowPrivate {
			name = "allow-private"
		}
		t.Run(name, func(t *testing.T) {
			policy := outbound.Policy{AllowPrivate: allowPrivate}
			proxy, err := StartEgressProxy(EgressProxyConfig{
				Policy: policy,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = proxy.Shutdown(context.Background()) }()

			svc := NewService(Config{
				Store:          store,
				ConfigPath:     filepath.Join(t.TempDir(), "scrape.yml"),
				OutboundPolicy: policy,
				Proxy:          proxy,
			})

			zonedURLs := []string{
				"https://[64:ff9b::a00:5%252525lo]:9100/metrics",
				"https://[64:ff9b::a00:5%25lo]:9100/metrics",
				"https://[64:ff9b:1::1%25lo]:9100/metrics",
				"https://[100::1%25lo]:9100/metrics",
				"https://[fd00:ec2::254%25lo]:9100/metrics",
				"https://[fd20:ce::254%25lo]:9100/metrics",
				"https://[fe80::1%25lo]:9100/metrics",
				"https://[2606:2800:220:1:248:1893:25c8:1946%25lo]:9100/metrics",
			}
			for i, rawURL := range zonedURLs {
				if _, err := svc.Create(ctx, "zone-proj", Input{
					Name:     fmt.Sprintf("zoned-%d", i),
					URL:      rawURL,
					Interval: "15s",
				}); err == nil {
					t.Errorf("Service.Create(%s) accepted zoned IPv6 target, want error", rawURL)
				}
			}

			authHeader := basicProxyAuthHeader(proxy.Settings())

			// Proxy CONNECT must refuse every zoned authority (both raw %lo and %25lo).
			for _, authority := range []string{
				"[64:ff9b::a00:5%lo]:9100",
				"[64:ff9b::a00:5%25lo]:9100",
				"[64:ff9b:1::1%lo]:9100",
				"[100::1%lo]:9100",
				"[fd00:ec2::254%lo]:9100",
				"[fd20:ce::254%lo]:9100",
				"[fe80::1%lo]:9100",
				"[2606:2800:220:1:248:1893:25c8:1946%lo]:9100",
			} {
				conn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				_, err = fmt.Fprintf(
					conn,
					"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
					authority,
					proxy.Addr(),
					authHeader,
				)
				if err != nil {
					conn.Close()
					t.Fatal(err)
				}
				resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
				conn.Close()
				if err != nil {
					t.Fatalf("CONNECT %s read response err=%v", authority, err)
				}
				if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
					t.Errorf("CONNECT %s status=%d want 400 or 403", authority, resp.StatusCode)
				}
			}

			// Proxy plain HTTP GET must also refuse zoned targets.
			for _, rawTarget := range []string{
				"http://[64:ff9b::a00:5%25lo]:9100/metrics",
				"http://[100::1%25lo]:9100/metrics",
				"http://[fd00:ec2::254%25lo]:9100/metrics",
				"http://[fe80::1%25lo]:9100/metrics",
				"http://[2606:2800:220:1:248:1893:25c8:1946%25lo]:9100/metrics",
			} {
				conn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				_, err = fmt.Fprintf(
					conn,
					"GET %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\nConnection: close\r\n\r\n",
					rawTarget,
					proxy.Addr(),
					authHeader,
				)
				if err != nil {
					conn.Close()
					t.Fatal(err)
				}
				resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
				conn.Close()
				if err != nil {
					t.Fatalf("GET %s read response err=%v", rawTarget, err)
				}
				if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
					t.Errorf("GET %s status=%d want 400 or 403", rawTarget, resp.StatusCode)
				}
			}
		})
	}
}

func TestEgressProxyConnectTunnelClosesWhenClientClosesAndPeerIgnoresFIN(t *testing.T) {
	// Upstream accepts TCP connections and intentionally ignores FIN (never replies or closes).
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamLn.Close()

	var heldMu sync.Mutex
	var heldConns []net.Conn
	defer func() {
		heldMu.Lock()
		for _, c := range heldConns {
			_ = c.Close()
		}
		heldMu.Unlock()
	}()
	accepted := make(chan struct{}, 16)
	go func() {
		for {
			c, acceptErr := upstreamLn.Accept()
			if acceptErr != nil {
				return
			}
			heldMu.Lock()
			heldConns = append(heldConns, c)
			heldMu.Unlock()
			accepted <- struct{}{}
		}
	}()

	policy, err := outbound.ParseAllowlist([]string{upstreamLn.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy: policy,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	// Open 5 CONNECT tunnels and immediately close all 5 clients while upstream ignores FIN.
	for i := range 5 {
		clientConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, err = fmt.Fprintf(
			clientConn,
			"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
			upstreamLn.Addr().String(),
			proxy.Addr(),
			basicProxyAuthHeaderForOwner(proxy.Settings(), 1, i+1),
		)
		if err != nil {
			clientConn.Close()
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(clientConn), &http.Request{Method: http.MethodConnect})
		if err != nil || resp.StatusCode != http.StatusOK {
			clientConn.Close()
			t.Fatalf("CONNECT err=%v resp=%v", err, resp)
		}
		<-accepted
		_ = clientConn.Close()
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if proxy.activeConnCount() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	leaked := proxy.activeConnCount()
	t.Fatalf("CONNECT tunnels leaked after clients closed: activeConns=%d want 0", leaked)
}

func TestRenderEnabledTargetsWithoutProxyFailsClosed(t *testing.T) {
	enabled := []meta.ScrapeTargetView{
		{
			ID:       1,
			Project:  meta.ProjectInfo{ID: 1, Slug: "alpha"},
			Name:     "node",
			URL:      "http://exporter.example.com:9100/metrics",
			Interval: "15s",
			Enabled:  true,
		},
	}
	if _, err := RenderWithProxy(enabled, ProxySettings{}); !errors.Is(err, ErrProxyRequired) {
		t.Fatalf("RenderWithProxy(enabled, ProxySettings{}) err=%v want ErrProxyRequired", err)
	}
	disabled := []meta.ScrapeTargetView{
		{
			ID:       2,
			Project:  meta.ProjectInfo{ID: 1, Slug: "alpha"},
			Name:     "off",
			URL:      "http://exporter.example.com:9100/metrics",
			Interval: "15s",
			Enabled:  false,
		},
	}
	out, err := RenderWithProxy(disabled, ProxySettings{})
	if err != nil {
		t.Fatalf("RenderWithProxy(disabled, ProxySettings{}) err=%v want empty config", err)
	}
	if string(out) != emptyScrapeConfigYAML {
		t.Fatalf("RenderWithProxy(disabled)=%q want %q", string(out), emptyScrapeConfigYAML)
	}
}

func TestEgressProxyThrottlesBlockedWarningLogsWhileCountingAllMetrics(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	var metricCount atomic.Int32

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	proxy, err := StartEgressProxy(EgressProxyConfig{
		Logger: logger,
		Now:    clock,
		OnBlocked: func(reason EgressBlockReason) {
			if reason == EgressBlockPolicy {
				metricCount.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed)}, Timeout: 2 * time.Second}

	for range 10 {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9100/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status=%d want 403", resp.StatusCode)
		}
	}

	if got := metricCount.Load(); got != 10 {
		t.Fatalf("metric count=%d want 10", got)
	}
	warnLines := strings.Count(logBuf.String(), "scrape egress proxy blocked outbound target")
	if warnLines != 1 {
		t.Fatalf("warn log lines=%d want 1 (throttled per reason window):\n%s", warnLines, logBuf.String())
	}

	// Advance clock past window -> next block logs again.
	clockMu.Lock()
	now = now.Add(time.Minute)
	clockMu.Unlock()

	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9100/metrics", nil)
	req.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := metricCount.Load(); got != 11 {
		t.Fatalf("metric count after window=%d want 11", got)
	}
	if warnLines := strings.Count(logBuf.String(), "scrape egress proxy blocked outbound target"); warnLines != 2 {
		t.Fatalf("warn log lines after window=%d want 2:\n%s", warnLines, logBuf.String())
	}
}

func TestEgressProxyConnectTunnelEnforcesIdleAndLifetimeBounds(t *testing.T) {
	t.Run("silent peer closed by idle timeout", func(t *testing.T) {
		upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer upstreamLn.Close()
		var heldMu sync.Mutex
		var held []net.Conn
		defer func() {
			heldMu.Lock()
			for _, c := range held {
				_ = c.Close()
			}
			heldMu.Unlock()
		}()
		go func() {
			for {
				c, acceptErr := upstreamLn.Accept()
				if acceptErr != nil {
					return
				}
				heldMu.Lock()
				held = append(held, c)
				heldMu.Unlock()
			}
		}()

		policy, err := outbound.ParseAllowlist([]string{upstreamLn.Addr().String()})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy:      policy,
			IdleTimeout: 60 * time.Millisecond,
			MaxLifetime: 500 * time.Millisecond,
			Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		clientConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer clientConn.Close()
		_, err = fmt.Fprintf(
			clientConn,
			"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
			upstreamLn.Addr().String(),
			proxy.Addr(),
			basicProxyAuthHeader(proxy.Settings()),
		)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(clientConn), &http.Request{Method: http.MethodConnect})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT err=%v resp=%v", err, resp)
		}

		// Neither client nor upstream sends bytes: idle timeout must close the tunnel.
		deadline := time.Now().Add(400 * time.Millisecond)
		for time.Now().Before(deadline) {
			if proxy.activeConnCount() == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("silent CONNECT tunnel did not close within idle bound: activeConns=%d", proxy.activeConnCount())
	})

	t.Run("slow-drip peer closed by max lifetime", func(t *testing.T) {
		upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer upstreamLn.Close()
		stopDrip := make(chan struct{})
		defer close(stopDrip)
		go func() {
			c, acceptErr := upstreamLn.Accept()
			if acceptErr != nil {
				return
			}
			defer c.Close()
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopDrip:
					return
				case <-ticker.C:
					if _, wErr := c.Write([]byte("x")); wErr != nil {
						return
					}
				}
			}
		}()

		policy, err := outbound.ParseAllowlist([]string{upstreamLn.Addr().String()})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy:      policy,
			IdleTimeout: 80 * time.Millisecond,
			MaxLifetime: 150 * time.Millisecond,
			Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		clientConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer clientConn.Close()
		_, err = fmt.Fprintf(
			clientConn,
			"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
			upstreamLn.Addr().String(),
			proxy.Addr(),
			basicProxyAuthHeader(proxy.Settings()),
		)
		if err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(clientConn)
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT err=%v resp=%v", err, resp)
		}
		// Drain client side so TCP backpressure doesn't stall the drip.
		go func() { _, _ = io.Copy(io.Discard, br) }()

		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if proxy.activeConnCount() == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("slow-drip CONNECT tunnel outlived maxLifetime: activeConns=%d", proxy.activeConnCount())
	})
}

func TestEgressProxyConcurrencyCapReturns503AndCountsMetric(t *testing.T) {
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamLn.Close()
	go func() {
		for {
			c, acceptErr := upstreamLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	httpEntered := make(chan struct{}, 1)
	releaseHTTP := make(chan struct{})
	slowHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case httpEntered <- struct{}{}:
		default:
		}
		select {
		case <-releaseHTTP:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "ok_metric 1\n")
	}))
	defer slowHTTP.Close()
	slowHTTPURL, _ := url.Parse(slowHTTP.URL)

	policy, err := outbound.ParseAllowlist([]string{upstreamLn.Addr().String(), slowHTTPURL.Host})
	if err != nil {
		t.Fatal(err)
	}
	var capBlocked atomic.Int32
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:        policy,
		MaxConcurrent: 2,
		IdleTimeout:   2 * time.Second,
		MaxLifetime:   4 * time.Second,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnBlocked: func(reason EgressBlockReason) {
			if reason == EgressBlockCapacityGlobal {
				capBlocked.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	authHeader := basicProxyAuthHeader(settings)

	// Slot 1: active CONNECT tunnel.
	tunnelConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(
		tunnelConn,
		"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		upstreamLn.Addr().String(),
		proxy.Addr(),
		authHeader,
	)
	if err != nil {
		tunnelConn.Close()
		t.Fatal(err)
	}
	connectResp, err := http.ReadResponse(bufio.NewReader(tunnelConn), &http.Request{Method: http.MethodConnect})
	if err != nil || connectResp.StatusCode != http.StatusOK {
		tunnelConn.Close()
		t.Fatalf("slot 1 CONNECT err=%v resp=%v", err, connectResp)
	}

	// Slot 2: in-flight plain-HTTP scrape.
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed)}, Timeout: 3 * time.Second}
	httpDone := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, slowHTTP.URL+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", authHeader)
		resp, doErr := client.Do(req)
		if doErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		httpDone <- doErr
	}()
	select {
	case <-httpEntered:
	case <-time.After(2 * time.Second):
		tunnelConn.Close()
		close(releaseHTTP)
		t.Fatal("slot 2 HTTP request did not reach upstream")
	}

	// Slot 3 (both HTTP and CONNECT) must be rejected with 503 and increment capacity metric.
	overReq, _ := http.NewRequest(http.MethodGet, slowHTTP.URL+"/metrics", nil)
	overReq.Header.Set("Proxy-Authorization", authHeader)
	overResp, err := client.Do(overReq)
	if err != nil {
		tunnelConn.Close()
		close(releaseHTTP)
		t.Fatalf("over-cap HTTP err=%v", err)
	}
	overResp.Body.Close()
	if overResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("over-cap HTTP status=%d want 503", overResp.StatusCode)
	}

	overConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		tunnelConn.Close()
		close(releaseHTTP)
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(
		overConn,
		"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		upstreamLn.Addr().String(),
		proxy.Addr(),
		authHeader,
	)
	overConnectResp, err := http.ReadResponse(bufio.NewReader(overConn), &http.Request{Method: http.MethodConnect})
	overConn.Close()
	if err != nil || overConnectResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("over-cap CONNECT err=%v status=%v want 503", err, overConnectResp)
	}
	if capBlocked.Load() != 2 {
		t.Fatalf("capacity metric count=%d want 2", capBlocked.Load())
	}

	// Release both slots -> next request succeeds.
	_ = tunnelConn.Close()
	close(releaseHTTP)
	if err := <-httpDone; err != nil {
		t.Fatalf("slot 2 HTTP err=%v", err)
	}

	okReq, _ := http.NewRequest(http.MethodGet, slowHTTP.URL+"/metrics", nil)
	okReq.Header.Set("Proxy-Authorization", authHeader)
	okResp, err := client.Do(okReq)
	if err != nil {
		t.Fatalf("post-release HTTP err=%v", err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("post-release HTTP status=%d want 200", okResp.StatusCode)
	}
}

func TestEgressProxyPlainHTTPHeaderAndIdleBodyTimeouts(t *testing.T) {
	stallHeaders := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer stallHeaders.Close()
	stallHeadersURL, _ := url.Parse(stallHeaders.URL)

	stallBody := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "partial ")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer stallBody.Close()
	stallBodyURL, _ := url.Parse(stallBody.URL)

	policy, err := outbound.ParseAllowlist([]string{stallHeadersURL.Host, stallBodyURL.Host})
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:                policy,
		ResponseHeaderTimeout: 60 * time.Millisecond,
		IdleTimeout:           60 * time.Millisecond,
		MaxLifetime:           300 * time.Millisecond,
		MaxConcurrent:         1,
		Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed)}, Timeout: 2 * time.Second}

	// 1. Response header timeout returns 504 promptly and releases slot.
	start := time.Now()
	req1, _ := http.NewRequest(http.MethodGet, stallHeaders.URL+"/metrics", nil)
	req1.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatalf("stallHeaders err=%v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("stallHeaders status=%d want 504", resp1.StatusCode)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("stallHeaders took %s, expected prompt timeout", elapsed)
	}

	// 2. Idle body timeout aborts truncated body promptly and releases slot (MaxConcurrent=1).
	start = time.Now()
	req2, _ := http.NewRequest(http.MethodGet, stallBody.URL+"/metrics", nil)
	req2.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("stallBody Do err=%v", err)
	}
	_, readErr := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if readErr == nil {
		t.Fatal("expected error reading stalled HTTP body after idle timeout")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("stallBody took %s, expected prompt idle timeout", elapsed)
	}

	// Confirm the single concurrency slot was freed by verifying a quick blocked check returns 403 (not 503).
	req3, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9100/metrics", nil)
	req3.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
	resp3, err := client.Do(req3)
	if err != nil {
		t.Fatalf("post-timeout probe err=%v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("post-timeout probe status=%d want 403 (slot leaked?)", resp3.StatusCode)
	}
}

func TestEgressProxyUnexpectedDeathSurfacesInHealthError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	proxy, err := startEgressProxyWithListener(ln, EgressProxyConfig{Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	if !proxy.Serving() {
		t.Fatal("proxy.Serving() = false immediately after start")
	}

	svc := NewService(Config{Proxy: proxy})
	if got := svc.HealthError("http://exporter.example.com:9100/metrics"); got != "" {
		t.Fatalf("healthy proxy HealthError=%q want empty", got)
	}

	// Close the underlying listener directly to simulate unexpected accept-loop death.
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-proxy.serveDone:
	case <-time.After(time.Second):
		t.Fatal("proxy serve goroutine did not exit after listener closed")
	}
	if proxy.Serving() {
		t.Fatal("proxy.Serving() = true after listener died")
	}
	if got := svc.HealthError("http://exporter.example.com:9100/metrics"); got != proxyUnavailableReason {
		t.Fatalf("dead proxy HealthError=%q want %q", got, proxyUnavailableReason)
	}
	if !strings.Contains(logBuf.String(), "scrape egress proxy stopped unexpectedly") {
		t.Fatalf("expected unexpected stop warning log, got:\n%s", logBuf.String())
	}
}

func TestPerReplicaProxySettingsRenderingAndStandbyEmpty(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	if _, err := store.CreateProject(ctx, "HA", "ha"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateScrapeTarget(ctx, meta.ScrapeTargetCreate{
		ProjectSlug: "ha",
		Name:        "ha-node",
		URL:         "https://exporter.example.com:9443/metrics",
		Interval:    "15s",
	}); err != nil {
		t.Fatal(err)
	}

	proxyA, err := StartEgressProxy(EgressProxyConfig{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxyA.Shutdown(ctx) }()

	proxyB, err := StartEgressProxy(EgressProxyConfig{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxyB.Shutdown(ctx) }()

	cfgPathA := filepath.Join(t.TempDir(), "replica-a.yml")
	cfgPathB := filepath.Join(t.TempDir(), "replica-b.yml")
	svcA := NewService(Config{Store: store, ConfigPath: cfgPathA, Proxy: proxyA})
	svcB := NewService(Config{Store: store, ConfigPath: cfgPathB, Proxy: proxyB})

	// Replica A is active leader; replica B is standby.
	svcA.mu.Lock()
	errA := svcA.syncActiveLocked(ctx, true)
	svcA.mu.Unlock()
	if errA != nil {
		t.Fatalf("replica A active sync: %v", errA)
	}
	svcB.mu.Lock()
	errB := svcB.syncStandbyLocked()
	svcB.mu.Unlock()
	if errB != nil {
		t.Fatalf("replica B standby sync: %v", errB)
	}

	renderedA, err := os.ReadFile(cfgPathA)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(renderedA), "proxy_url: "+proxyA.Settings().URL) ||
		!strings.Contains(string(renderedA), "password: "+proxyA.Settings().Password) ||
		strings.Contains(string(renderedA), proxyB.Settings().Password) {
		t.Fatalf("replica A rendered unexpected proxy settings:\n%s", renderedA)
	}
	renderedBStandby, err := os.ReadFile(cfgPathB)
	if err != nil {
		t.Fatal(err)
	}
	if string(renderedBStandby) != emptyScrapeConfigYAML {
		t.Fatalf("replica B standby config=%q want %q", string(renderedBStandby), emptyScrapeConfigYAML)
	}

	// Failover: replica B becomes active leader and renders its own local proxy settings.
	svcB.mu.Lock()
	errB = svcB.syncActiveLocked(ctx, true)
	svcB.mu.Unlock()
	if errB != nil {
		t.Fatalf("replica B failover sync: %v", errB)
	}
	renderedBActive, err := os.ReadFile(cfgPathB)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(renderedBActive), "proxy_url: "+proxyB.Settings().URL) ||
		!strings.Contains(string(renderedBActive), "password: "+proxyB.Settings().Password) ||
		strings.Contains(string(renderedBActive), proxyA.Settings().Password) {
		t.Fatalf("replica B failover rendered unexpected proxy settings:\n%s", renderedBActive)
	}
}

func waitForProxyIdle(t *testing.T, proxy *EgressProxy, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		g, pk, tk := proxy.slots.snapshot()
		if g == 0 && pk == 0 && tk == 0 && proxy.activeConnCount() == 0 && proxy.inFlightDials.Load() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	g, pk, tk := proxy.slots.snapshot()
	t.Fatalf(
		"proxy resources not released within %s: slots=(global=%d projKeys=%d targetKeys=%d) activeConns=%d inFlightDials=%d",
		timeout,
		g,
		pk,
		tk,
		proxy.activeConnCount(),
		proxy.inFlightDials.Load(),
	)
}

func startTestSYNBlackhole(t *testing.T, count int) ([]netip.Addr, int) {
	t.Helper()
	tmpLn, err := net.Listen("tcp4", "127.0.0.20:0")
	if err != nil {
		t.Fatal(err)
	}
	port := tmpLn.Addr().(*net.TCPAddr).Port
	_ = tmpLn.Close()

	var fds []int
	var fillers []net.Conn
	addrs := make([]netip.Addr, 0, count)
	for i := 0; i < count; i++ {
		ipStr := fmt.Sprintf("127.0.0.%d", 20+i)
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
		if err != nil {
			t.Fatalf("socket %s: %v", ipStr, err)
		}
		syscall.CloseOnExec(fd)
		_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
		ip := net.ParseIP(ipStr).To4()
		sa := &syscall.SockaddrInet4{Port: port}
		copy(sa.Addr[:], ip)
		if err := syscall.Bind(fd, sa); err != nil {
			_ = syscall.Close(fd)
			t.Fatalf("bind %s:%d: %v", ipStr, port, err)
		}
		if err := syscall.Listen(fd, 1); err != nil {
			_ = syscall.Close(fd)
			t.Fatalf("listen %s:%d: %v", ipStr, port, err)
		}
		fds = append(fds, fd)
		// Fill the backlog=1 accept queue (2 queued connections on Linux) so
		// subsequent SYNs are silently dropped and DialContext hangs until canceled.
		for j := 0; j < 2; j++ {
			c, err := net.DialTimeout("tcp4", fmt.Sprintf("%s:%d", ipStr, port), time.Second)
			if err != nil {
				t.Fatalf("fill %s:%d #%d: %v", ipStr, port, j, err)
			}
			fillers = append(fillers, c)
		}
		addrs = append(addrs, netip.MustParseAddr(ipStr))
	}
	t.Cleanup(func() {
		for _, c := range fillers {
			_ = c.Close()
		}
		for _, fd := range fds {
			_ = syscall.Close(fd)
		}
	})
	return addrs, port
}

func TestEgressProxyPlainHTTPAbortDuringDialStaysWithinCap(t *testing.T) {
	addrs, port := startTestSYNBlackhole(t, 5)
	resolver := &switchingResolver{
		records: map[string][]netip.Addr{
			"blackhole.example": addrs,
		},
	}
	policy, err := outbound.ParseAllowlist([]string{"127.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	const maxCap = 4
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:               policy,
		Resolver:             resolver,
		DialTimeout:          400 * time.Millisecond,
		IdleTimeout:          400 * time.Millisecond,
		MaxLifetime:          800 * time.Millisecond,
		MaxConcurrent:        maxCap,
		MaxConcurrentPerProj: maxCap,
		MaxConcurrentPerTgt:  2,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)

	// Sample concurrent in-flight dials while 20 plain-HTTP requests abort early.
	var peakDials atomic.Int64
	stopMonitor := make(chan struct{})
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		for {
			cur := proxy.inFlightDials.Load()
			for {
				prev := peakDials.Load()
				if cur <= prev || peakDials.CompareAndSwap(prev, cur) {
					break
				}
			}
			select {
			case <-stopMonitor:
				return
			default:
				time.Sleep(time.Millisecond)
			}
		}
	}()
	defer func() {
		close(stopMonitor)
		<-monitorDone
	}()

	var wg sync.WaitGroup
	for i := 1; i <= 20; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			reqCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer cancel()
			tr := &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr}
			req, _ := http.NewRequestWithContext(
				reqCtx,
				http.MethodGet,
				fmt.Sprintf("http://blackhole.example:%d/metrics?i=%d", port, id),
				nil,
			)
			req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, id))
			resp, doErr := client.Do(req)
			if doErr == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}(i)
	}
	wg.Wait()

	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		g, pk, tk := proxy.slots.snapshot()
		if proxy.inFlightDials.Load() == 0 && proxy.activeConnCount() == 0 && g == 0 && pk == 0 && tk == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if peak := peakDials.Load(); peak > maxCap {
		t.Fatalf("concurrent in-flight dials peaked at %d, exceeded cap %d", peak, maxCap)
	}
	if got := proxy.inFlightDials.Load(); got != 0 {
		t.Fatalf("in-flight dials leaked after client aborts: %d want 0", got)
	}
	if got := proxy.activeConnCount(); got != 0 {
		t.Fatalf("active connections leaked after client aborts: %d want 0", got)
	}
	if g, pk, tk := proxy.slots.snapshot(); g != 0 || pk != 0 || tk != 0 {
		t.Fatalf("slots leaked after client aborts: global=%d projKeys=%d targetKeys=%d", g, pk, tk)
	}

	// Verify ONE dial deadline covers all 5 resolved addresses combined (not 5 * DialTimeout).
	start := time.Now()
	tr := &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://blackhole.example:%d/metrics", port), nil)
	req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 99))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("single-deadline probe err=%v", err)
	}
	resp.Body.Close()
	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("single-deadline probe status=%d want 504", resp.StatusCode)
	}
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("dial across 5 addresses took %s, expected single DialTimeout (~400ms), not 5x", elapsed)
	}
}

func TestEgressProxyPerProjectAndPerTargetCapsAndIsolation(t *testing.T) {
	// Silent upstream accepts TCP and never speaks (stalls TLS handshakes).
	silentLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silentLn.Close()
	var silentConnsMu sync.Mutex
	var silentConns []net.Conn
	defer func() {
		silentConnsMu.Lock()
		for _, c := range silentConns {
			_ = c.Close()
		}
		silentConnsMu.Unlock()
	}()
	go func() {
		for {
			c, acceptErr := silentLn.Accept()
			if acceptErr != nil {
				return
			}
			silentConnsMu.Lock()
			silentConns = append(silentConns, c)
			silentConnsMu.Unlock()
		}
	}()

	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "healthy_metric 1\n")
	}))
	defer healthySrv.Close()
	healthyURL, _ := url.Parse(healthySrv.URL)

	policy, err := outbound.ParseAllowlist([]string{silentLn.Addr().String(), healthyURL.Host})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	counts := make(map[EgressBlockReason]int)
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:               policy,
		MaxConcurrent:        10,
		MaxConcurrentPerProj: 4,
		MaxConcurrentPerTgt:  2,
		IdleTimeout:          3 * time.Second,
		MaxLifetime:          6 * time.Second,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnBlocked: func(reason EgressBlockReason) {
			mu.Lock()
			counts[reason]++
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	openConnect := func(projectID, targetID int) (net.Conn, int) {
		t.Helper()
		c, dialErr := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		_, writeErr := fmt.Fprintf(
			c,
			"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
			silentLn.Addr().String(),
			proxy.Addr(),
			basicProxyAuthHeaderForOwner(settings, projectID, targetID),
		)
		if writeErr != nil {
			c.Close()
			t.Fatal(writeErr)
		}
		resp, readErr := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
		if readErr != nil {
			c.Close()
			t.Fatal(readErr)
		}
		resp.Body.Close()
		return c, resp.StatusCode
	}

	// 1. Hung target p1-t1 holds 2 slots -> 3rd exchange for p1-t1 hits per-target cap (503),
	// while sibling target p1-t2 in the same project still succeeds.
	t1c1, status := openConnect(1, 1)
	if status != http.StatusOK {
		t.Fatalf("p1-t1 slot 1 status=%d want 200", status)
	}
	t1c2, status := openConnect(1, 1)
	if status != http.StatusOK {
		t.Fatalf("p1-t1 slot 2 status=%d want 200", status)
	}
	t1c3, status := openConnect(1, 1)
	_ = t1c3.Close()
	if status != http.StatusServiceUnavailable {
		t.Fatalf("p1-t1 slot 3 status=%d want 503 (per-target cap)", status)
	}
	if got := proxy.LastTargetError(1, "https://"+silentLn.Addr().String()+"/metrics"); got != capacityTargetReason {
		t.Fatalf("LastTargetError(1)=%q want %q", got, capacityTargetReason)
	}

	// Sibling target p1-t2 in Project 1 succeeds despite p1-t1 being hung.
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	siblingReq, _ := http.NewRequest(http.MethodGet, healthySrv.URL+"/metrics", nil)
	siblingReq.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 2))
	siblingResp, err := client.Do(siblingReq)
	if err != nil {
		t.Fatalf("sibling target p1-t2 err=%v", err)
	}
	_, _ = io.Copy(io.Discard, siblingResp.Body)
	siblingResp.Body.Close()
	if siblingResp.StatusCode != http.StatusOK {
		t.Fatalf("sibling target p1-t2 status=%d want 200", siblingResp.StatusCode)
	}
	// Wait for the sibling GET handler's defer to release p1-t2's slot before
	// opening 2 concurrent tunnels for p1-t2.
	waitDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(waitDeadline) {
		if g, _, _ := proxy.slots.snapshot(); g == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 2. Project 1 saturates its per-project cap (4 slots via p1-t1 x2 + p1-t2 x2).
	t2c1, status := openConnect(1, 2)
	if status != http.StatusOK {
		t.Fatalf("p1-t2 slot 1 status=%d want 200", status)
	}
	t2c2, status := openConnect(1, 2)
	if status != http.StatusOK {
		t.Fatalf("p1-t2 slot 2 status=%d want 200", status)
	}
	// Additional target p1-t3 in Project 1 must be refused with per-project cap (503).
	t3c1, status := openConnect(1, 3)
	_ = t3c1.Close()
	if status != http.StatusServiceUnavailable {
		t.Fatalf("p1-t3 over project cap status=%d want 503", status)
	}
	if got := proxy.LastTargetError(3, "https://"+silentLn.Addr().String()+"/metrics"); got != capacityProjectReason {
		t.Fatalf("LastTargetError(3)=%q want %q", got, capacityProjectReason)
	}

	// Project 2 healthy targets must NOT be affected while Project 1 is saturated.
	for targetID := 101; targetID <= 105; targetID++ {
		req, _ := http.NewRequest(http.MethodGet, healthySrv.URL+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 2, targetID))
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatalf("project B target %d err=%v", targetID, doErr)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("project B target %d status=%d want 200", targetID, resp.StatusCode)
		}
	}

	// Close Project 1 tunnels and verify accounting returns cleanly to zero.
	_ = t1c1.Close()
	_ = t1c2.Close()
	_ = t2c1.Close()
	_ = t2c2.Close()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		g, pk, tk := proxy.slots.snapshot()
		if g == 0 && pk == 0 && tk == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if g, pk, tk := proxy.slots.snapshot(); g != 0 || pk != 0 || tk != 0 {
		t.Fatalf("slots not zero after tunnel close: global=%d projKeys=%d targetKeys=%d", g, pk, tk)
	}

	// 3. Malformed usernames after valid password must be refused (407) and counted.
	badUsernames := []string{"", "lo-scrape", "p0-t1", "p01-t1", "p1-t0", "p1-t01", "p1-t1-extra", "p-t1", "admin"}
	for _, user := range badUsernames {
		req, _ := http.NewRequest(http.MethodGet, healthySrv.URL+"/metrics", nil)
		req.Header.Set(
			"Proxy-Authorization",
			"Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+settings.Password)),
		)
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatalf("malformed username %q err=%v", user, doErr)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusProxyAuthRequired {
			t.Fatalf("malformed username %q status=%d want 407", user, resp.StatusCode)
		}
	}

	// 4. Leak-free per-key bookkeeping: many distinct project/target IDs must leave maps empty.
	for i := 1; i <= 200; i++ {
		req, _ := http.NewRequest(http.MethodGet, healthySrv.URL+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1000+i, 2000+i))
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatalf("distinct key %d err=%v", i, doErr)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("distinct key %d status=%d want 200", i, resp.StatusCode)
		}
	}
	waitForProxyIdle(t, proxy, 500*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if counts[EgressBlockCapacityTarget] != 1 {
		t.Fatalf("capacity_target count=%d want 1", counts[EgressBlockCapacityTarget])
	}
	if counts[EgressBlockCapacityProject] != 1 {
		t.Fatalf("capacity_project count=%d want 1", counts[EgressBlockCapacityProject])
	}
	if counts[EgressBlockUnauthorized] != len(badUsernames) {
		t.Fatalf("unauthorized count=%d want %d", counts[EgressBlockUnauthorized], len(badUsernames))
	}
}

func TestEgressProxySequentialExchangesNeverHitLifetime(t *testing.T) {
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_, _ = io.WriteString(w, "seq_http_metric 1\n")
	}))
	defer httpSrv.Close()
	httpURL, _ := url.Parse(httpSrv.URL)

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_, _ = io.WriteString(w, "seq_https_metric 1\n")
	}))
	defer tlsSrv.Close()
	tlsURL, _ := url.Parse(tlsSrv.URL)

	policy, err := outbound.ParseAllowlist([]string{httpURL.Host, tlsURL.Host})
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:      policy,
		IdleTimeout: 400 * time.Millisecond,
		MaxLifetime: 500 * time.Millisecond,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)
	auth := basicProxyAuthHeaderForOwner(settings, 1, 7)

	// 6 sequential exchanges * 100ms = ~600ms > MaxLifetime (500ms); with one
	// connection per scrape (DisableKeepAlives: true) none may hit MaxLifetime.
	httpClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	for i := 0; i < 6; i++ {
		req, _ := http.NewRequest(http.MethodGet, httpSrv.URL+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", auth)
		resp, doErr := httpClient.Do(req)
		if doErr != nil {
			t.Fatalf("HTTP exchange %d err=%v", i, doErr)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "seq_http_metric") {
			t.Fatalf("HTTP exchange %d status=%d readErr=%v body=%q", i, resp.StatusCode, readErr, string(body))
		}
	}

	tlsClient := &http.Client{
		Transport: &http.Transport{
			Proxy:              http.ProxyURL(proxyParsed),
			DisableKeepAlives:  true,
			ProxyConnectHeader: http.Header{"Proxy-Authorization": []string{auth}},
			TLSClientConfig:    &tls.Config{InsecureSkipVerify: true},
		},
		Timeout: 2 * time.Second,
	}
	for i := 0; i < 6; i++ {
		resp, doErr := tlsClient.Get(tlsSrv.URL + "/metrics")
		if doErr != nil {
			t.Fatalf("HTTPS exchange %d err=%v", i, doErr)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "seq_https_metric") {
			t.Fatalf("HTTPS exchange %d status=%d readErr=%v body=%q", i, resp.StatusCode, readErr, string(body))
		}
	}
}

func TestEgressProxyPlainHTTPTruncatedBodyAbortsClient(t *testing.T) {
	t.Run("upstream_truncated_content_length", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					buf := make([]byte, 4096)
					_, _ = conn.Read(buf)
					_, _ = io.WriteString(
						conn,
						"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 500\r\n\r\npartial_metric 1\n",
					)
					if tc, ok := conn.(*net.TCPConn); ok {
						_ = tc.SetLinger(0)
					}
				}(c)
			}
		}()

		policy, err := outbound.ParseAllowlist([]string{ln.Addr().String()})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy: policy,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		settings := proxy.Settings()
		proxyParsed, _ := url.Parse(settings.URL)
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
			Timeout:   2 * time.Second,
		}
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
		resp, doErr := client.Do(req)
		if doErr == nil {
			_, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil {
				t.Fatal("truncated Content-Length response returned clean EOF instead of transport error")
			}
		}
		waitForProxyIdle(t, proxy, 500*time.Millisecond)
	})

	t.Run("upstream_truncated_chunked", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, acceptErr := ln.Accept()
				if acceptErr != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					buf := make([]byte, 4096)
					_, _ = conn.Read(buf)
					line := "partial_metric 1\n"
					_, _ = fmt.Fprintf(
						conn,
						"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n",
						len(line),
						line,
					)
					if tc, ok := conn.(*net.TCPConn); ok {
						_ = tc.SetLinger(0)
					}
				}(c)
			}
		}()

		policy, err := outbound.ParseAllowlist([]string{ln.Addr().String()})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy: policy,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		settings := proxy.Settings()
		proxyParsed, _ := url.Parse(settings.URL)
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
			Timeout:   2 * time.Second,
		}
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
		resp, doErr := client.Do(req)
		if doErr == nil {
			_, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil {
				t.Fatal("truncated chunked response returned clean EOF instead of transport error")
			}
		}
		waitForProxyIdle(t, proxy, 500*time.Millisecond)
	})

	t.Run("proxy_idle_body_cutoff", func(t *testing.T) {
		stallBody := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "partial_chunked 1\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		}))
		defer stallBody.Close()
		u, _ := url.Parse(stallBody.URL)

		policy, err := outbound.ParseAllowlist([]string{u.Host})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy:                policy,
			DialTimeout:           2 * time.Second,
			ResponseHeaderTimeout: 2 * time.Second,
			IdleTimeout:           100 * time.Millisecond,
			MaxLifetime:           4 * time.Second,
			Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		settings := proxy.Settings()
		proxyParsed, _ := url.Parse(settings.URL)
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
			Timeout:   3 * time.Second,
		}
		start := time.Now()
		req, _ := http.NewRequest(http.MethodGet, stallBody.URL+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
		resp, doErr := client.Do(req)
		if doErr == nil {
			_, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil {
				t.Fatal("idle-body cutoff returned clean EOF instead of transport error")
			}
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("idle-body cutoff took %s, expected ~100ms (well below MaxLifetime 4s)", elapsed)
		}
		waitForProxyIdle(t, proxy, 500*time.Millisecond)
	})

	t.Run("proxy_lifetime_cutoff", func(t *testing.T) {
		slowDrip := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			ticker := time.NewTicker(30 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
					if _, err := io.WriteString(w, "drip_metric 1\n"); err != nil {
						return
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		}))
		defer slowDrip.Close()
		u, _ := url.Parse(slowDrip.URL)

		policy, err := outbound.ParseAllowlist([]string{u.Host})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy:                policy,
			DialTimeout:           2 * time.Second,
			ResponseHeaderTimeout: 2 * time.Second,
			IdleTimeout:           120 * time.Millisecond,
			MaxLifetime:           220 * time.Millisecond,
			Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		settings := proxy.Settings()
		proxyParsed, _ := url.Parse(settings.URL)
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
			Timeout:   3 * time.Second,
		}
		start := time.Now()
		req, _ := http.NewRequest(http.MethodGet, slowDrip.URL+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
		resp, doErr := client.Do(req)
		if doErr == nil {
			_, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil {
				t.Fatal("lifetime cutoff returned clean EOF instead of transport error")
			}
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("plain-HTTP lifetime cutoff took %s, expected ~220ms", elapsed)
		}
		waitForProxyIdle(t, proxy, 500*time.Millisecond)
	})

	t.Run("proxy_response_header_timeout", func(t *testing.T) {
		stallHeaders := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer stallHeaders.Close()
		u, _ := url.Parse(stallHeaders.URL)

		policy, err := outbound.ParseAllowlist([]string{u.Host})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy:                policy,
			DialTimeout:           2 * time.Second,
			ResponseHeaderTimeout: 100 * time.Millisecond,
			IdleTimeout:           3 * time.Second,
			MaxLifetime:           5 * time.Second,
			Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		settings := proxy.Settings()
		proxyParsed, _ := url.Parse(settings.URL)
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
			Timeout:   3 * time.Second,
		}
		start := time.Now()
		req, _ := http.NewRequest(http.MethodGet, stallHeaders.URL+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeader(settings))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("stallHeaders err=%v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusGatewayTimeout {
			t.Fatalf("stallHeaders status=%d want 504", resp.StatusCode)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("response header timeout took %s, expected ~100ms (well below MaxLifetime 5s)", elapsed)
		}
		waitForProxyIdle(t, proxy, 500*time.Millisecond)
	})

	t.Run("proxy_write_deadline", func(t *testing.T) {
		chunk := bytes.Repeat([]byte("a"), 32*1024)
		firehose := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			for {
				if r.Context().Err() != nil {
					return
				}
				if _, err := w.Write(chunk); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		defer firehose.Close()
		u, _ := url.Parse(firehose.URL)

		policy, err := outbound.ParseAllowlist([]string{u.Host})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy:                policy,
			DialTimeout:           2 * time.Second,
			ResponseHeaderTimeout: 2 * time.Second,
			IdleTimeout:           120 * time.Millisecond,
			MaxLifetime:           5 * time.Second,
			Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		settings := proxy.Settings()
		rawConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer rawConn.Close()
		if tc, ok := rawConn.(*net.TCPConn); ok {
			_ = tc.SetReadBuffer(4096)
		}
		_, err = fmt.Fprintf(
			rawConn,
			"GET %s/metrics HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
			firehose.URL,
			u.Host,
			basicProxyAuthHeader(settings),
		)
		if err != nil {
			t.Fatal(err)
		}
		// Read just a small prefix so headers start arriving, then stop reading
		// completely while keeping the socket open so proxy w.Write blocks.
		head := make([]byte, 32)
		_ = rawConn.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := io.ReadFull(rawConn, head); err != nil {
			t.Fatalf("read initial response bytes: %v", err)
		}

		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			g, pk, tk := proxy.slots.snapshot()
			if g == 0 && pk == 0 && tk == 0 && proxy.activeConnCount() == 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		g, pk, tk := proxy.slots.snapshot()
		t.Fatalf(
			"write deadline did not abort stalled client promptly: slots=(%d,%d,%d) activeConns=%d",
			g,
			pk,
			tk,
			proxy.activeConnCount(),
		)
	})
}

func TestEgressProxyPolicyBlockDoesNotLeakSlot(t *testing.T) {
	allowedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok_metric 1\n")
	}))
	defer allowedSrv.Close()
	allowedURL, _ := url.Parse(allowedSrv.URL)

	resolver := &switchingResolver{
		records: map[string][]netip.Addr{
			"rebind-blocked.example": {netip.MustParseAddr("127.0.0.1")},
		},
	}
	policy, err := outbound.ParseAllowlist([]string{allowedURL.Host})
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:               policy,
		Resolver:             resolver,
		MaxConcurrent:        1,
		MaxConcurrentPerProj: 1,
		MaxConcurrentPerTgt:  1,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	auth := basicProxyAuthHeader(settings)

	for i := 0; i < 5; i++ {
		for _, target := range []string{"http://127.0.0.1:9100/metrics", "http://rebind-blocked.example:9100/metrics"} {
			req, _ := http.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("Proxy-Authorization", auth)
			resp, doErr := client.Do(req)
			if doErr != nil {
				t.Fatalf("policy-blocked GET %s err=%v", target, doErr)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("policy-blocked GET %s iter=%d status=%d want 403 (slot leaked?)", target, i, resp.StatusCode)
			}
		}

		for _, authority := range []string{"127.0.0.1:9100", "rebind-blocked.example:9100"} {
			conn, dialErr := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
			if dialErr != nil {
				t.Fatal(dialErr)
			}
			_, _ = fmt.Fprintf(
				conn,
				"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
				authority,
				proxy.Addr(),
				auth,
			)
			resp, readErr := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
			conn.Close()
			if readErr != nil {
				t.Fatalf("policy-blocked CONNECT %s err=%v", authority, readErr)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf(
					"policy-blocked CONNECT %s iter=%d status=%d want 403 (slot leaked?)",
					authority,
					i,
					resp.StatusCode,
				)
			}
		}
	}

	if g, pk, tk := proxy.slots.snapshot(); g != 0 || pk != 0 || tk != 0 {
		t.Fatalf("slots leaked on policy-block path: global=%d projKeys=%d targetKeys=%d", g, pk, tk)
	}

	okReq, _ := http.NewRequest(http.MethodGet, allowedSrv.URL+"/metrics", nil)
	okReq.Header.Set("Proxy-Authorization", auth)
	okResp, err := client.Do(okReq)
	if err != nil {
		t.Fatalf("allowed GET after policy blocks err=%v", err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("allowed GET after policy blocks status=%d want 200", okResp.StatusCode)
	}
}

func TestEgressProxyConnectTunnelClosesWhenUpstreamClosesAndClientIgnoresFIN(t *testing.T) {
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamLn.Close()
	go func() {
		c, acceptErr := upstreamLn.Accept()
		if acceptErr != nil {
			return
		}
		_, _ = io.WriteString(c, "bye")
		_ = c.Close()
	}()

	policy, err := outbound.ParseAllowlist([]string{upstreamLn.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:      policy,
		IdleTimeout: 5 * time.Second,
		MaxLifetime: 10 * time.Second,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	clientConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()

	_, err = fmt.Fprintf(
		clientConn,
		"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		upstreamLn.Addr().String(),
		proxy.Addr(),
		basicProxyAuthHeader(settings),
	)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(clientConn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT err=%v resp=%v", err, resp)
	}
	// Read the 3-byte upstream payload without waiting for EOF, and
	// intentionally keep clientConn open so only the proxy's closeBoth() after
	// upstream EOF can promptly tear down the tunnel.
	got := make([]byte, 3)
	_ = clientConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatalf("read tunnel payload: %v", err)
	}
	if string(got) != "bye" {
		t.Fatalf("tunnel payload=%q want %q", string(got), "bye")
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		g, pk, tk := proxy.slots.snapshot()
		if proxy.activeConnCount() == 0 && g == 0 && pk == 0 && tk == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	g, pk, tk := proxy.slots.snapshot()
	t.Fatalf(
		"CONNECT tunnel did not close promptly after upstream ended: activeConns=%d slots=(%d,%d,%d)",
		proxy.activeConnCount(),
		g,
		pk,
		tk,
	)
}

func TestEgressProxyWarnLogThrottlesPerReasonIndependently(t *testing.T) {
	silentLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silentLn.Close()
	go func() {
		for {
			c, acceptErr := silentLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	policy, err := outbound.ParseAllowlist([]string{silentLn.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedTestWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	}))

	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:               policy,
		MaxConcurrent:        2,
		MaxConcurrentPerProj: 2,
		MaxConcurrentPerTgt:  1,
		IdleTimeout:          3 * time.Second,
		MaxLifetime:          6 * time.Second,
		WarnLogWindow:        10 * time.Second,
		Now:                  func() time.Time { return fixedNow },
		Logger:               logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}

	// 1. unauthorized (x2)
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9100/metrics", nil)
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		resp.Body.Close()
	}

	// 2. policy (x2)
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9100/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 1))
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		resp.Body.Close()
	}

	// 3. invalid_target (x2) — must emit a throttled warning log just like other reasons.
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:9100/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 1))
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		resp.Body.Close()
	}

	// Hold 1 slot for p1-t1 -> trigger capacity_target (x2)
	openTunnel := func(projectID, targetID int) net.Conn {
		c, dialErr := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		_, _ = fmt.Fprintf(
			c,
			"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
			silentLn.Addr().String(),
			proxy.Addr(),
			basicProxyAuthHeaderForOwner(settings, projectID, targetID),
		)
		resp, readErr := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
		if readErr != nil || resp.StatusCode != http.StatusOK {
			c.Close()
			t.Fatalf("openTunnel(%d,%d) err=%v resp=%v", projectID, targetID, readErr, resp)
		}
		resp.Body.Close()
		return c
	}

	c1 := openTunnel(1, 1)
	defer c1.Close()
	// 4. capacity_target (x2)
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9100/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 1))
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		resp.Body.Close()
	}

	// Fill global cap (2/2) using p2-t2 -> trigger capacity_global (x2)
	c2 := openTunnel(2, 2)
	defer c2.Close()
	// 5. capacity_global (x2)
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:9100/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 3, 3))
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		resp.Body.Close()
	}

	logMu.Lock()
	raw := strings.TrimSpace(logBuf.String())
	logMu.Unlock()
	lines := strings.Split(raw, "\n")
	if len(lines) != 5 {
		t.Fatalf(
			"expected exactly 5 independent per-reason warn logs in one window (1 per reason), got %d:\n%s",
			len(lines),
			raw,
		)
	}
	for _, wantSub := range []string{
		"rejected unauthorized request",
		"blocked outbound target",
		"rejected unsupported method",
		capacityTargetReason,
		capacityGlobalReason,
	} {
		if !strings.Contains(raw, wantSub) {
			t.Fatalf("missing warn log containing %q:\n%s", wantSub, raw)
		}
	}
}

type lockedTestWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedTestWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestEgressProxyDefaultLimitsAndDerivation(t *testing.T) {
	if defaultMaxScrapeTimeout != 10*time.Second {
		t.Fatalf("defaultMaxScrapeTimeout=%s want 10s", defaultMaxScrapeTimeout)
	}
	if defaultProxyDialTimeout != defaultMaxScrapeTimeout {
		t.Fatalf("defaultProxyDialTimeout=%s want %s", defaultProxyDialTimeout, defaultMaxScrapeTimeout)
	}
	if defaultProxyResponseHeaderTimeout != defaultMaxScrapeTimeout {
		t.Fatalf(
			"defaultProxyResponseHeaderTimeout=%s want %s",
			defaultProxyResponseHeaderTimeout,
			defaultMaxScrapeTimeout,
		)
	}
	if defaultProxyIdleTimeout != defaultMaxScrapeTimeout {
		t.Fatalf("defaultProxyIdleTimeout=%s want %s", defaultProxyIdleTimeout, defaultMaxScrapeTimeout)
	}
	if defaultProxyMaxLifetime != 2*defaultMaxScrapeTimeout || defaultProxyMaxLifetime <= defaultMaxScrapeTimeout {
		t.Fatalf(
			"defaultProxyMaxLifetime=%s want 2*defaultMaxScrapeTimeout (%s)",
			defaultProxyMaxLifetime,
			2*defaultMaxScrapeTimeout,
		)
	}
	if DefaultMaxTargetsPerProject != 100 {
		t.Fatalf("DefaultMaxTargetsPerProject=%d want 100", DefaultMaxTargetsPerProject)
	}
	if defaultProxyMaxConcurrent != 4*DefaultMaxTargetsPerProject {
		t.Fatalf("defaultProxyMaxConcurrent=%d want %d", defaultProxyMaxConcurrent, 4*DefaultMaxTargetsPerProject)
	}
	if defaultProxyMaxConcurrentPerProject != DefaultMaxTargetsPerProject ||
		defaultProxyMaxConcurrentPerProject >= defaultProxyMaxConcurrent {
		t.Fatalf(
			"defaultProxyMaxConcurrentPerProject=%d want %d (< %d)",
			defaultProxyMaxConcurrentPerProject,
			DefaultMaxTargetsPerProject,
			defaultProxyMaxConcurrent,
		)
	}
	if defaultProxyMaxConcurrentPerTarget != 2 ||
		defaultProxyMaxConcurrentPerTarget >= defaultProxyMaxConcurrentPerProject {
		t.Fatalf(
			"defaultProxyMaxConcurrentPerTarget=%d want 2 (< %d)",
			defaultProxyMaxConcurrentPerTarget,
			defaultProxyMaxConcurrentPerProject,
		)
	}
	if defaultProxyWarnLogWindow != defaultScrapeInterval {
		t.Fatalf("defaultProxyWarnLogWindow=%s want %s", defaultProxyWarnLogWindow, defaultScrapeInterval)
	}
	if defaultProxyMaxResponseHeaderBytes != http.DefaultMaxHeaderBytes {
		t.Fatalf(
			"defaultProxyMaxResponseHeaderBytes=%d want %d",
			defaultProxyMaxResponseHeaderBytes,
			http.DefaultMaxHeaderBytes,
		)
	}

	// Verify a default-configured live proxy applies those exact defaults.
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	if proxy.dialTimeout != defaultProxyDialTimeout ||
		proxy.responseHeaderTimeout != defaultProxyResponseHeaderTimeout ||
		proxy.idleTimeout != defaultProxyIdleTimeout ||
		proxy.maxLifetime != defaultProxyMaxLifetime ||
		proxy.slots.maxGlobal != defaultProxyMaxConcurrent ||
		proxy.slots.maxPerProject != defaultProxyMaxConcurrentPerProject ||
		proxy.slots.maxPerTarget != defaultProxyMaxConcurrentPerTarget {
		t.Fatalf(
			"live default proxy mismatch: dial=%s hdr=%s idle=%s life=%s caps=(%d,%d,%d)",
			proxy.dialTimeout,
			proxy.responseHeaderTimeout,
			proxy.idleTimeout,
			proxy.maxLifetime,
			proxy.slots.maxGlobal,
			proxy.slots.maxPerProject,
			proxy.slots.maxPerTarget,
		)
	}
}

func TestEgressProxyClearsPolicyReasonOnNonPolicyFailure(t *testing.T) {
	// Reserve and immediately close a loopback port so dialing it returns ECONNREFUSED (502).
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()

	resolver := &switchingResolver{
		records: map[string][]netip.Addr{
			"flapping-refuse.example": {netip.MustParseAddr("127.0.0.2")}, // NOT allowlisted -> policy block
		},
	}
	policy, err := outbound.ParseAllowlist([]string{fmt.Sprintf("127.0.0.1:%d", closedPort)})
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:   policy,
		Resolver: resolver,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
		Timeout:   2 * time.Second,
	}
	auth := basicProxyAuthHeaderForOwner(settings, 1, 42)
	targetURL := fmt.Sprintf("http://flapping-refuse.example:%d/metrics", closedPort)

	// 1. Policy block records the policy reason.
	req1, _ := http.NewRequest(http.MethodGet, targetURL, nil)
	req1.Header.Set("Proxy-Authorization", auth)
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusForbidden {
		t.Fatalf("policy-blocked status=%d want 403", resp1.StatusCode)
	}
	if got := proxy.LastTargetError(42, targetURL); got != outbound.ErrBlockedAddress.Error() {
		t.Fatalf("LastTargetError=%q want %q", got, outbound.ErrBlockedAddress.Error())
	}
	if got := proxy.LastBlockedReason(targetURL); got != outbound.ErrBlockedAddress.Error() {
		t.Fatalf("LastBlockedReason=%q want %q", got, outbound.ErrBlockedAddress.Error())
	}

	// 2. DNS is fixed to the allowlisted address, which now refuses connections (502).
	resolver.Set("flapping-refuse.example", netip.MustParseAddr("127.0.0.1"))
	req2, _ := http.NewRequest(http.MethodGet, targetURL, nil)
	req2.Header.Set("Proxy-Authorization", auth)
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("post-fix connection-refused status=%d want 502", resp2.StatusCode)
	}
	if got := proxy.LastTargetError(42, targetURL); got != "" {
		t.Fatalf("LastTargetError should clear on non-policy 502 failure, got %q", got)
	}
	if got := proxy.LastBlockedReason(targetURL); got != "" {
		t.Fatalf("LastBlockedReason should clear on non-policy 502 failure, got %q", got)
	}
}

type countingReadConn struct {
	net.Conn
	readBytes *atomic.Int64
}

func (c *countingReadConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.readBytes.Add(int64(n))
	}
	return n, err
}

func TestEgressProxyPlainHTTPBoundsUpstreamResponseHeaders(t *testing.T) {
	const offerBytes = 32 << 20 // 32 MiB offered by each hostile upstream shape
	const maxAllowedAllocDelta = 16 << 20
	const maxAllowedReadBytes = int64(defaultProxyMaxResponseHeaderBytes + proxyCopyBufferSize)

	shapes := []struct {
		name      string
		checkHeap bool
		serve     func(conn net.Conn)
	}{
		{
			name:      "many_headers",
			checkHeap: true,
			serve: func(conn net.Conn) {
				if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\n"); err != nil {
					return
				}
				pad := strings.Repeat("x", 100)
				written := 0
				for i := 0; written < offerBytes; i++ {
					line := fmt.Sprintf("X-Pad-%06d: %s\r\n", i, pad)
					n, err := io.WriteString(conn, line)
					written += n
					if err != nil {
						return
					}
				}
				_, _ = io.WriteString(conn, "Content-Length: 3\r\n\r\nok\n")
			},
		},
		{
			name: "endless_header_line",
			serve: func(conn net.Conn) {
				if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nX-Huge: "); err != nil {
					return
				}
				chunk := bytes.Repeat([]byte("a"), 8192)
				for written := 0; written < offerBytes; {
					n, err := conn.Write(chunk)
					written += n
					if err != nil {
						return
					}
				}
				_, _ = io.WriteString(conn, "\r\nContent-Length: 3\r\n\r\nok\n")
			},
		},
		{
			name: "endless_status_line",
			serve: func(conn net.Conn) {
				if _, err := io.WriteString(conn, "HTTP/1.1 200 "); err != nil {
					return
				}
				chunk := bytes.Repeat([]byte("A"), 8192)
				for written := 0; written < offerBytes; {
					n, err := conn.Write(chunk)
					written += n
					if err != nil {
						return
					}
				}
				_, _ = io.WriteString(conn, "\r\nContent-Length: 3\r\n\r\nok\n")
			},
		},
		{
			name: "early_hints_many_headers",
			serve: func(conn net.Conn) {
				// First 103 consumes 600 KiB (< 1 MiB); second 103 pushes the shared
				// budget well past the limit.
				pad := strings.Repeat("h", 100)
				writeInterim := func(targetBytes int) bool {
					if _, err := io.WriteString(conn, "HTTP/1.1 103 Early Hints\r\n"); err != nil {
						return false
					}
					written := 0
					for i := 0; written < targetBytes; i++ {
						line := fmt.Sprintf("Link: </r/%06d/%s>; rel=preload\r\n", i, pad)
						n, err := io.WriteString(conn, line)
						written += n
						if err != nil {
							return false
						}
					}
					if _, err := io.WriteString(conn, "\r\n"); err != nil {
						return false
					}
					return true
				}
				if !writeInterim(600 << 10) {
					return
				}
				if !writeInterim(offerBytes) {
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nok\n")
			},
		},
	}

	for _, tc := range shapes {
		t.Run(tc.name, func(t *testing.T) {
			upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer upstreamLn.Close()

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, acceptErr := upstreamLn.Accept()
				if acceptErr != nil {
					return
				}
				defer c.Close()
				_, _ = http.ReadRequest(bufio.NewReader(c))
				tc.serve(c)
			}()

			policy, err := outbound.ParseAllowlist([]string{upstreamLn.Addr().String()})
			if err != nil {
				t.Fatal(err)
			}
			var logBuf bytes.Buffer
			var logMu sync.Mutex
			logger := slog.New(slog.NewTextHandler(&lockedTestWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{
				Level: slog.LevelWarn,
			}))
			var blockedCount atomic.Int32
			proxy, err := StartEgressProxy(EgressProxyConfig{
				Policy:                policy,
				ResponseHeaderTimeout: 5 * time.Second,
				IdleTimeout:           5 * time.Second,
				MaxLifetime:           10 * time.Second,
				Logger:                logger,
				OnBlocked: func(reason EgressBlockReason) {
					if reason == EgressBlockInvalidTarget {
						blockedCount.Add(1)
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = proxy.Shutdown(context.Background()) }()

			var bytesRead atomic.Int64
			proxy.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, dialErr := proxy.dialer.DialContext(ctx, network, addr)
				if dialErr != nil {
					return nil, dialErr
				}
				return &countingReadConn{Conn: c, readBytes: &bytesRead}, nil
			}

			settings := proxy.Settings()
			proxyParsed, _ := url.Parse(settings.URL)
			client := &http.Client{
				Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
				Timeout:   8 * time.Second,
			}

			var memBefore, memAfter runtime.MemStats
			if tc.checkHeap {
				runtime.GC()
				runtime.ReadMemStats(&memBefore)
			}

			req, _ := http.NewRequest(http.MethodGet, "http://"+upstreamLn.Addr().String()+"/metrics", nil)
			req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 7))
			resp, err := client.Do(req)
			if tc.checkHeap {
				runtime.ReadMemStats(&memAfter)
				allocDelta := memAfter.TotalAlloc - memBefore.TotalAlloc
				t.Logf("%s TotalAlloc delta = %d bytes (%.2f MiB)", tc.name, allocDelta, float64(allocDelta)/(1<<20))
				if allocDelta > maxAllowedAllocDelta {
					t.Errorf(
						"heap allocation growth = %d bytes (%.2f MiB) exceeded bound %d bytes (offered %d bytes)",
						allocDelta,
						float64(allocDelta)/(1<<20),
						maxAllowedAllocDelta,
						offerBytes,
					)
				}
			}
			if err != nil {
				t.Fatalf("proxy request err=%v want 502 response", err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status=%d body=%q want 502", resp.StatusCode, string(body))
			}
			if read := bytesRead.Load(); read > maxAllowedReadBytes {
				t.Fatalf(
					"bytes read from upstream=%d exceeded limit+buffer (%d)",
					read,
					maxAllowedReadBytes,
				)
			}
			if got := blockedCount.Load(); got != 1 {
				t.Fatalf("OnBlocked(invalid_target) count=%d want 1", got)
			}
			logMu.Lock()
			logged := logBuf.String()
			logMu.Unlock()
			if !strings.Contains(logged, string(EgressBlockInvalidTarget)) {
				t.Fatalf("expected warn log with reason=%s, got:\n%s", EgressBlockInvalidTarget, logged)
			}

			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				g, pk, tk := proxy.slots.snapshot()
				if g == 0 && pk == 0 && tk == 0 && proxy.activeConnCount() == 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			g, pk, tk := proxy.slots.snapshot()
			if g != 0 || pk != 0 || tk != 0 || proxy.activeConnCount() != 0 {
				t.Fatalf(
					"leaked resources after header-limit rejection: slots=(%d,%d,%d) activeConns=%d",
					g,
					pk,
					tk,
					proxy.activeConnCount(),
				)
			}
			_ = upstreamLn.Close()
			wg.Wait()
		})
	}
}

func TestEgressProxyPlainHTTPAllowsLargeHeadUnderLimitAndLargeBody(t *testing.T) {
	// Build a deterministic body larger than 1 MiB to prove the header budget is
	// lifted before body forwarding without losing or double-counting buffered bytes.
	const bodySize = (2 << 20) + 137
	wantBody := make([]byte, bodySize)
	for i := range wantBody {
		wantBody[i] = byte('a' + (i % 26))
	}

	// Build a response head just under 1 MiB (including a 103 Early Hints interim
	// response so the shared interim+final budget is exercised near the edge).
	buildHead := func(extraHeaders string) string {
		var b strings.Builder
		b.WriteString("HTTP/1.1 103 Early Hints\r\n")
		b.WriteString("Link: </early>; rel=preload\r\n\r\n")
		b.WriteString("HTTP/1.1 200 OK\r\n")
		b.WriteString("Content-Type: text/plain\r\n")
		b.WriteString(extraHeaders)
		pad := strings.Repeat("v", 96)
		// Leave a tight margin (~200 B) below defaultProxyMaxResponseHeaderBytes so
		// the final bufio fill reads both the end of the headers and initial body
		// bytes before the limit is lifted.
		targetHeadBytes := defaultProxyMaxResponseHeaderBytes - 200
		for i := 0; b.Len() < targetHeadBytes; i++ {
			fmt.Fprintf(&b, "X-Metric-Meta-%06d: %s\r\n", i, pad)
		}
		b.WriteString("\r\n")
		if b.Len() >= defaultProxyMaxResponseHeaderBytes {
			t.Fatalf("test head size %d >= limit %d", b.Len(), defaultProxyMaxResponseHeaderBytes)
		}
		return b.String()
	}

	modes := []struct {
		name  string
		write func(conn net.Conn)
	}{
		{
			name: "content_length",
			write: func(conn net.Conn) {
				head := buildHead(fmt.Sprintf("Content-Length: %d\r\n", len(wantBody)))
				// Send head + leading body bytes in one write to force buffering across
				// the header/body boundary before the limit is lifted.
				first := make([]byte, 0, len(head)+4096)
				first = append(first, head...)
				first = append(first, wantBody[:4096]...)
				if _, err := conn.Write(first); err != nil {
					return
				}
				_, _ = conn.Write(wantBody[4096:])
			},
		},
		{
			name: "chunked",
			write: func(conn net.Conn) {
				head := buildHead("Transfer-Encoding: chunked\r\n")
				const chunkSize = 16384
				// Coalesce head + first chunk into one write so buffered body
				// bytes sit inside bufio.Reader when the header limit is lifted.
				first := make([]byte, 0, len(head)+chunkSize+32)
				first = append(first, head...)
				first = append(first, fmt.Sprintf("%x\r\n", chunkSize)...)
				first = append(first, wantBody[:chunkSize]...)
				first = append(first, "\r\n"...)
				if _, err := conn.Write(first); err != nil {
					return
				}
				for off := chunkSize; off < len(wantBody); off += chunkSize {
					end := off + chunkSize
					if end > len(wantBody) {
						end = len(wantBody)
					}
					if _, err := fmt.Fprintf(conn, "%x\r\n", end-off); err != nil {
						return
					}
					if _, err := conn.Write(wantBody[off:end]); err != nil {
						return
					}
					if _, err := io.WriteString(conn, "\r\n"); err != nil {
						return
					}
				}
				_, _ = io.WriteString(conn, "0\r\n\r\n")
			},
		},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer upstreamLn.Close()

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, acceptErr := upstreamLn.Accept()
				if acceptErr != nil {
					return
				}
				defer c.Close()
				_, _ = http.ReadRequest(bufio.NewReader(c))
				tc.write(c)
			}()

			policy, err := outbound.ParseAllowlist([]string{upstreamLn.Addr().String()})
			if err != nil {
				t.Fatal(err)
			}
			proxy, err := StartEgressProxy(EgressProxyConfig{
				Policy:                policy,
				ResponseHeaderTimeout: 5 * time.Second,
				IdleTimeout:           5 * time.Second,
				MaxLifetime:           10 * time.Second,
				Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = proxy.Shutdown(context.Background()) }()

			var bytesRead atomic.Int64
			proxy.dialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, dialErr := proxy.dialer.DialContext(ctx, network, addr)
				if dialErr != nil {
					return nil, dialErr
				}
				return &countingReadConn{Conn: c, readBytes: &bytesRead}, nil
			}

			settings := proxy.Settings()
			proxyParsed, _ := url.Parse(settings.URL)
			client := &http.Client{
				Transport: &http.Transport{
					Proxy:                  http.ProxyURL(proxyParsed),
					DisableKeepAlives:      true,
					MaxResponseHeaderBytes: 2 << 20,
				},
				Timeout: 8 * time.Second,
			}

			req, _ := http.NewRequest(http.MethodGet, "http://"+upstreamLn.Addr().String()+"/metrics", nil)
			req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 8))
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("proxy request err=%v", err)
			}
			gotBody, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				t.Fatalf("read body err=%v", readErr)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d want 200", resp.StatusCode)
			}
			if !bytes.Equal(gotBody, wantBody) {
				t.Fatalf("body mismatch: got %d bytes want %d bytes", len(gotBody), len(wantBody))
			}

			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				g, pk, tk := proxy.slots.snapshot()
				if g == 0 && pk == 0 && tk == 0 && proxy.activeConnCount() == 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			g, pk, tk := proxy.slots.snapshot()
			if g != 0 || pk != 0 || tk != 0 || proxy.activeConnCount() != 0 {
				t.Fatalf("leaked resources: slots=(%d,%d,%d) activeConns=%d", g, pk, tk, proxy.activeConnCount())
			}
			wg.Wait()
		})
	}
}

func TestEgressProxyPlainHTTPRejectsStatusBelow100WithoutPanic(t *testing.T) {
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamLn.Close()

	go func() {
		for {
			c, acceptErr := upstreamLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = http.ReadRequest(bufio.NewReader(conn))
				_, _ = io.WriteString(conn, "HTTP/1.1 099 Weird\r\nContent-Length: 0\r\n\r\n")
			}(c)
		}
	}()

	policy, err := outbound.ParseAllowlist([]string{upstreamLn.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	fixedNow := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&lockedTestWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	}))
	var invalidCount atomic.Int32
	proxy, err := StartEgressProxy(EgressProxyConfig{
		Policy:        policy,
		WarnLogWindow: 10 * time.Second,
		Now:           func() time.Time { return fixedNow },
		Logger:        logger,
		OnBlocked: func(reason EgressBlockReason) {
			if reason == EgressBlockInvalidTarget {
				invalidCount.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	settings := proxy.Settings()
	proxyParsed, _ := url.Parse(settings.URL)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
		Timeout:   3 * time.Second,
	}

	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://"+upstreamLn.Addr().String()+"/metrics", nil)
		req.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 9))
		resp, doErr := client.Do(req)
		if doErr != nil {
			t.Fatalf("iter %d request failed (likely panic/EOF): %v", i, doErr)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("iter %d status=%d body=%q want 502", i, resp.StatusCode, string(body))
		}
	}

	if got := invalidCount.Load(); got != 2 {
		t.Fatalf("OnBlocked(invalid_target) count=%d want 2", got)
	}
	logMu.Lock()
	logged := strings.TrimSpace(logBuf.String())
	logMu.Unlock()
	if strings.Contains(logged, "panic") {
		t.Fatalf("status < 100 must not panic, got logs:\n%s", logged)
	}
	lines := strings.Split(logged, "\n")
	if len(lines) != 1 {
		t.Fatalf("expected exactly 1 throttled warn log line, got %d:\n%s", len(lines), logged)
	}
	g, pk, tk := proxy.slots.snapshot()
	if g != 0 || pk != 0 || tk != 0 || proxy.activeConnCount() != 0 {
		t.Fatalf("leaked resources: slots=(%d,%d,%d) activeConns=%d", g, pk, tk, proxy.activeConnCount())
	}
}

type alternatingProxyResolver struct {
	answers [][]netip.Addr
	calls   atomic.Int32
}

func (r *alternatingProxyResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	idx := int(r.calls.Add(1) - 1)
	if idx >= len(r.answers) {
		idx = len(r.answers) - 1
	}
	return r.answers[idx], nil
}

func listenPairedLoopbackForProxy(t *testing.T) (allowedLn, canaryLn net.Listener, port int) {
	t.Helper()
	for attempt := 0; attempt < 32; attempt++ {
		ln1, err := net.Listen("tcp", "127.0.0.2:0")
		if err != nil {
			t.Fatalf("listen 127.0.0.2:0: %v", err)
		}
		p := ln1.Addr().(*net.TCPAddr).Port
		ln2, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err != nil {
			_ = ln1.Close()
			continue
		}
		return ln1, ln2, p
	}
	t.Fatal("failed to bind paired 127.0.0.2 and 127.0.0.1 listeners on the same port")
	return nil, nil, 0
}

func TestEgressProxyConnectTimeRebindingSingleLookupGETAndCONNECT(t *testing.T) {
	t.Run("plain_GET", func(t *testing.T) {
		allowedLn, canaryLn, port := listenPairedLoopbackForProxy(t)

		var allowedHits, canaryHits atomic.Int32
		allowedSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			allowedHits.Add(1)
			_, _ = io.WriteString(w, "allowed_get_metric 1\n")
		}))
		allowedSrv.Listener = allowedLn
		allowedSrv.Start()
		defer allowedSrv.Close()

		canarySrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			canaryHits.Add(1)
			_, _ = io.WriteString(w, "canary_secret 1\n")
		}))
		canarySrv.Listener = canaryLn
		canarySrv.Start()
		defer canarySrv.Close()

		policy, err := outbound.ParseAllowlist([]string{net.JoinHostPort("127.0.0.2", strconv.Itoa(port))})
		if err != nil {
			t.Fatal(err)
		}
		resolver := &alternatingProxyResolver{
			answers: [][]netip.Addr{
				{netip.MustParseAddr("127.0.0.2")},
				{netip.MustParseAddr("127.0.0.1")},
			},
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy:   policy,
			Resolver: resolver,
			Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		settings := proxy.Settings()
		proxyParsed, _ := url.Parse(settings.URL)
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed), DisableKeepAlives: true},
			Timeout:   3 * time.Second,
		}
		targetURL := fmt.Sprintf("http://rebind.example:%d/metrics", port)

		req1, _ := http.NewRequest(http.MethodGet, targetURL, nil)
		req1.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 10))
		resp1, err := client.Do(req1)
		if err != nil {
			t.Fatalf("first GET failed: %v", err)
		}
		body1, _ := io.ReadAll(resp1.Body)
		resp1.Body.Close()
		if resp1.StatusCode != http.StatusOK || string(body1) != "allowed_get_metric 1\n" {
			t.Fatalf("first GET status=%d body=%q want 200 allowed_get_metric", resp1.StatusCode, string(body1))
		}
		if calls := resolver.calls.Load(); calls != 1 {
			t.Fatalf("GET lookup count=%d want 1", calls)
		}
		if hits := allowedHits.Load(); hits != 1 {
			t.Fatalf("GET allowedHits=%d want 1", hits)
		}
		if hits := canaryHits.Load(); hits != 0 {
			t.Fatalf("GET canaryHits=%d want 0", hits)
		}

		// Second GET now sees the rebound blocked IP and must return 403 without touching canary.
		req2, _ := http.NewRequest(http.MethodGet, targetURL, nil)
		req2.Header.Set("Proxy-Authorization", basicProxyAuthHeaderForOwner(settings, 1, 10))
		resp2, err := client.Do(req2)
		if err != nil {
			t.Fatalf("second GET failed: %v", err)
		}
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusForbidden {
			t.Fatalf("second GET status=%d want 403", resp2.StatusCode)
		}
		if calls := resolver.calls.Load(); calls != 2 {
			t.Fatalf("second GET lookup count=%d want 2", calls)
		}
		if hits := canaryHits.Load(); hits != 0 {
			t.Fatalf("GET canaryHits after rebind=%d want 0", hits)
		}
	})

	t.Run("CONNECT", func(t *testing.T) {
		allowedLn, canaryLn, port := listenPairedLoopbackForProxy(t)

		var allowedHits, canaryHits atomic.Int32
		allowedSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			allowedHits.Add(1)
			_, _ = io.WriteString(w, "allowed_connect_metric 1\n")
		}))
		allowedSrv.Listener = allowedLn
		allowedSrv.StartTLS()
		defer allowedSrv.Close()

		canarySrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			canaryHits.Add(1)
			_, _ = io.WriteString(w, "canary_tls_secret 1\n")
		}))
		canarySrv.Listener = canaryLn
		canarySrv.StartTLS()
		defer canarySrv.Close()

		policy, err := outbound.ParseAllowlist([]string{net.JoinHostPort("127.0.0.2", strconv.Itoa(port))})
		if err != nil {
			t.Fatal(err)
		}
		resolver := &alternatingProxyResolver{
			answers: [][]netip.Addr{
				{netip.MustParseAddr("127.0.0.2")},
				{netip.MustParseAddr("127.0.0.1")},
			},
		}
		proxy, err := StartEgressProxy(EgressProxyConfig{
			Policy:   policy,
			Resolver: resolver,
			Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Shutdown(context.Background()) }()

		settings := proxy.Settings()
		proxyParsed, _ := url.Parse(settings.URL)
		auth := basicProxyAuthHeaderForOwner(settings, 1, 11)
		client := &http.Client{
			Transport: &http.Transport{
				Proxy:              http.ProxyURL(proxyParsed),
				ProxyConnectHeader: http.Header{"Proxy-Authorization": []string{auth}},
				TLSClientConfig:    &tls.Config{InsecureSkipVerify: true},
				DisableKeepAlives:  true,
			},
			Timeout: 3 * time.Second,
		}
		targetURL := fmt.Sprintf("https://rebind.example:%d/metrics", port)

		req1, _ := http.NewRequest(http.MethodGet, targetURL, nil)
		resp1, err := client.Do(req1)
		if err != nil {
			t.Fatalf("first CONNECT HTTPS GET failed: %v", err)
		}
		body1, _ := io.ReadAll(resp1.Body)
		resp1.Body.Close()
		if resp1.StatusCode != http.StatusOK || string(body1) != "allowed_connect_metric 1\n" {
			t.Fatalf(
				"first CONNECT status=%d body=%q want 200 allowed_connect_metric",
				resp1.StatusCode,
				string(body1),
			)
		}
		if calls := resolver.calls.Load(); calls != 1 {
			t.Fatalf("CONNECT lookup count=%d want 1", calls)
		}
		if hits := allowedHits.Load(); hits != 1 {
			t.Fatalf("CONNECT allowedHits=%d want 1", hits)
		}
		if hits := canaryHits.Load(); hits != 0 {
			t.Fatalf("CONNECT canaryHits=%d want 0", hits)
		}

		// Second CONNECT now sees the rebound blocked IP and must return 403 without touching canary.
		rawConn, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer rawConn.Close()
		_, err = fmt.Fprintf(
			rawConn,
			"CONNECT rebind.example:%d HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
			port,
			proxy.Addr(),
			auth,
		)
		if err != nil {
			t.Fatal(err)
		}
		resp2, err := http.ReadResponse(bufio.NewReader(rawConn), &http.Request{Method: http.MethodConnect})
		if err != nil {
			t.Fatalf("second CONNECT read response failed: %v", err)
		}
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusForbidden {
			t.Fatalf("second CONNECT status=%d want 403", resp2.StatusCode)
		}
		if calls := resolver.calls.Load(); calls != 2 {
			t.Fatalf("second CONNECT lookup count=%d want 2", calls)
		}
		if hits := canaryHits.Load(); hits != 0 {
			t.Fatalf("CONNECT canaryHits after rebind=%d want 0", hits)
		}
	})
}
