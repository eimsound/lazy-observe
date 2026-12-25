package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
	"strings"
	"sync"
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
		{http.MethodGet, "/api/scrape-targets/health"},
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

func TestScrapeTargetsBatchHealthZeroQueriesWhenNoEnabledTargets(t *testing.T) {
	store := testStore(t)
	if _, err := store.CreateProject(context.Background(), "Default", "default"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "batch-zero-admin", "password", "admin")

	proxy, err := scrape.StartEgressProxy(scrape.EgressProxyConfig{
		Resolver: staticScrapeResolver{"rebound.example": {netip.MustParseAddr("169.254.169.254")}},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	service := scrape.NewService(scrape.Config{
		Store:      store,
		ConfigPath: filepath.Join(t.TempDir(), "scrape.yml"),
		Proxy:      proxy,
	})

	var seenQueries atomic.Int32
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		seenQueries.Add(1)
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer metrics.Close()

	app := newMetadataTestGateway(store, Config{
		Tokens:  store,
		Store:   store,
		Scrapes: service,
		Metrics: metrics.URL,
	}).App()

	fetchBatch := func() []map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/scrape-targets/health", nil)
		req.AddCookie(admin)
		resp, reqErr := app.Test(req)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d want=200", resp.StatusCode)
		}
		raw, _ := io.ReadAll(resp.Body)
		var payload struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		if payload.Items == nil {
			t.Fatalf("items must be non-null JSON array, got %s", raw)
		}
		return payload.Items
	}

	// Empty project: 0 queries and {"items": []}.
	if items := fetchBatch(); len(items) != 0 {
		t.Fatalf("empty project items=%#v want=[]", items)
	}
	if got := seenQueries.Load(); got != 0 {
		t.Fatalf("empty project queried storage %d times, want 0", got)
	}

	// Two disabled targets while egress proxy is stopped: still 0 queries and no last_error.
	disabled := false
	t1, err := service.Create(context.Background(), "default", scrape.Input{
		Name: "disabled-1", URL: "http://exporter-a.example.com:9100/metrics", Interval: "15s", Enabled: &disabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := service.Create(context.Background(), "default", scrape.Input{
		Name: "disabled-2", URL: "http://exporter-b.example.com:9100/metrics", Interval: "15s", Enabled: &disabled,
	})
	if err != nil {
		t.Fatal(err)
	}

	items := fetchBatch()
	if got := seenQueries.Load(); got != 0 {
		t.Fatalf("disabled-only project queried storage %d times, want 0", got)
	}
	if len(items) != 2 {
		t.Fatalf("items len=%d want=2 (%#v)", len(items), items)
	}
	wantIDs := []int{t1.ID, t2.ID}
	if t1.ID > t2.ID {
		wantIDs = []int{t2.ID, t1.ID}
	}
	for i, wantID := range wantIDs {
		item := items[i]
		if item["target_id"] != float64(wantID) ||
			item["status"] != "unknown" ||
			item["last_scrape_at"] != nil ||
			item["scrape_job"] != fmt.Sprintf("scrape-%d", wantID) {
			t.Fatalf("item[%d]=%#v want target_id=%d unknown null", i, item, wantID)
		}
		if _, exists := item["last_error"]; exists {
			t.Fatalf("disabled item[%d] must omit last_error even when proxy stopped: %#v", i, item)
		}
	}
}

func TestScrapeTargetsBatchHealthQueriesOnceAndMatchesSingleEndpoint(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	if _, err := store.CreateProject(ctx, "Alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProject(ctx, "Beta", "beta"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "batch-parity-admin", "password", "admin")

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
	enabled := true
	disabled := false
	// 1. Up target with two series testing latest timestamp selection + fingerprint tie-break.
	tUp, err := service.Create(ctx, "alpha", scrape.Input{
		Name: "up-multi", URL: "http://up-multi.example.com:9100/metrics", Interval: "15s", Enabled: &enabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 2. Down target blocked by egress proxy policy (records last_error).
	tDownBlocked, err := service.Create(ctx, "alpha", scrape.Input{
		Name: "down-blocked", URL: "http://rebound.example:9100/metrics", Interval: "15s", Enabled: &enabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 3. Down target without egress proxy error.
	tDownClean, err := service.Create(ctx, "alpha", scrape.Input{
		Name: "down-clean", URL: "http://down-clean.example.com:9100/metrics", Interval: "15s", Enabled: &enabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 4. Unknown enabled target (no metrics samples yet).
	tUnknown, err := service.Create(ctx, "alpha", scrape.Input{
		Name: "unknown-new", URL: "http://unknown-new.example.com:9100/metrics", Interval: "15s", Enabled: &enabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 5. Disabled target that still has stale series in storage (batch must ignore stale series).
	tDisabled, err := service.Create(ctx, "alpha", scrape.Input{
		Name: "disabled-stale", URL: "http://disabled.example.com:9100/metrics", Interval: "15s", Enabled: &disabled,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 6. Enabled target in project beta (must never appear in alpha response).
	tBeta, err := service.Create(ctx, "beta", scrape.Input{
		Name: "beta-only", URL: "http://beta.example.com:9100/metrics", Interval: "15s", Enabled: &enabled,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Trigger policy refusal for tDownBlocked so TargetHealthError returns ErrBlockedAddress.
	settings := proxy.Settings()
	proxyURL, _ := url.Parse(settings.URL)
	proxyClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	pReq, _ := http.NewRequest(http.MethodGet, "http://rebound.example:9100/metrics", nil)
	pReq.Header.Set(
		"Proxy-Authorization",
		"Basic "+base64.StdEncoding.EncodeToString(
			[]byte(scrape.FormatProxyUsername(tDownBlocked.Project.ID, tDownBlocked.ID)+":"+settings.Password),
		),
	)
	pResp, err := proxyClient.Do(pReq)
	if err != nil {
		t.Fatal(err)
	}
	pResp.Body.Close()
	if pResp.StatusCode != http.StatusForbidden {
		t.Fatalf("proxy status=%d want=403", pResp.StatusCode)
	}

	jobUp := scrape.JobName(tUp)
	jobDownBlocked := scrape.JobName(tDownBlocked)
	jobDownClean := scrape.JobName(tDownClean)
	jobDisabled := scrape.JobName(tDisabled)
	jobBeta := scrape.JobName(tBeta)

	var queryMu sync.Mutex
	var recorded []url.Values
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		queryMu.Lock()
		recorded = append(recorded, q)
		queryMu.Unlock()
		expr := q.Get("query")
		isTS := strings.HasPrefix(expr, "timestamp(")
		switch {
		case expr == batchScrapeUpExpr:
			fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[`+
				`{"metric":{"scrape_job":%q,"instance":"a:9100"},"value":[1700000999,"0"]},`+
				`{"metric":{"scrape_job":%q,"instance":"b:9100"},"value":[1700000999,"1"]},`+
				`{"metric":{"scrape_job":%q,"instance":"old:9100"},"value":[1700000999,"0"]},`+
				`{"metric":{"scrape_job":%q,"instance":"r:9100"},"value":[1700000999,"0"]},`+
				`{"metric":{"scrape_job":%q,"instance":"d:9100"},"value":[1700000999,"0"]},`+
				`{"metric":{"scrape_job":%q,"instance":"stale:9100"},"value":[1700000999,"1"]},`+
				`{"metric":{"scrape_job":%q,"instance":"beta:9100"},"value":[1700000999,"1"]}`+
				`]}}`, jobUp, jobUp, jobUp, jobDownBlocked, jobDownClean, jobDisabled, jobBeta)
		case expr == batchScrapeTimestampExpr:
			// tUp has two equal-timestamp latest series ("a:9100"=0, "b:9100"=1) so fingerprint
			// tie-break selects "b:9100" ("up"), and one older series ("old:9100"=0).
			fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[`+
				`{"metric":{"scrape_job":%q,"instance":"a:9100"},"value":[1700000999,"1700000500"]},`+
				`{"metric":{"scrape_job":%q,"instance":"b:9100"},"value":[1700000999,"1700000500"]},`+
				`{"metric":{"scrape_job":%q,"instance":"old:9100"},"value":[1700000999,"1700000100"]},`+
				`{"metric":{"scrape_job":%q,"instance":"r:9100"},"value":[1700000999,"1700000400"]},`+
				`{"metric":{"scrape_job":%q,"instance":"d:9100"},"value":[1700000999,"1700000300"]},`+
				`{"metric":{"scrape_job":%q,"instance":"stale:9100"},"value":[1700000999,"1700000200"]},`+
				`{"metric":{"scrape_job":%q,"instance":"beta:9100"},"value":[1700000999,"1700000600"]}`+
				`]}}`, jobUp, jobUp, jobUp, jobDownBlocked, jobDownClean, jobDisabled, jobBeta)
		case strings.Contains(expr, jobUp):
			if isTS {
				fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[`+
					`{"metric":{"scrape_job":%q,"instance":"a:9100"},"value":[1700000999,"1700000500"]},`+
					`{"metric":{"scrape_job":%q,"instance":"b:9100"},"value":[1700000999,"1700000500"]},`+
					`{"metric":{"scrape_job":%q,"instance":"old:9100"},"value":[1700000999,"1700000100"]}]}}`,
					jobUp, jobUp, jobUp)
			} else {
				fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[`+
					`{"metric":{"scrape_job":%q,"instance":"a:9100"},"value":[1700000999,"0"]},`+
					`{"metric":{"scrape_job":%q,"instance":"b:9100"},"value":[1700000999,"1"]},`+
					`{"metric":{"scrape_job":%q,"instance":"old:9100"},"value":[1700000999,"0"]}]}}`,
					jobUp, jobUp, jobUp)
			}
		case strings.Contains(expr, jobDownBlocked):
			if isTS {
				fmt.Fprintf(
					w,
					`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"scrape_job":%q,"instance":"r:9100"},"value":[1700000999,"1700000400"]}]}}`,
					jobDownBlocked,
				)
			} else {
				fmt.Fprintf(
					w,
					`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"scrape_job":%q,"instance":"r:9100"},"value":[1700000999,"0"]}]}}`,
					jobDownBlocked,
				)
			}
		case strings.Contains(expr, jobDownClean):
			if isTS {
				fmt.Fprintf(
					w,
					`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"scrape_job":%q,"instance":"d:9100"},"value":[1700000999,"1700000300"]}]}}`,
					jobDownClean,
				)
			} else {
				fmt.Fprintf(
					w,
					`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"scrape_job":%q,"instance":"d:9100"},"value":[1700000999,"0"]}]}}`,
					jobDownClean,
				)
			}
		default:
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		}
	}))
	defer metrics.Close()

	app := newMetadataTestGateway(store, Config{
		Tokens:  store,
		Store:   store,
		Scrapes: service,
		Metrics: metrics.URL,
	}).App()

	getBatch := func() map[int]map[string]any {
		t.Helper()
		queryMu.Lock()
		recorded = nil
		queryMu.Unlock()

		req := httptest.NewRequest(http.MethodGet, "/api/scrape-targets/health", nil)
		req.Header.Set("X-LO-Project", "alpha")
		req.AddCookie(admin)
		resp, reqErr := app.Test(req)
		if reqErr != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("batch health status=%d err=%v", resp.StatusCode, reqErr)
		}
		defer resp.Body.Close()
		var payload struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		queryMu.Lock()
		qs := append([]url.Values(nil), recorded...)
		queryMu.Unlock()
		if len(qs) != 2 {
			t.Fatalf("batch health issued %d PromQL queries, want exactly 2", len(qs))
		}
		var sawUp, sawTS bool
		for _, q := range qs {
			if got := q.Get("extra_filters[]"); got != `{project_id="alpha"}` {
				t.Fatalf("batch query extra_filters[]=%q want {project_id=\"alpha\"}", got)
			}
			switch q.Get("query") {
			case batchScrapeUpExpr:
				sawUp = true
			case batchScrapeTimestampExpr:
				sawTS = true
			}
		}
		if !sawUp || !sawTS {
			t.Fatalf("batch queries did not match expected expressions: %#v", qs)
		}

		byID := make(map[int]map[string]any, len(payload.Items))
		prevID := 0
		for _, item := range payload.Items {
			id := int(item["target_id"].(float64))
			if id <= prevID {
				t.Fatalf("items not strictly sorted ascending by target_id: %#v", payload.Items)
			}
			prevID = id
			byID[id] = item
		}
		return byID
	}

	byID := getBatch()
	if len(byID) != 5 {
		t.Fatalf("alpha batch items len=%d want=5 (%#v)", len(byID), byID)
	}
	if _, leaked := byID[tBeta.ID]; leaked {
		t.Fatalf("beta target %d leaked into alpha batch health", tBeta.ID)
	}

	// Disabled target ignores stale VM series and omits last_error.
	disabledItem := byID[tDisabled.ID]
	if disabledItem["status"] != "unknown" || disabledItem["last_scrape_at"] != nil ||
		disabledItem["scrape_job"] != jobDisabled {
		t.Fatalf("disabled item=%#v", disabledItem)
	}
	if _, exists := disabledItem["last_error"]; exists {
		t.Fatalf("disabled item must omit last_error: %#v", disabledItem)
	}

	// Assert exact field-for-field parity with single endpoint for all enabled alpha targets.
	for _, target := range []meta.ScrapeTargetView{tUp, tDownBlocked, tDownClean, tUnknown} {
		sReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/scrape-targets/%d/health", target.ID), nil)
		sReq.Header.Set("X-LO-Project", "alpha")
		sReq.AddCookie(admin)
		sResp, reqErr := app.Test(sReq)
		if reqErr != nil || sResp.StatusCode != http.StatusOK {
			t.Fatalf("single health target=%d status=%d err=%v", target.ID, sResp.StatusCode, reqErr)
		}
		var single map[string]any
		if err := json.NewDecoder(sResp.Body).Decode(&single); err != nil {
			t.Fatal(err)
		}
		sResp.Body.Close()

		batchItem := byID[target.ID]
		for _, field := range []string{"status", "last_scrape_at", "scrape_job"} {
			if batchItem[field] != single[field] {
				t.Fatalf("target %d field %s mismatch: batch=%#v single=%#v", target.ID, field, batchItem, single)
			}
		}
		bErr, bHas := batchItem["last_error"]
		sErr, sHas := single["last_error"]
		if bHas != sHas || bErr != sErr {
			t.Fatalf("target %d last_error mismatch: batch=%#v single=%#v", target.ID, batchItem, single)
		}
	}
	if byID[tUp.ID]["status"] != "up" || byID[tUp.ID]["last_scrape_at"] != "2023-11-14T22:21:40Z" {
		t.Fatalf("tUp=%#v", byID[tUp.ID])
	}
	if byID[tDownBlocked.ID]["status"] != "down" ||
		byID[tDownBlocked.ID]["last_error"] != outbound.ErrBlockedAddress.Error() {
		t.Fatalf("tDownBlocked=%#v", byID[tDownBlocked.ID])
	}
	if _, exists := byID[tDownClean.ID]["last_error"]; exists {
		t.Fatalf("tDownClean must omit last_error: %#v", byID[tDownClean.ID])
	}
	if _, exists := byID[tUnknown.ID]["last_error"]; exists {
		t.Fatalf("tUnknown must omit last_error while proxy is serving: %#v", byID[tUnknown.ID])
	}

	// Shut down proxy: unknown & down enabled targets report proxy unavailable, while up & disabled omit it.
	if err := proxy.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	afterShutdown := getBatch()
	if afterShutdown[tUnknown.ID]["last_error"] != "scrape egress proxy is not serving" {
		t.Fatalf("tUnknown after proxy shutdown=%#v", afterShutdown[tUnknown.ID])
	}
	if afterShutdown[tDownClean.ID]["last_error"] != "scrape egress proxy is not serving" {
		t.Fatalf("tDownClean after proxy shutdown=%#v", afterShutdown[tDownClean.ID])
	}
	if _, exists := afterShutdown[tUp.ID]["last_error"]; exists {
		t.Fatalf("tUp must omit last_error after proxy shutdown: %#v", afterShutdown[tUp.ID])
	}
	if _, exists := afterShutdown[tDisabled.ID]["last_error"]; exists {
		t.Fatalf("tDisabled must omit last_error after proxy shutdown: %#v", afterShutdown[tDisabled.ID])
	}
	singleDisabledReq := httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/api/scrape-targets/%d/health", tDisabled.ID),
		nil,
	)
	singleDisabledReq.Header.Set("X-LO-Project", "alpha")
	singleDisabledReq.AddCookie(admin)
	singleDisabledResp, reqErr := app.Test(singleDisabledReq)
	if reqErr != nil || singleDisabledResp.StatusCode != http.StatusOK {
		t.Fatalf("single disabled health status=%d err=%v", singleDisabledResp.StatusCode, reqErr)
	}
	var singleDisabled map[string]any
	if err := json.NewDecoder(singleDisabledResp.Body).Decode(&singleDisabled); err != nil {
		t.Fatal(err)
	}
	singleDisabledResp.Body.Close()
	if singleDisabled["last_error"] != "scrape egress proxy is not serving" {
		t.Fatalf(
			"single disabled health after proxy shutdown=%#v want last_error=%q",
			singleDisabled,
			"scrape egress proxy is not serving",
		)
	}
}

func TestScrapeTargetsBatchHealthRBACScopedTokensUnavailableAndSanitizedErrors(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	alpha, err := store.CreateProject(ctx, "Alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProject(ctx, "Beta", "beta"); err != nil {
		t.Fatal(err)
	}
	viewerCookie := projectSessionCookie(t, store, alpha.ID, "bh-viewer", "password", meta.ProjectRoleViewer)
	memberCookie := projectSessionCookie(t, store, alpha.ID, "bh-member", "password", meta.ProjectRoleMember)
	adminCookie := sessionCookie(t, store, "bh-admin", "password", meta.RoleAdmin)
	unassignedCookie := sessionCookie(t, store, "bh-unassigned", "password", meta.RoleUser)

	viewerID := mustUserID(t, store, "bh-viewer")
	memberID := mustUserID(t, store, "bh-member")
	adminID := mustUserID(t, store, "bh-admin")
	_, viewerToken, err := store.CreateUserAPIToken(ctx, viewerID, "bh-viewer-tok")
	if err != nil {
		t.Fatal(err)
	}
	_, memberToken, err := store.CreateUserAPIToken(ctx, memberID, "bh-member-tok")
	if err != nil {
		t.Fatal(err)
	}
	_, scopedAlphaToken, err := store.CreateScopedUserAPIToken(
		ctx, adminID, "bh-scoped-alpha", meta.TokenScopeSelectedProjects, []int{alpha.ID},
	)
	if err != nil {
		t.Fatal(err)
	}

	service := scrape.NewService(scrape.Config{
		Store:         store,
		ConfigPath:    filepath.Join(t.TempDir(), "scrape.yml"),
		ProxySettings: testScrapeProxySettings,
	})
	if _, err := service.Create(ctx, "alpha", scrape.Input{
		Name: "node", URL: "http://node.example.com:9100/metrics", Interval: "15s",
	}); err != nil {
		t.Fatal(err)
	}

	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer metrics.Close()

	app := newMetadataTestGateway(store, Config{
		Tokens: store, Store: store, Scrapes: service, Metrics: metrics.URL,
	}).App()

	// Sessions and lou_ tokens with scrape:read succeed (never misrouted to /:id -> 400).
	for _, tc := range []struct {
		name   string
		slug   string
		cookie *http.Cookie
		bearer string
		want   int
		code   string
	}{
		{"viewer session", "alpha", viewerCookie, "", http.StatusOK, ""},
		{"member session", "alpha", memberCookie, "", http.StatusOK, ""},
		{"admin session", "alpha", adminCookie, "", http.StatusOK, ""},
		{"viewer token", "alpha", nil, viewerToken, http.StatusOK, ""},
		{"member token", "alpha", nil, memberToken, http.StatusOK, ""},
		{"scoped admin token alpha", "alpha", nil, scopedAlphaToken, http.StatusOK, ""},
		{"scoped admin token beta", "beta", nil, scopedAlphaToken, http.StatusForbidden, "project_forbidden"},
		{"unassigned session", "alpha", unassignedCookie, "", http.StatusForbidden, "project_forbidden"},
		{"unknown project", "missing", adminCookie, "", http.StatusNotFound, "project_not_found"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/scrape-targets/health", nil)
		req.Header.Set("X-LO-Project", tc.slug)
		if tc.cookie != nil {
			req.AddCookie(tc.cookie)
		}
		if tc.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+tc.bearer)
		}
		resp, reqErr := app.Test(req)
		if reqErr != nil {
			t.Fatalf("%s: %v", tc.name, reqErr)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("%s: status=%d want=%d body=%s", tc.name, resp.StatusCode, tc.want, raw)
		}
		if tc.code != "" && !strings.Contains(string(raw), tc.code) {
			t.Fatalf("%s: body=%s missing code %q", tc.name, raw, tc.code)
		}
	}

	// Scrape disabled/unconfigured returns 503 with configured and default reasons.
	for _, tc := range []struct {
		name   string
		reason string
		want   string
	}{
		{"configured reason", "scrape disabled by config", "scrape disabled by config"},
		{"default reason", "", "scrape management unavailable"},
	} {
		unavailApp := newMetadataTestGateway(store, Config{
			Tokens: store, Store: store, Metrics: metrics.URL, ScrapeUnavailableReason: tc.reason,
		}).App()
		req := httptest.NewRequest(http.MethodGet, "/api/scrape-targets/health", nil)
		req.Header.Set("X-LO-Project", "alpha")
		req.AddCookie(adminCookie)
		resp, reqErr := unavailApp.Test(req)
		if reqErr != nil {
			t.Fatalf("%s: %v", tc.name, reqErr)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(raw), tc.want) {
			t.Fatalf("%s: status=%d body=%s want 503 with %q", tc.name, resp.StatusCode, raw, tc.want)
		}
	}

	// Closed VictoriaMetrics port returns sanitized 502 without leaking internal endpoint details.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()
	errApp := newMetadataTestGateway(store, Config{
		Tokens: store, Store: store, Scrapes: service, Metrics: "http://" + closedAddr,
	}).App()
	req := httptest.NewRequest(http.MethodGet, "/api/scrape-targets/health", nil)
	req.Header.Set("X-LO-Project", "alpha")
	req.AddCookie(adminCookie)
	resp, err := errApp.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status=%d want=502 body=%s", resp.StatusCode, raw)
	}
	const wantErrBody = `{"error":"scrape target health query failed"}`
	if got := strings.TrimSpace(string(raw)); got != wantErrBody {
		t.Fatalf("batch health 502 body=%s want=%s", got, wantErrBody)
	}
	for _, forbidden := range []string{closedAddr, "127.0.0.1", "http://", "connection refused"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("batch health error leaked %q: %s", forbidden, raw)
		}
	}
}

func TestScrapeTargetDisabledHealthSingleVsBatchWithStoppedProxy(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	if _, err := store.CreateProject(ctx, "Default", "default"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "disabled-parity-admin", "password", meta.RoleAdmin)

	proxy, err := scrape.StartEgressProxy(scrape.EgressProxyConfig{
		Resolver: staticScrapeResolver{"rebound.example": {netip.MustParseAddr("169.254.169.254")}},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	service := scrape.NewService(scrape.Config{
		Store:      store,
		ConfigPath: filepath.Join(t.TempDir(), "scrape.yml"),
		Proxy:      proxy,
	})
	disabled := false
	target, err := service.Create(ctx, "default", scrape.Input{
		Name: "disabled-target", URL: "http://exporter.example.com:9100/metrics", Interval: "15s", Enabled: &disabled,
	})
	if err != nil {
		t.Fatal(err)
	}

	var seenQueries atomic.Int32
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		seenQueries.Add(1)
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer metrics.Close()

	app := newMetadataTestGateway(store, Config{
		Tokens:  store,
		Store:   store,
		Scrapes: service,
		Metrics: metrics.URL,
	}).App()

	batchReq := httptest.NewRequest(http.MethodGet, "/api/scrape-targets/health", nil)
	batchReq.AddCookie(admin)
	batchResp, err := app.Test(batchReq)
	if err != nil {
		t.Fatal(err)
	}
	defer batchResp.Body.Close()
	if batchResp.StatusCode != http.StatusOK {
		t.Fatalf("batch status=%d want=200", batchResp.StatusCode)
	}
	var batchPayload struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.NewDecoder(batchResp.Body).Decode(&batchPayload); err != nil {
		t.Fatal(err)
	}
	if got := seenQueries.Load(); got != 0 {
		t.Fatalf("batch health queried VM %d times for disabled-only project, want 0", got)
	}
	if len(batchPayload.Items) != 1 {
		t.Fatalf("batch items=%#v want len=1", batchPayload.Items)
	}
	item := batchPayload.Items[0]
	if item["target_id"] != float64(target.ID) ||
		item["status"] != "unknown" ||
		item["last_scrape_at"] != nil ||
		item["scrape_job"] != scrape.JobName(target) {
		t.Fatalf("batch disabled item=%#v", item)
	}
	if _, exists := item["last_error"]; exists {
		t.Fatalf("batch disabled item must omit last_error: %#v", item)
	}

	singleReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/scrape-targets/%d/health", target.ID), nil)
	singleReq.AddCookie(admin)
	singleResp, err := app.Test(singleReq)
	if err != nil {
		t.Fatal(err)
	}
	defer singleResp.Body.Close()
	if singleResp.StatusCode != http.StatusOK {
		t.Fatalf("single status=%d want=200", singleResp.StatusCode)
	}
	var singlePayload map[string]any
	if err := json.NewDecoder(singleResp.Body).Decode(&singlePayload); err != nil {
		t.Fatal(err)
	}
	if got := seenQueries.Load(); got != 2 {
		t.Fatalf("single health queried VM %d times, want 2", got)
	}
	if singlePayload["status"] != "unknown" ||
		singlePayload["last_scrape_at"] != nil ||
		singlePayload["scrape_job"] != scrape.JobName(target) ||
		singlePayload["last_error"] != "scrape egress proxy is not serving" {
		t.Fatalf("single disabled payload=%#v want last_error=%q", singlePayload, "scrape egress proxy is not serving")
	}
}

func TestHostsAndScrapeTargetHealth502StaticErrorSummaryAndSanitization(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	if _, err := store.CreateProject(ctx, "Default", "default"); err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "health-502-admin", "password", meta.RoleAdmin)

	service := scrape.NewService(scrape.Config{
		Store:         store,
		ConfigPath:    filepath.Join(t.TempDir(), "scrape.yml"),
		ProxySettings: testScrapeProxySettings,
	})
	enabled := true
	target, err := service.Create(ctx, "default", scrape.Input{
		Name: "node", URL: "http://node.example.com:9100/metrics", Interval: "15s", Enabled: &enabled,
	})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	badResultTypeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"http://user:pass@10.0.0.8:8428/api","result":[]}}`)
	}))
	defer badResultTypeServer.Close()

	bearerErrorTypeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"status":"error","errorType":"Bearer dummy_token","error":"upstream details"}`)
	}))
	defer bearerErrorTypeServer.Close()

	const scrapeBody = `{"error":"scrape target health query failed"}`
	forbidden := []string{
		closedAddr,
		"user:pass",
		"10.0.0.8",
		"Bearer dummy_token",
		"http://",
		"127.0.0.1",
		"connection refused",
	}
	forbiddenLog := []string{
		closedAddr,
		"user:pass",
		"10.0.0.8",
		"8428",
		"Bearer",
		"dummy_token",
		"upstream details",
		"resultType",
		"errorType",
		"http://",
		"127.0.0.1",
		"connection refused",
		"error=",
	}

	for _, upstream := range []struct {
		name string
		url  string
	}{
		{"closed port with credentials", "http://user:pass@" + closedAddr},
		{"credential URL in resultType", badResultTypeServer.URL},
		{"bearer token in errorType", bearerErrorTypeServer.URL},
	} {
		t.Run(upstream.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			app := newMetadataTestGateway(store, Config{
				Tokens:  store,
				Store:   store,
				Scrapes: service,
				Metrics: upstream.url,
				Logger:  slog.New(slog.NewTextHandler(&logBuf, nil)),
			}).App()

			for _, ep := range []struct {
				name       string
				path       string
				wantBody   string
				wantLogMsg string
				wantTarget bool
			}{
				{
					name:       "hosts",
					path:       "/api/hosts",
					wantBody:   `{"error":"hosts query failed"}`,
					wantLogMsg: "hosts query failed",
				},
				{
					name:       "single",
					path:       fmt.Sprintf("/api/scrape-targets/%d/health", target.ID),
					wantBody:   scrapeBody,
					wantLogMsg: "scrape target health query failed",
					wantTarget: true,
				},
				{
					name:       "batch",
					path:       "/api/scrape-targets/health",
					wantBody:   scrapeBody,
					wantLogMsg: "scrape targets batch health query failed",
					wantTarget: false,
				},
			} {
				logBuf.Reset()
				req := httptest.NewRequest(http.MethodGet, ep.path, nil)
				req.AddCookie(admin)
				resp, reqErr := app.Test(req)
				if reqErr != nil {
					t.Fatalf("%s: %v", ep.name, reqErr)
				}
				raw, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusBadGateway {
					t.Fatalf("%s: status=%d want=502 body=%s", ep.name, resp.StatusCode, raw)
				}
				if got := strings.TrimSpace(string(raw)); got != ep.wantBody {
					t.Fatalf("%s: body=%s want=%s", ep.name, got, ep.wantBody)
				}
				for _, secret := range forbidden {
					if strings.Contains(string(raw), secret) {
						t.Fatalf("%s: leaked %q in body=%s", ep.name, secret, raw)
					}
				}
				logLine := logBuf.String()
				requiredLogParts := []string{
					"level=WARN",
					fmt.Sprintf("msg=%q", ep.wantLogMsg),
					"project=default",
					"reason=backend_error",
				}
				if ep.wantTarget {
					requiredLogParts = append(requiredLogParts, fmt.Sprintf("target_id=%d", target.ID))
				}
				for _, part := range requiredLogParts {
					if !strings.Contains(logLine, part) {
						t.Fatalf("%s: log missing %q in %q", ep.name, part, logLine)
					}
				}
				for _, secret := range forbiddenLog {
					if strings.Contains(logLine, secret) {
						t.Fatalf("%s: leaked %q in log=%q", ep.name, secret, logLine)
					}
				}
			}
		})
	}
}

func TestClassifyMetricsQueryError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"canceled direct", context.Canceled, "canceled"},
		{"canceled wrapped", fmt.Errorf("query canceled: %w", context.Canceled), "canceled"},
		{"metrics timeout direct", storagepkg.ErrMetricsTimeout, "timeout"},
		{"metrics timeout wrapped", fmt.Errorf("upstream: %w", storagepkg.ErrMetricsTimeout), "timeout"},
		{"deadline exceeded direct", context.DeadlineExceeded, "timeout"},
		{"deadline exceeded wrapped", fmt.Errorf("upstream: %w", context.DeadlineExceeded), "timeout"},
		{"response too large direct", storagepkg.ErrMetricsResponseTooLarge, "response_too_large"},
		{
			"response too large wrapped",
			fmt.Errorf("limit hit: %w", storagepkg.ErrMetricsResponseTooLarge),
			"response_too_large",
		},
		{"invalid tenant direct", storagepkg.ErrInvalidTenant, "invalid_tenant"},
		{"invalid tenant wrapped", fmt.Errorf("missing slug: %w", storagepkg.ErrInvalidTenant), "invalid_tenant"},
		{"backend error direct", storagepkg.ErrMetricsBackend, "backend_error"},
		{
			"backend error wrapped with credentials",
			fmt.Errorf(
				"%w: unexpected result type %q",
				storagepkg.ErrMetricsBackend,
				"http://user:pass@10.0.0.8:8428/api",
			),
			"backend_error",
		},
		{"unknown error", errors.New("unexpected failure"), "query_error"},
		{"nil error", nil, "query_error"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyMetricsQueryError(tc.err); got != tc.want {
				t.Fatalf("classifyMetricsQueryError(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}
