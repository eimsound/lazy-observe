package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/alert"
	appconfig "github.com/eimsound/lazy-observe/internal/config"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"github.com/eimsound/lazy-observe/internal/scrape"
	"github.com/eimsound/lazy-observe/internal/selfmetrics"
)

func TestCleanupStackRunsLIFOIdempotentlyWithoutSkippingOnError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	stack := newCleanupStack(logger)

	var order []string
	errBoom := errors.New("boom")
	stack.Push("first", func() error {
		order = append(order, "first")
		return nil
	})
	stack.Push("second", func() error {
		order = append(order, "second")
		return errBoom
	})
	stack.Push("third", func() error {
		order = append(order, "third")
		return nil
	})

	err := stack.Close()
	if !errors.Is(err, errBoom) {
		t.Fatalf("Close() err=%v want wrapped %v", err, errBoom)
	}
	if !slices.Equal(order, []string{"third", "second", "first"}) {
		t.Fatalf("cleanup order=%v want [third second first]", order)
	}
	// Second Close is a no-op and returns the same result.
	if err2 := stack.Close(); !errors.Is(err2, errBoom) {
		t.Fatalf("second Close() err=%v", err2)
	}
	if len(order) != 3 {
		t.Fatalf("cleanup ran more than once: %v", order)
	}
}

func TestRunServerFailsFastOnPortConflictWithoutTouchingDataDir(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	dataDir := filepath.Join(t.TempDir(), "untouched-data")
	cfg := appconfig.Defaults()
	cfg.Listen = occupied.Addr().String()
	cfg.DataDir = dataDir

	if err := runServer(cfg); err == nil || !strings.Contains(err.Error(), "listen gateway") {
		t.Fatalf("runServer port conflict err=%v want listen gateway failure", err)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("runServer touched data_dir despite early port conflict: err=%v", err)
	}
}

func TestRunServerFailsFastOnOTLPGRPCPortConflictWithoutTouchingDataDir(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	dataDir := filepath.Join(t.TempDir(), "untouched-otlp-data")
	cfg := appconfig.Defaults()
	cfg.Listen = "127.0.0.1:0"
	cfg.OTLPGRPC.Enabled = true
	cfg.OTLPGRPC.Listen = occupied.Addr().String()
	cfg.DataDir = dataDir

	if err := runServer(cfg); err == nil || !strings.Contains(err.Error(), "listen otlp grpc") {
		t.Fatalf("runServer OTLP/gRPC port conflict err=%v want listen otlp grpc failure", err)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("runServer touched data_dir despite OTLP/gRPC port conflict: err=%v", err)
	}
}

func TestDoctorIsStrictlyReadOnly(t *testing.T) {
	t.Run("nonexistent data dir is not created", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "never-created")
		err := run([]string{
			"doctor",
			"--ha",
			"--data-dir", dataDir,
			"--standalone",
			"--metrics-query-url", "http://127.0.0.1:1",
			"--logs-url", "http://127.0.0.1:1",
			"--traces-url", "http://127.0.0.1:1",
		})
		if err == nil {
			t.Fatal("expected doctor failure for incomplete HA config")
		}
		if _, statErr := os.Stat(dataDir); !os.IsNotExist(statErr) {
			t.Fatalf("doctor created data_dir: statErr=%v", statErr)
		}
	})

	t.Run("existing empty data dir stays completely empty", func(t *testing.T) {
		dataDir := t.TempDir()
		err := run([]string{
			"doctor",
			"--ha",
			"--data-dir", dataDir,
			"--standalone",
			"--metrics-query-url", "http://127.0.0.1:1",
			"--metrics-ingest-url", "http://127.0.0.1:1",
			"--logs-url", "http://127.0.0.1:1",
			"--traces-url", "http://127.0.0.1:1",
		})
		if err == nil {
			t.Fatal("expected doctor failure for incomplete HA config")
		}
		entries, readErr := os.ReadDir(dataDir)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if len(entries) != 0 {
			t.Fatalf("doctor wrote files into data_dir: %v", entries)
		}
	})
}

func TestRequiredEmbeddedBinariesMatchesTopologyAndScrapeMode(t *testing.T) {
	allInOne := appconfig.Defaults()
	if got := requiredEmbeddedBinaries(allInOne, "http://127.0.0.1:18428"); !slices.Equal(
		got,
		[]string{"victoria-metrics-prod", "victoria-logs-prod", "victoria-traces-prod", "vmagent-prod"},
	) {
		t.Fatalf("all-in-one auto bins=%v", got)
	}

	allInOneNoScrape := appconfig.Defaults()
	allInOneNoScrape.Scrape.Mode = appconfig.ScrapeModeDisabled
	if got := requiredEmbeddedBinaries(allInOneNoScrape, "http://127.0.0.1:18428"); !slices.Equal(
		got,
		[]string{"victoria-metrics-prod", "victoria-logs-prod", "victoria-traces-prod"},
	) {
		t.Fatalf("all-in-one scrape disabled bins=%v", got)
	}

	standalone := appconfig.Defaults()
	standalone.Topology = appconfig.TopologyStandalone
	if got := requiredEmbeddedBinaries(standalone, "http://vminsert:8480"); !slices.Equal(
		got,
		[]string{"vmagent-prod"},
	) {
		t.Fatalf("standalone with ingest bins=%v", got)
	}
	if got := requiredEmbeddedBinaries(standalone, ""); len(got) != 0 {
		t.Fatalf("standalone without ingest bins=%v want empty", got)
	}

	haDisabledScrape := appconfig.Defaults()
	haDisabledScrape.Topology = appconfig.TopologyHA
	haDisabledScrape.Scrape.Mode = appconfig.ScrapeModeDisabled
	if got := requiredEmbeddedBinaries(haDisabledScrape, "http://vminsert:8480"); len(got) != 0 {
		t.Fatalf("ha with scrape.mode=disabled bins=%v want empty", got)
	}
}

func TestServerServicesCloseWaitsForBackgroundGoroutines(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	services := &serverServices{
		bgCancel:        cancel,
		shutdownTimeout: 2 * time.Second,
		logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	started := make(chan struct{})
	var exited atomic.Bool
	services.startBackground(ctx, func(runCtx context.Context) {
		close(started)
		<-runCtx.Done()
		time.Sleep(25 * time.Millisecond)
		exited.Store(true)
	})
	<-started
	services.Close()
	if !exited.Load() {
		t.Fatal("serverServices.Close returned before background goroutine finished cleanup")
	}
}

func TestStartSignalStorageSkipsScrapeProxyWhenVMAgentDisabledAndCleansUpOnError(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("standalone with scrape disabled does not start scrape proxy", func(t *testing.T) {
		dir := t.TempDir()
		store, err := meta.OpenStore(ctx, filepath.Join(dir, "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		cfg := appconfig.Defaults()
		cfg.DataDir = dir
		cfg.Topology = appconfig.TopologyStandalone
		cfg.Scrape.Mode = appconfig.ScrapeModeDisabled
		cfg.Storage.Metrics.QueryURL = "http://vmselect:8481"
		cfg.Storage.Metrics.IngestURL = "http://vminsert:8480"
		cfg.Storage.Logs.URL = "http://vlogs:9428"
		cfg.Storage.Traces.URL = "http://vtraces:10428"

		policy := outbound.Policy{}
		signals, err := startSignalStorage(
			ctx,
			cfg,
			store,
			&policy,
			nil,
			0,
			selfmetrics.New(selfmetrics.Config{}),
			logger,
		)
		if err != nil {
			t.Fatalf("startSignalStorage: %v", err)
		}
		defer func() { _ = signals.supervisor.Shutdown() }()
		if signals.scrapeProxy != nil {
			t.Fatalf("expected nil scrapeProxy when scrape.mode=disabled, got %s", signals.scrapeProxy.Addr())
		}
		if len(policy.BlockedHostPorts) != 0 {
			t.Fatalf("shared outbound policy must not receive BlockedHostPorts: %v", policy.BlockedHostPorts)
		}
		if _, blocked := policy.BlockedPorts[8480]; !blocked {
			t.Fatalf("expected non-standard external storage port in BlockedPorts: %v", policy.BlockedPorts)
		}
	})

	t.Run("startup error after starting scrape proxy closes proxy listener", func(t *testing.T) {
		dir := t.TempDir()
		store, err := meta.OpenStore(ctx, filepath.Join(dir, "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		cfg := appconfig.Defaults()
		cfg.DataDir = dir
		cfg.Topology = appconfig.TopologyStandalone
		cfg.Scrape.Mode = appconfig.ScrapeModeAuto
		cfg.StorageBinDir = t.TempDir() // Empty dir: vmagent-prod is missing so embed.Start fails.
		cfg.Storage.Metrics.QueryURL = "http://vmselect:8481"
		cfg.Storage.Metrics.IngestURL = "http://vminsert:8480"
		cfg.Storage.Logs.URL = "http://vlogs:9428"
		cfg.Storage.Traces.URL = "http://vtraces:10428"

		policy := outbound.Policy{}
		_, err = startSignalStorage(ctx, cfg, store, &policy, nil, 0, selfmetrics.New(selfmetrics.Config{}), logger)
		if err == nil {
			t.Fatal("expected startSignalStorage to fail when vmagent-prod is missing")
		}
		// Find the proxy port that was added to policy.BlockedPorts (must be > 30000 or not a default port)
		// and verify nothing is left listening on it.
		var foundProxyPort int
		for port := range policy.BlockedPorts {
			switch port {
			case 3100, 8480, 8481, 9428, 10428, 18428, 19428, 20428, 21428, 22428:
				continue
			default:
				foundProxyPort = port
			}
		}
		if foundProxyPort == 0 {
			t.Fatalf("expected ephemeral scrape proxy port in BlockedPorts: %v", policy.BlockedPorts)
		}
		if conn, dialErr := net.DialTimeout(
			"tcp",
			net.JoinHostPort("127.0.0.1", strconv.Itoa(foundProxyPort)),
			200*time.Millisecond,
		); dialErr == nil {
			conn.Close()
			t.Fatalf("scrape proxy listener on port %d leaked after startSignalStorage error", foundProxyPort)
		}
	})
}

func TestSignalStorageCleanupStopsSupervisorBeforeScrapeEgressProxy(t *testing.T) {
	stack := newCleanupStack(slog.New(slog.NewTextHandler(io.Discard, nil)))
	var order []string
	var proxyHasDeadline bool

	registerSignalStorageCleanups(
		stack,
		2*time.Second,
		func() error {
			order = append(order, "signal-storage")
			return nil
		},
		func(ctx context.Context) error {
			_, proxyHasDeadline = ctx.Deadline()
			order = append(order, "scrape-egress-proxy")
			return nil
		},
	)
	stack.PushFunc("server-services", func() {
		order = append(order, "server-services")
	})

	if err := stack.Close(); err != nil {
		t.Fatalf("stack.Close: %v", err)
	}
	want := []string{"server-services", "signal-storage", "scrape-egress-proxy"}
	if !slices.Equal(order, want) {
		t.Fatalf("cleanup order=%v want %v", order, want)
	}
	if !proxyHasDeadline {
		t.Fatal("scrape-egress-proxy shutdown context had no deadline")
	}
}

func TestHelperFakeVMAgent(t *testing.T) {
	if os.Getenv("LO_FAKE_VMAGENT_HELPER") != "1" {
		return
	}
	var listenAddr string
	for _, arg := range os.Args[1:] {
		if addr, ok := strings.CutPrefix(arg, "-httpListenAddr="); ok {
			listenAddr = addr
		}
	}
	if listenAddr == "" {
		os.Exit(2)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "OK\n")
	})
	mux.HandleFunc("/-/reload", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Addr: listenAddr, Handler: mux}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		os.Exit(3)
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		os.Exit(4)
	}
	os.Exit(0)
}

func installFakeVMAgentBinary(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	testExe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	script := fmt.Sprintf(
		"#!/bin/sh\nexec env LO_FAKE_VMAGENT_HELPER=1 %q -test.run=^TestHelperFakeVMAgent$ -- \"$@\"\n",
		testExe,
	)
	path := filepath.Join(binDir, "vmagent-prod")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake vmagent-prod: %v", err)
	}
	return binDir
}

func reserveFreeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestSharedStorageIngressBlocksOnlyScrapeNotAlertsOrAI(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	store, err := meta.OpenStore(ctx, filepath.Join(dataDir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.CreateProject(ctx, "Default", "default"); err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := appconfig.Defaults()
	cfg.DataDir = dataDir
	cfg.Topology = appconfig.TopologyStandalone
	cfg.Scrape.Mode = appconfig.ScrapeModeAuto
	cfg.StorageBinDir = installFakeVMAgentBinary(t)
	cfg.Process.ComponentPortOffset = reserveFreeLoopbackPort(t) - 22428
	cfg.Security.OutboundAllowlist = []string{"10.0.0.0/8"}
	cfg.Storage.Metrics.QueryURL = "https://gateway.corp.example/vm/select"
	cfg.Storage.Metrics.IngestURL = "https://gateway.corp.example/vm/insert"
	cfg.Storage.Logs.URL = "https://gateway.corp.example/vlogs"
	cfg.Storage.Traces.URL = "https://gateway.corp.example/vtraces"

	sharedPolicy, err := serverOutboundPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Build signal storage and the scrape egress proxy through the production
	// startup path so policy wiring mutations in startSignalStorage are caught.
	signals, err := startSignalStorage(
		ctx,
		cfg,
		store,
		&sharedPolicy,
		nil,
		0,
		selfmetrics.New(selfmetrics.Config{}),
		logger,
	)
	if err != nil {
		t.Fatalf("startSignalStorage: %v", err)
	}
	t.Cleanup(func() {
		if signals.supervisor != nil {
			_ = signals.supervisor.Shutdown()
		}
		if signals.scrapeProxy != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = signals.scrapeProxy.Shutdown(shutdownCtx)
		}
	})
	if signals.scrapeProxy == nil {
		t.Fatal("expected startSignalStorage to start scrape egress proxy")
	}

	// Wire the scrape service through the production startup path.
	bgCtx, bgCancel := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	scrapes, unavailable := startScrapeService(
		bgCtx,
		&bgWG,
		cfg,
		logger,
		serverEssentials{outboundPolicy: sharedPolicy},
		store,
		signals,
		nil,
	)
	t.Cleanup(func() {
		bgCancel()
		bgWG.Wait()
	})
	if scrapes == nil || unavailable != "" {
		t.Fatalf("startScrapeService returned scrapes=%v unavailable=%q", scrapes, unavailable)
	}

	// Alert channel sharing the same HTTPS ingress host:443 must remain valid.
	alerts := alert.NewService(alert.Config{
		Store:          store,
		OutboundPolicy: sharedPolicy,
	})
	defer alerts.Close()
	if _, err := alerts.CreateChannel(ctx, "default", alert.ChannelInput{
		Name:   "shared-ingress-webhook",
		Type:   "webhook",
		Config: map[string]any{"url": "https://gateway.corp.example/hooks/alerts"},
	}); err != nil {
		t.Fatalf("alert channel on shared storage ingress host rejected: %v", err)
	}

	// AI endpoint sharing the same HTTPS ingress host:443 must remain valid.
	if _, err := ai.New(ai.Config{
		Provider:  "openai",
		APIKey:    "sk-test",
		Model:     "gpt-4o-mini",
		MaxTokens: 1024,
		Timeout:   30 * time.Second,
		BaseURL:   "https://gateway.corp.example/llm/v1",
		Outbound:  sharedPolicy,
	}); err != nil {
		t.Fatalf("AI endpoint on shared storage ingress host rejected: %v", err)
	}

	// Metadata addresses remain unconditionally blocked on the shared policy.
	if _, err := outbound.ValidateURL("http://169.254.169.254/latest/meta-data/", sharedPolicy); !errors.Is(
		err,
		outbound.ErrBlockedAddress,
	) {
		t.Fatalf("metadata URL on shared policy err=%v want ErrBlockedAddress", err)
	}

	// Production-wired scrape write-time validation must reject the platform storage ingress.
	if _, err := scrapes.Create(ctx, "default", scrape.Input{
		Name:     "storage-ingress",
		URL:      "https://gateway.corp.example:443/metrics",
		Interval: "15s",
	}); !errors.Is(err, scrape.ErrInvalidTarget) {
		t.Fatalf("scrape target on platform storage ingress err=%v want ErrInvalidTarget", err)
	}

	// Production-wired proxy dial-time enforcement must reject CONNECT to the shared storage ingress with 403.
	conn, err := net.DialTimeout("tcp", signals.scrapeProxy.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	settings := signals.scrapeProxy.Settings()
	auth := "Basic " + base64.StdEncoding.EncodeToString(
		[]byte(scrape.FormatProxyUsername(1, 1)+":"+settings.Password),
	)
	if _, err := fmt.Fprintf(
		conn,
		"CONNECT gateway.corp.example:443 HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		signals.scrapeProxy.Addr(),
		auth,
	); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("proxy CONNECT to shared storage ingress status=%d want 403", resp.StatusCode)
	}
}
