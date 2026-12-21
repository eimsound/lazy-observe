package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	alertpkg "github.com/eimsound/lazy-observe/internal/alert"
	"github.com/eimsound/lazy-observe/internal/management"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"github.com/eimsound/lazy-observe/internal/scrape"
	storagepkg "github.com/eimsound/lazy-observe/internal/storage"
)

var testScrapeProxySettings = scrape.ProxySettings{
	URL:      "http://127.0.0.1:43210",
	Password: "gateway-test-proxy-secret",
}

func TestScrapeTargetViewerForbidden(t *testing.T) {
	store := testStore(t)
	proj, err := store.CreateProject(context.Background(), "Default", "default")
	if err != nil {
		t.Fatal(err)
	}
	viewer := projectSessionCookie(t, store, proj.ID, "scrape-viewer", "password", meta.ProjectRoleViewer)
	service := scrape.NewService(scrape.Config{
		Store:         store,
		ConfigPath:    filepath.Join(t.TempDir(), "scrape.yml"),
		ProxySettings: testScrapeProxySettings,
	})
	app := newMetadataTestGateway(store, Config{Tokens: store, Store: store, Scrapes: service}).App()
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/scrape-targets",
		bytes.NewBufferString(`{"name":"node","url":"http://host:9100/metrics"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(viewer)
	resp, err := app.Test(req)
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status=%d err=%v", resp.StatusCode, err)
	}
}

func TestHostsUseProjectFilter(t *testing.T) {
	store := testStore(t)
	defaultProj, err := store.CreateProject(context.Background(), "Default", "default")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := store.CreateProject(context.Background(), "Project Two", "p2")
	if err != nil {
		t.Fatal(err)
	}
	cookie := projectSessionCookie(t, store, defaultProj.ID, "infra-reader", "password", meta.ProjectRoleViewer)
	grantProjectMembership(t, store, p2.ID, "infra-reader", meta.ProjectRoleViewer)
	queries := make(chan url.Values, 16)
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		queries <- q
		expr := q.Get("query")
		result := `[]`
		switch {
		case strings.Contains(expr, "group by(instance)"):
			result = `[{"metric":{"instance":"node:9100"},"value":[1,"1"]}]`
		case strings.Contains(expr, "node_uname_info"):
			result = `[{"metric":{"instance":"node:9100","nodename":"node-a"},"value":[1,"1"]}]`
		case strings.Contains(expr, "up{"):
			result = `[{"metric":{"instance":"node:9100"},"value":[1,"1"]}]`
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":%s}}`, result)
	}))
	defer metrics.Close()
	app := newMetadataTestGateway(store, Config{Tokens: store, Store: store, Metrics: metrics.URL}).App()

	req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.Header.Set("X-LO-Project", "p2")
	req.AddCookie(cookie)
	resp, err := app.Test(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("hosts status=%d err=%v", resp.StatusCode, err)
	}
	var hosts []map[string]any
	if json.NewDecoder(resp.Body).Decode(&hosts) != nil || len(hosts) != 1 || hosts[0]["hostname"] != "node-a" ||
		hosts[0]["up"] != true {
		t.Fatalf("hosts=%#v", hosts)
	}
	for _, key := range []string{"cpu_cores", "load1", "mem_used_percent", "disk_used_percent_max"} {
		value, exists := hosts[0][key]
		if !exists || value != nil {
			t.Fatalf("host field %q must be an explicit null: %#v", key, hosts[0])
		}
	}
	for _, legacy := range []string{"status", "load_1", "memory_usage_percent", "disk_usage_peak_percent"} {
		if _, exists := hosts[0][legacy]; exists {
			t.Fatalf("legacy host field %q leaked into DTO: %#v", legacy, hosts[0])
		}
	}
	for i := 0; i < 6; i++ {
		if got := (<-queries).Get("extra_filters[]"); got != `{project_id="p2"}` {
			t.Fatalf("host query %d filter=%q", i, got)
		}
	}
}

func TestHostsFiltersNaNInfGuardsZeroDivisionAndExcludesNonHostExporters(t *testing.T) {
	store := testStore(t)
	proj, err := store.CreateProject(context.Background(), "Default", "default")
	if err != nil {
		t.Fatal(err)
	}
	cookie := projectSessionCookie(t, store, proj.ID, "infra-nan", "password", meta.ProjectRoleViewer)
	var sawMemZeroGuard, sawDiskZeroGuard atomic.Bool
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expr := r.URL.Query().Get("query")
		if strings.Contains(expr, "node_memory_MemTotal_bytes") && strings.Contains(expr, "> 0") {
			sawMemZeroGuard.Store(true)
		}
		if strings.Contains(expr, "node_filesystem_size_bytes") && strings.Contains(expr, "> 0") {
			sawDiskZeroGuard.Store(true)
		}
		result := `[]`
		switch {
		case strings.Contains(expr, "node_uname_info"):
			result = `[{"metric":{"instance":"node:9100","nodename":"node-a"},"value":[1,"1"]}]`
		case strings.Contains(expr, "up{"):
			result = `[{"metric":{"instance":"node:9100"},"value":[1,"1"]},{"metric":{"instance":"redis:9121"},"value":[1,"1"]}]`
		case strings.Contains(expr, "node_load1"):
			result = `[{"metric":{"instance":"node:9100"},"value":[1,"NaN"]}]`
		case strings.Contains(expr, "node_memory_MemTotal_bytes"):
			result = `[{"metric":{"instance":"node:9100"},"value":[1,"+Inf"]}]`
		case strings.Contains(expr, "node_filesystem_size_bytes"):
			result = `[{"metric":{"instance":"node:9100"},"value":[1,"-Inf"]}]`
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":%s}}`, result)
	}))
	defer metrics.Close()
	app := newMetadataTestGateway(store, Config{Tokens: store, Store: store, Metrics: metrics.URL}).App()

	req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	req.AddCookie(cookie)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("hosts status=%d want=200 (NaN/Inf must not cause 500)", resp.StatusCode)
	}
	var hosts []hostDTO
	if err := json.NewDecoder(resp.Body).Decode(&hosts); err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 || hosts[0].Instance != "node:9100" {
		t.Fatalf("expected only node exporter host, got %#v", hosts)
	}
	if hosts[0].Load1 != nil || hosts[0].MemoryUsedPercent != nil || hosts[0].DiskUsedPercentMax != nil {
		t.Fatalf("NaN/Inf values must be dropped as nil, got %#v", hosts[0])
	}
	if !sawMemZeroGuard.Load() || !sawDiskZeroGuard.Load() {
		t.Fatalf("missing > 0 zero-division guard: mem=%v disk=%v", sawMemZeroGuard.Load(), sawDiskZeroGuard.Load())
	}
}

func TestHostsAndScrapeTargetsRequireValidSessionProject(t *testing.T) {
	store := testStore(t)
	if _, err := store.CreateProject(context.Background(), "Default", "default"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "infra-admin", "password", "admin")
	service := scrape.NewService(scrape.Config{
		Store:         store,
		ConfigPath:    filepath.Join(t.TempDir(), "scrape.yml"),
		ProxySettings: testScrapeProxySettings,
	})
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer metrics.Close()
	app := newMetadataTestGateway(store, Config{
		Tokens: store, Store: store, Scrapes: service, Metrics: metrics.URL,
	}).App()

	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/api/hosts"},
		{http.MethodGet, "/api/scrape-targets"},
		{http.MethodGet, "/api/scrape-targets/1"},
		{http.MethodGet, "/api/scrape-targets/1/health"},
		{http.MethodDelete, "/api/scrape-targets/1"},
	} {
		req := httptest.NewRequest(endpoint.method, endpoint.path, nil)
		req.Header.Set("X-LO-Project", "nonexistent-project")
		req.AddCookie(admin)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("%s %s with unknown X-LO-Project returned 200; want rejected", endpoint.method, endpoint.path)
		}
	}
}

func TestDeleteProjectSyncsScrapeTargets(t *testing.T) {
	store := testStore(t)
	if _, err := store.CreateProject(context.Background(), "Default", "default"); err != nil {
		t.Fatal(err)
	}
	p2, err := store.CreateProject(context.Background(), "Temp", "temp-proj")
	if err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "del-admin", "password", "admin")
	var reloads atomic.Int32
	cfgPath := filepath.Join(t.TempDir(), "scrape.yml")
	service := scrape.NewService(scrape.Config{
		Store:         store,
		ConfigPath:    cfgPath,
		ProxySettings: testScrapeProxySettings,
		Reload: func() error {
			reloads.Add(1)
			return nil
		},
	})
	if _, err := service.Create(context.Background(), "temp-proj", scrape.Input{
		Name: "temp-exporter", URL: "http://exporter.example.com:9100/metrics", Interval: "15s",
	}); err != nil {
		t.Fatal(err)
	}
	beforeReloads := reloads.Load()
	app := newMetadataTestGateway(store, Config{
		Tokens:     store,
		Store:      store,
		Management: management.New(store),
		Scrapes:    service,
	}).App()

	req := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/projects/%d", p2.ID), nil)
	req.AddCookie(admin)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete project status=%d want=204", resp.StatusCode)
	}
	if reloads.Load() <= beforeReloads {
		t.Fatalf("expected vmagent reload after deleting project: before=%d after=%d", beforeReloads, reloads.Load())
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "temp-proj") {
		t.Fatalf("deleted project target still present in scrape.yml:\n%s", data)
	}
}

func TestScrapeTargetHealthUsesTimestampAndLatestSeries(t *testing.T) {
	store := testStore(t)
	if _, err := store.CreateProject(context.Background(), "Default", "default"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "health-admin", "password", "admin")
	service := scrape.NewService(scrape.Config{
		Store:         store,
		ConfigPath:    filepath.Join(t.TempDir(), "scrape.yml"),
		ProxySettings: testScrapeProxySettings,
	})
	created, err := service.Create(context.Background(), "default", scrape.Input{
		Name: "multi", URL: "http://exporter.example.com:9100/metrics", Interval: "15s",
	})
	if err != nil {
		t.Fatal(err)
	}
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expr := r.URL.Query().Get("query")
		if strings.HasPrefix(expr, "timestamp(") {
			// Two series: old instance (down at t=1700000100), newer active instance (up at t=1700000500).
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[`+
				`{"metric":{"instance":"old:9100"},"value":[1700000999,"1700000100"]},`+
				`{"metric":{"instance":"new:9100"},"value":[1700000999,"1700000500"]}]}}`)
			return
		}
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[`+
			`{"metric":{"instance":"old:9100"},"value":[1700000999,"0"]},`+
			`{"metric":{"instance":"new:9100"},"value":[1700000999,"1"]}]}}`)
	}))
	defer metrics.Close()
	app := newMetadataTestGateway(store, Config{
		Tokens: store, Store: store, Scrapes: service, Metrics: metrics.URL,
	}).App()

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/scrape-targets/%d/health", created.ID), nil)
	req.AddCookie(admin)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Status       string `json:"status"`
		LastScrapeAt string `json:"last_scrape_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "up" || body.LastScrapeAt != "2023-11-14T22:21:40Z" {
		t.Fatalf(
			"health=%+v want status=up last_scrape_at=2023-11-14T22:21:40Z (from timestamp() of latest series)",
			body,
		)
	}
}

func TestHostsAndScrapeHealthIsolationAndSanitizedErrors(t *testing.T) {
	store := testStore(t)
	if _, err := store.CreateProject(context.Background(), "Alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "dual-admin", "password", "admin")
	service := scrape.NewService(scrape.Config{
		Store:         store,
		ConfigPath:    filepath.Join(t.TempDir(), "scrape.yml"),
		ProxySettings: testScrapeProxySettings,
	})
	created, err := service.Create(context.Background(), "alpha", scrape.Input{
		Name: "node-a", URL: "http://exporter.example.com:9100/metrics", Interval: "15s",
	})
	if err != nil {
		t.Fatal(err)
	}

	var seenQueries atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQueries.Add(1)
		q := r.URL.Query()
		expr := q.Get("query")
		if got := q.Get("extra_filters[]"); got != `{project_id="alpha"}` {
			t.Errorf("extra_filters[]=%q want {project_id=\"alpha\"}", got)
		}
		result := `[]`
		switch {
		case strings.HasPrefix(expr, "timestamp("):
			result = `[{"metric":{"instance":"node-a:9100"},"value":[1700000999,"1700000500"]}]`
		case strings.Contains(expr, "node_uname_info"):
			result = `[{"metric":{"instance":"node-a:9100","nodename":"prod-node-1"},"value":[1700000500,"1"]}]`
		case strings.Contains(expr, "node_cpu_seconds_total"):
			result = `[{"metric":{"instance":"node-a:9100"},"value":[1700000500,"8"]}]`
		case strings.Contains(expr, "node_load1"):
			result = `[{"metric":{"instance":"node-a:9100"},"value":[1700000500,"1.5"]}]`
		case strings.Contains(expr, "node_memory_MemTotal_bytes"):
			result = `[{"metric":{"instance":"node-a:9100"},"value":[1700000500,"62.5"]}]`
		case strings.Contains(expr, "node_filesystem_size_bytes"):
			result = `[{"metric":{"instance":"node-a:9100"},"value":[1700000500,"40"]}]`
		case strings.Contains(expr, "up{"):
			result = `[{"metric":{"instance":"node-a:9100"},"value":[1700000500,"1"]}]`
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":%s}}`, result)
	}))
	defer upstream.Close()

	backend, err := storagepkg.New(
		upstream.URL,
		upstream.URL,
		upstream.URL,
		upstream.URL,
		upstream.Client(),
	)
	if err != nil {
		t.Fatal(err)
	}
	app := newMetadataTestGateway(store, Config{
		Tokens:  store,
		Store:   store,
		Scrapes: service,
		Storage: backend,
		Client:  upstream.Client(),
	}).App()

	hostsReq := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
	hostsReq.Header.Set("X-LO-Project", "alpha")
	hostsReq.AddCookie(admin)
	hostsResp, err := app.Test(hostsReq)
	if err != nil || hostsResp.StatusCode != http.StatusOK {
		t.Fatalf("hosts status=%d err=%v", hostsResp.StatusCode, err)
	}
	var hosts []hostDTO
	if err := json.NewDecoder(hostsResp.Body).Decode(&hosts); err != nil {
		t.Fatal(err)
	}
	hostsResp.Body.Close()
	if len(hosts) != 1 || hosts[0].Hostname != "prod-node-1" ||
		hosts[0].Up == nil || !*hosts[0].Up ||
		hosts[0].CPUCores == nil || *hosts[0].CPUCores != 8 ||
		hosts[0].Load1 == nil || *hosts[0].Load1 != 1.5 ||
		hosts[0].MemoryUsedPercent == nil || *hosts[0].MemoryUsedPercent != 62.5 ||
		hosts[0].DiskUsedPercentMax == nil || *hosts[0].DiskUsedPercentMax != 40 {
		t.Fatalf("hosts=%+v", hosts)
	}

	healthReq := httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/scrape-targets/%d/health", created.ID),
		nil,
	)
	healthReq.Header.Set("X-LO-Project", "alpha")
	healthReq.AddCookie(admin)
	healthResp, err := app.Test(healthReq)
	if err != nil || healthResp.StatusCode != http.StatusOK {
		t.Fatalf("health status=%d err=%v", healthResp.StatusCode, err)
	}
	var health struct {
		Status       string `json:"status"`
		LastScrapeAt string `json:"last_scrape_at"`
	}
	if err := json.NewDecoder(healthResp.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	healthResp.Body.Close()
	if health.Status != "up" || health.LastScrapeAt != "2023-11-14T22:21:40Z" {
		t.Fatalf("health=%+v", health)
	}
	if seenQueries.Load() != 8 {
		t.Fatalf("expected 6 hosts + 2 health queries, got %d", seenQueries.Load())
	}

	// Upstream failure must return 502 without leaking internal host/port/URL.
	t.Run("sanitizes upstream address on error", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		store := testStore(t)
		if _, err := store.CreateProject(context.Background(), "Default", "default"); err != nil {
			t.Fatal(err)
		}
		admin := sessionCookie(t, store, "err-admin", "password", "admin")
		app := newMetadataTestGateway(store, Config{
			Tokens:  store,
			Store:   store,
			Metrics: "http://" + closedAddr,
		}).App()

		req := httptest.NewRequest(http.MethodGet, "/api/hosts", nil)
		req.AddCookie(admin)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status=%d want=502 body=%s", resp.StatusCode, raw)
		}
		for _, forbidden := range []string{closedAddr, "127.0.0.1", "http://", "connection refused"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("hosts error leaked %q: %s", forbidden, raw)
			}
		}
	})
}

func TestProjectScopedAlertAndMetricsRoutesRequireResolvedProject(t *testing.T) {
	store := testStore(t)
	if _, err := store.CreateProject(context.Background(), "Default", "default"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "ctx-admin", "password", "admin")
	alerts := alertpkg.NewService(alertpkg.Config{Store: store})
	t.Cleanup(alerts.Close)
	app := newMetadataTestGateway(store, Config{
		Tokens: store,
		Store:  store,
		Alerts: alerts,
	}).App()

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/alert-rules"},
		{http.MethodPost, "/api/alert-rules"},
		{http.MethodGet, "/api/silences"},
		{http.MethodPost, "/api/silences"},
		{http.MethodGet, "/api/inhibition-rules"},
		{http.MethodPost, "/api/inhibition-rules"},
		{http.MethodGet, "/api/alerts"},
		{http.MethodGet, "/api/v1/alerts"},
		{http.MethodGet, "/api/v1/hosts"},
		{http.MethodGet, "/api/v1/performance/endpoints"},
		{http.MethodGet, "/api/v1/performance/vitals"},
	}
	for _, rt := range routes {
		req := httptest.NewRequest(rt.method, rt.path, nil)
		req.Header.Set("X-LO-Project", "nonexistent-project")
		req.AddCookie(admin)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%s %s: %v", rt.method, rt.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "project_not_found") {
			t.Fatalf("%s %s unknown project status=%d body=%s want 404 project_not_found",
				rt.method, rt.path, resp.StatusCode, body)
		}
	}
}

type staticScrapeResolver map[string][]netip.Addr

func (r staticScrapeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if addrs, ok := r[host]; ok {
		return addrs, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func TestScrapeTargetHealthReportsEgressPolicyBlockReason(t *testing.T) {
	store := testStore(t)
	if _, err := store.CreateProject(context.Background(), "Default", "default"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "health-block-admin", "password", "admin")

	proxy, err := scrape.StartEgressProxy(scrape.EgressProxyConfig{
		Resolver: staticScrapeResolver{"rebound.example": {netip.MustParseAddr("169.254.169.254")}},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	service := scrape.NewService(scrape.Config{
		Store:      store,
		ConfigPath: filepath.Join(t.TempDir(), "scrape.yml"),
		Proxy:      proxy,
	})
	created, err := service.Create(context.Background(), "default", scrape.Input{
		Name:     "rebound",
		URL:      "http://rebound.example:9100/metrics",
		Interval: "15s",
	})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}

	// Trigger a blocked scrape through the egress proxy so it records the coarse policy reason.
	settings := proxy.Settings()
	proxyURL, _ := url.Parse(settings.URL)
	proxyClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	req, _ := http.NewRequest(http.MethodGet, "http://rebound.example:9100/metrics", nil)
	req.Header.Set(
		"Proxy-Authorization",
		"Basic "+base64.StdEncoding.EncodeToString(
			[]byte(scrape.FormatProxyUsername(created.Project.ID, created.ID)+":"+settings.Password),
		),
	)
	proxyResp, err := proxyClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	proxyResp.Body.Close()
	if proxyResp.StatusCode != http.StatusForbidden {
		t.Fatalf("proxy status=%d want 403", proxyResp.StatusCode)
	}

	var upValue atomic.Value
	upValue.Store("0")
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Query().Get("query"), "timestamp(") {
			fmt.Fprint(
				w,
				`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"instance":"rebound.example:9100"},"value":[1700000100,"1700000100"]}]}}`,
			)
			return
		}
		fmt.Fprintf(
			w,
			`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"instance":"rebound.example:9100"},"value":[1700000100,%q]}]}}`,
			upValue.Load().(string),
		)
	}))
	defer metrics.Close()

	app := newMetadataTestGateway(store, Config{
		Tokens:  store,
		Store:   store,
		Scrapes: service,
		Metrics: metrics.URL,
	}).App()

	getHealth := func() map[string]any {
		t.Helper()
		hReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/scrape-targets/%d/health", created.ID), nil)
		hReq.AddCookie(admin)
		hResp, hErr := app.Test(hReq)
		if hErr != nil || hResp.StatusCode != http.StatusOK {
			t.Fatalf("health status=%d err=%v", hResp.StatusCode, hErr)
		}
		defer hResp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(hResp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	downHealth := getHealth()
	if downHealth["status"] != "down" || downHealth["last_error"] != outbound.ErrBlockedAddress.Error() {
		t.Fatalf("down health=%#v want status=down last_error=%q", downHealth, outbound.ErrBlockedAddress.Error())
	}

	// Once up=1, last_error is omitted from the health response.
	upValue.Store("1")
	upHealth := getHealth()
	if upHealth["status"] != "up" {
		t.Fatalf("up health=%#v want status=up", upHealth)
	}
	if _, exists := upHealth["last_error"]; exists {
		t.Fatalf("healthy target must not report last_error: %#v", upHealth)
	}

	// If the scrape egress proxy stops serving and the target goes down, health
	// surfaces a sanitized reason so operators know why scrapes are failing closed.
	if err := proxy.Shutdown(context.Background()); err != nil {
		t.Fatalf("proxy.Shutdown: %v", err)
	}
	upValue.Store("0")
	proxyDownHealth := getHealth()
	if proxyDownHealth["status"] != "down" || proxyDownHealth["last_error"] != "scrape egress proxy is not serving" {
		t.Fatalf(
			"proxy-down health=%#v want status=down last_error=%q",
			proxyDownHealth,
			"scrape egress proxy is not serving",
		)
	}
}

func TestScrapeTargetHealthSurfacesCapacityRefusalReason(t *testing.T) {
	store := testStore(t)
	if _, err := store.CreateProject(context.Background(), "Default", "default"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "health-cap-admin", "password", "admin")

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
	proxy, err := scrape.StartEgressProxy(scrape.EgressProxyConfig{
		Policy:               policy,
		MaxConcurrent:        10,
		MaxConcurrentPerProj: 4,
		MaxConcurrentPerTgt:  1,
		IdleTimeout:          2 * time.Second,
		MaxLifetime:          4 * time.Second,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Shutdown(context.Background()) }()

	service := scrape.NewService(scrape.Config{
		Store:          store,
		ConfigPath:     filepath.Join(t.TempDir(), "scrape.yml"),
		OutboundPolicy: policy,
		Proxy:          proxy,
	})
	created, err := service.Create(context.Background(), "default", scrape.Input{
		Name:     "cap-target",
		URL:      "https://" + silentLn.Addr().String() + "/metrics",
		Interval: "15s",
	})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}

	settings := proxy.Settings()
	auth := "Basic " + base64.StdEncoding.EncodeToString(
		[]byte(scrape.FormatProxyUsername(created.Project.ID, created.ID)+":"+settings.Password),
	)

	// Hold the single per-target slot open, then trigger a 503 capacity refusal.
	c1, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	_, _ = fmt.Fprintf(
		c1,
		"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		silentLn.Addr().String(),
		proxy.Addr(),
		auth,
	)
	r1, err := http.ReadResponse(bufio.NewReader(c1), &http.Request{Method: http.MethodConnect})
	if err != nil || r1.StatusCode != http.StatusOK {
		t.Fatalf("slot 1 CONNECT err=%v resp=%v", err, r1)
	}
	r1.Body.Close()

	c2, err := net.DialTimeout("tcp", proxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(
		c2,
		"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		silentLn.Addr().String(),
		proxy.Addr(),
		auth,
	)
	r2, err := http.ReadResponse(bufio.NewReader(c2), &http.Request{Method: http.MethodConnect})
	c2.Close()
	if err != nil || r2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("slot 2 CONNECT err=%v resp=%v want 503", err, r2)
	}
	r2.Body.Close()

	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Query().Get("query"), "timestamp(") {
			fmt.Fprint(
				w,
				`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"instance":"cap"},"value":[1700000100,"1700000100"]}]}}`,
			)
			return
		}
		fmt.Fprint(
			w,
			`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"instance":"cap"},"value":[1700000100,"0"]}]}}`,
		)
	}))
	defer metrics.Close()

	app := newMetadataTestGateway(store, Config{
		Tokens:  store,
		Store:   store,
		Scrapes: service,
		Metrics: metrics.URL,
	}).App()

	hReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/scrape-targets/%d/health", created.ID), nil)
	hReq.AddCookie(admin)
	hResp, err := app.Test(hReq)
	if err != nil || hResp.StatusCode != http.StatusOK {
		t.Fatalf("health status=%d err=%v", hResp.StatusCode, err)
	}
	defer hResp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(hResp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out["status"] != "down" || out["last_error"] != "scrape egress proxy per-target concurrency limit reached" {
		t.Fatalf("capacity health=%#v want per-target concurrency limit reason", out)
	}
}

func TestScrapeTargetHTTPRejectsEnvTemplatePlaceholders(t *testing.T) {
	store := testStore(t)
	proj, err := store.CreateProject(context.Background(), "Default", "default")
	if err != nil {
		t.Fatal(err)
	}
	member := projectSessionCookie(t, store, proj.ID, "scrape-env-guard", "password", meta.ProjectRoleMember)
	service := scrape.NewService(scrape.Config{
		Store:         store,
		ConfigPath:    filepath.Join(t.TempDir(), "scrape.yml"),
		ProxySettings: testScrapeProxySettings,
	})
	app := newMetadataTestGateway(store, Config{Tokens: store, Store: store, Scrapes: service}).App()

	send := func(method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(member)
		resp, reqErr := app.Test(req)
		if reqErr != nil {
			t.Fatalf("%s %s: %v", method, path, reqErr)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	postRejects := []struct {
		name string
		body string
	}{
		{"raw-query", `{"name":"t","url":"http://exporter.example.com:9100/metrics?x=%{SECRET}"}`},
		{"encoded-query-val", `{"name":"t","url":"http://exporter.example.com:9100/metrics?x=%25%7BSECRET%7D"}`},
		{"encoded-query-key", `{"name":"t","url":"http://exporter.example.com:9100/metrics?%25%7BSECRET%7D=1"}`},
		{"encoded-path", `{"name":"t","url":"http://exporter.example.com:9100/metrics/%25%7BSECRET%7D"}`},
		{"label-value", `{"name":"t","url":"http://exporter.example.com:9100/metrics","labels":{"env":"%{SECRET}"}}`},
	}
	for _, tc := range postRejects {
		t.Run("POST/"+tc.name, func(t *testing.T) {
			status, raw := send(http.MethodPost, "/api/scrape-targets", tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("POST status=%d want 400 body=%s", status, raw)
			}
		})
	}

	validURL := "http://exporter.example.com:9100/metrics/a%20b/c%2Fd?ratio=50%25"
	status, raw := send(
		http.MethodPost,
		"/api/scrape-targets",
		fmt.Sprintf(`{"name":"valid","url":%q,"labels":{"pct":"50%%"}}`, validURL),
	)
	if status != http.StatusCreated {
		t.Fatalf("valid POST status=%d want 201 body=%s", status, raw)
	}
	var created scrapeTargetResponse
	if err := json.Unmarshal([]byte(raw), &created); err != nil {
		t.Fatalf("decode created target: %v body=%s", err, raw)
	}

	updateRejects := []struct {
		name string
		body string
	}{
		{"raw-url", `{"url":"http://exporter.example.com:9100/metrics?x=%{SECRET}"}`},
		{"encoded-url", `{"url":"http://exporter.example.com:9100/metrics?x=%25%7BSECRET%7D"}`},
		{"label-value", `{"labels":{"env":"%{SECRET}"}}`},
	}
	for _, method := range []string{http.MethodPatch, http.MethodPut} {
		for _, tc := range updateRejects {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				st, respBody := send(method, "/api/scrape-targets/"+created.ID, tc.body)
				if st != http.StatusBadRequest {
					t.Fatalf("%s status=%d want 400 body=%s", method, st, respBody)
				}
			})
		}
	}

	getStatus, getRaw := send(http.MethodGet, "/api/scrape-targets/"+created.ID, "")
	if getStatus != http.StatusOK {
		t.Fatalf("GET status=%d want 200 body=%s", getStatus, getRaw)
	}
	var after scrapeTargetResponse
	if err := json.Unmarshal([]byte(getRaw), &after); err != nil {
		t.Fatalf("decode target: %v body=%s", err, getRaw)
	}
	if after.URL != validURL || after.Labels["pct"] != "50%" {
		t.Fatalf("existing target mutated after rejected updates: got=%+v want url=%q pct=50%%", after, validURL)
	}
}
