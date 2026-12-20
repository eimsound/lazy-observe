package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	appconfig "github.com/eimsound/lazy-observe/internal/config"
	"github.com/eimsound/lazy-observe/internal/embed"
	embedbins "github.com/eimsound/lazy-observe/internal/embed/bins"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"github.com/eimsound/lazy-observe/internal/scrape"
	"github.com/eimsound/lazy-observe/internal/selfmetrics"
	"github.com/eimsound/lazy-observe/internal/storage"
)

type serverSignalStorage struct {
	backend          *storage.Backend
	supervisor       *embed.Supervisor
	scrapeProxy      *scrape.EgressProxy
	ingestURL        string
	scrapeConfigPath string
}

func startSignalStorage(
	ctx context.Context,
	cfg appconfig.Config,
	store *meta.Store,
	outboundPolicy *outbound.Policy,
	loopback *internalLoopback,
	otlpGRPCPort int,
	selfMetrics *selfmetrics.Registry,
	logger *slog.Logger,
) (*serverSignalStorage, error) {
	queryURL, ingestURL, logsEndpoint, tracesEndpoint := signalStorageEndpoints(cfg, logger)
	backend, err := storage.NewWithOptions(
		storage.BackendOptions{
			MetricsQueryURL:  queryURL,
			MetricsIngestURL: ingestURL,
			Metrics: storage.MetricsOptions{
				Cluster:         cfg.Storage.Metrics.Cluster,
				TenantAccountID: cfg.Storage.Metrics.TenantAccountID,
			},
			Logs:   logsEndpoint,
			Traces: tracesEndpoint,
		},
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("configure storage: %w", err)
	}

	enrichServerOutboundPolicy(outboundPolicy, cfg, loopback, backend, otlpGRPCPort)

	var scrapeConfigPath string
	var binarySource embed.BinarySource
	var scrapeProxy *scrape.EgressProxy
	started := false
	defer func() {
		if !started && scrapeProxy != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = scrapeProxy.Shutdown(shutdownCtx)
			cancel()
		}
	}()

	disableVMAgent := cfg.Scrape.Mode == appconfig.ScrapeModeDisabled
	vmagentEnabled := !disableVMAgent && (!cfg.IsStandalone() || ingestURL != "")
	requiredBins := requiredEmbeddedBinaries(cfg, ingestURL)
	if len(requiredBins) > 0 {
		if vmagentEnabled {
			var basePolicy outbound.Policy
			if outboundPolicy != nil {
				basePolicy = *outboundPolicy
			}
			scrapePolicy := scrapeOutboundPolicy(basePolicy, cfg, loopback, backend, otlpGRPCPort)
			scrapeProxy, err = scrape.StartEgressProxy(scrape.EgressProxyConfig{
				Policy:    scrapePolicy,
				Logger:    logger,
				OnBlocked: observeScrapeEgressBlocked(selfMetrics),
			})
			if err != nil {
				return nil, fmt.Errorf("start scrape egress proxy: %w", err)
			}
			if outboundPolicy != nil {
				if outboundPolicy.BlockedPorts == nil {
					outboundPolicy.BlockedPorts = make(map[int]struct{})
				}
				outboundPolicy.BlockedPorts[scrapeProxy.Port()] = struct{}{}
			}
			logger.Info("scrape egress proxy listening", "address", scrapeProxy.Addr())
			if store.IsClustered() {
				// HA replicas start vmagent with an empty scrape config until the
				// PostgreSQL advisory-lock leader loop elects the single active
				// scraper, preventing duplicate target scrapes across replicas.
				scrapeConfigPath = filepath.Join(cfg.DataDir, "scrape", "scrape.yml")
				if err := scrape.WriteEmptyConfig(scrapeConfigPath); err != nil {
					return nil, fmt.Errorf("write initial standby scrape config: %w", err)
				}
			} else {
				scrapeConfigPath, err = writeInitialScrapeConfig(
					ctx,
					store,
					cfg.DataDir,
					scrapeProxy.Settings(),
					logger,
				)
				if err != nil {
					return nil, fmt.Errorf("write initial scrape config: %w", err)
				}
			}
		}
		binarySource, err = storageBinarySource(cfg, logger, requiredBins...)
		if err != nil {
			return nil, err
		}
	}
	supervisor, err := embed.Start(ctx, embed.Config{
		Source:           binarySource,
		DataDir:          filepath.Join(cfg.DataDir, "storage"),
		ScrapeConfigPath: scrapeConfigPath,
		StartupTimeout:   cfg.Process.StartupTimeout.Value(),
		ShutdownTimeout:  cfg.Process.ShutdownTimeout.Value(),
		RestartInitial:   cfg.Process.RestartInitial.Value(),
		RestartMax:       cfg.Process.RestartMax.Value(),
		Output:           os.Stderr,
		Standalone:       cfg.IsStandalone(),
		DisableVMAgent:   disableVMAgent,
		MetricsIngestURL: backend.PrometheusRemoteWriteBase(),
		MetricsRetention: cfg.Retention.Metrics.Value(),
		LogsRetention:    cfg.Retention.Logs.Value(),
		TracesRetention:  cfg.Retention.Traces.Value(),
		PortOffset:       cfg.Process.ComponentPortOffset,
	})
	if err != nil {
		return nil, fmt.Errorf("start components: %w", err)
	}
	started = true
	return &serverSignalStorage{
		backend:          backend,
		supervisor:       supervisor,
		scrapeProxy:      scrapeProxy,
		ingestURL:        ingestURL,
		scrapeConfigPath: scrapeConfigPath,
	}, nil
}

func observeScrapeEgressBlocked(reg *selfmetrics.Registry) func(scrape.EgressBlockReason) {
	if reg == nil {
		return nil
	}
	return func(reason scrape.EgressBlockReason) {
		switch reason {
		case scrape.EgressBlockPolicy:
			reg.ObserveScrapeEgressBlocked(selfmetrics.ScrapeEgressBlockPolicy)
		case scrape.EgressBlockUnauthorized:
			reg.ObserveScrapeEgressBlocked(selfmetrics.ScrapeEgressBlockUnauthorized)
		case scrape.EgressBlockCapacityGlobal:
			reg.ObserveScrapeEgressBlocked(selfmetrics.ScrapeEgressBlockCapacityGlobal)
		case scrape.EgressBlockCapacityProject:
			reg.ObserveScrapeEgressBlocked(selfmetrics.ScrapeEgressBlockCapacityProject)
		case scrape.EgressBlockCapacityTarget:
			reg.ObserveScrapeEgressBlocked(selfmetrics.ScrapeEgressBlockCapacityTarget)
		default:
			reg.ObserveScrapeEgressBlocked(selfmetrics.ScrapeEgressBlockInvalidTarget)
		}
	}
}

// requiredEmbeddedBinaries returns the exact subset of embedded storage
// binaries required for the current topology and scrape configuration so
// unused executables are never extracted to disk.
func requiredEmbeddedBinaries(cfg appconfig.Config, ingestURL string) []string {
	var bins []string
	if !cfg.IsStandalone() {
		bins = append(bins, "victoria-metrics-prod", "victoria-logs-prod", "victoria-traces-prod")
	}
	if cfg.Scrape.Mode != appconfig.ScrapeModeDisabled && (!cfg.IsStandalone() || ingestURL != "") {
		bins = append(bins, "vmagent-prod")
	}
	return bins
}

func writeInitialScrapeConfig(
	ctx context.Context,
	store *meta.Store,
	dataDir string,
	proxy scrape.ProxySettings,
	logger *slog.Logger,
) (string, error) {
	path := filepath.Join(dataDir, "scrape", "scrape.yml")
	if err := scrape.WriteConfigWithProxy(ctx, store, path, proxy, logger); err != nil {
		return "", err
	}
	return path, nil
}

func signalStorageEndpoints(
	cfg appconfig.Config,
	logger *slog.Logger,
) (string, string, storage.SignalEndpoint, storage.SignalEndpoint) {
	queryURL := embeddedURL(embed.MetricsAddr, cfg.Process.ComponentPortOffset)
	ingestURL := embeddedURL(embed.MetricsAddr, cfg.Process.ComponentPortOffset)
	logsEndpoint := storage.SignalEndpoint{URL: embeddedURL(embed.LogsAddr, cfg.Process.ComponentPortOffset)}
	tracesEndpoint := storage.SignalEndpoint{URL: embeddedURL(embed.TracesAddr, cfg.Process.ComponentPortOffset)}
	if cfg.IsStandalone() {
		queryURL = cfg.Storage.Metrics.QueryURL
		ingestURL = cfg.Storage.Metrics.IngestURL
		logsEndpoint = storage.SignalEndpoint{
			URL:       cfg.Storage.Logs.URL,
			QueryURL:  cfg.Storage.Logs.QueryURL,
			IngestURL: cfg.Storage.Logs.IngestURL,
		}
		tracesEndpoint = storage.SignalEndpoint{
			URL:       cfg.Storage.Traces.URL,
			QueryURL:  cfg.Storage.Traces.QueryURL,
			IngestURL: cfg.Storage.Traces.IngestURL,
		}
		logger.Warn(
			"retention.{metrics,logs,traces} apply only to embedded storage and are ignored in standalone mode; "+
				"external storage owns signal retention, while the gateway still prunes completed error receipts "+
				"after error_inbox.receipt_retention, which should match the external VictoriaLogs retention",
			"metrics",
			cfg.Retention.Metrics,
			"logs",
			cfg.Retention.Logs,
			"traces",
			cfg.Retention.Traces,
			"error_inbox_receipt_retention",
			cfg.EffectiveErrorInboxReceiptRetention(),
			"error_inbox_receipt_retention_inherited",
			cfg.ErrorInbox.ReceiptRetention == 0,
		)
	}
	return queryURL, ingestURL, logsEndpoint, tracesEndpoint
}

func storageBinarySource(cfg appconfig.Config, logger *slog.Logger, names ...string) (embed.BinarySource, error) {
	if cfg.StorageBinDir != "" {
		logger.Info("using storage binary directory override", "directory", cfg.StorageBinDir)
		return embed.DirectorySource(cfg.StorageBinDir), nil
	}
	extractedDir, err := embedbins.ExtractOnly(filepath.Join(cfg.DataDir, "bin"), names...)
	if err != nil {
		return nil, fmt.Errorf("prepare embedded storage binaries: %w", err)
	}
	logger.Info("using embedded storage binaries", "directory", extractedDir)
	return embed.DirectorySource(extractedDir), nil
}
