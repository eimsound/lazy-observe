// Package storage centralizes signal endpoints and project-isolation behavior.
package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type MetricsOptions struct {
	Cluster         bool
	TenantAccountID string
}

// SignalEndpoint configures an external VictoriaLogs or VictoriaTraces service.
// When QueryURL or IngestURL is unset, that side falls back to URL.
type SignalEndpoint struct {
	URL       string
	QueryURL  string
	IngestURL string
}

// BackendOptions groups the endpoints and tenant settings for all three signals.
type BackendOptions struct {
	MetricsQueryURL  string
	MetricsIngestURL string
	Metrics          MetricsOptions
	Logs             SignalEndpoint
	Traces           SignalEndpoint
}

// ErrInvalidTenant reports a missing or invalid project tenant boundary.
var ErrInvalidTenant = errors.New("storage: invalid tenant")

// SignalBackend is the storage boundary consumed by the gateway. Both the
// embedded and standalone process topologies use the same HTTP contract; only
// the configured endpoints differ. Keeping URL and tenancy decisions behind
// this interface prevents handlers from accidentally sending writes to a
// query-only endpoint when standalone uses separate services.
type SignalBackend interface {
	Health(context.Context) map[string]error
	MetricsQueryBase() string
	MetricsIngestBase() string
	MetricsIngestEnabled() bool
	MetricsClustered() bool
	LogsBase() string
	LogsQueryBase() string
	LogsIngestBase() string
	TracesBase() string
	TracesQueryBase() string
	TracesIngestBase() string
	PrometheusRemoteWriteBase() string
	TenantAccountID() string
	ApplyTenantHeaders(http.Header, int) error
	SetTenantHeaders(http.Header, int)
	ApplyMetricsQueryIsolation(url.Values, string) error
	MetricsIngestExtraLabel(string) (string, error)
}

type Backend struct {
	metricsQueryURL  string
	metricsIngestURL string
	metricsCluster   bool
	tenantAccountID  string
	logsQueryURL     string
	logsIngestURL    string
	tracesQueryURL   string
	tracesIngestURL  string
	client           *http.Client
}

var _ SignalBackend = (*Backend)(nil)

func New(queryURL, ingestURL, logsURL, tracesURL string, client *http.Client) (*Backend, error) {
	return NewWithMetricsOptions(queryURL, ingestURL, logsURL, tracesURL, MetricsOptions{}, client)
}

func NewWithMetricsOptions(
	queryURL, ingestURL, logsURL, tracesURL string,
	opts MetricsOptions,
	client *http.Client,
) (*Backend, error) {
	return NewWithOptions(
		BackendOptions{
			MetricsQueryURL:  queryURL,
			MetricsIngestURL: ingestURL,
			Metrics:          opts,
			Logs:             SignalEndpoint{URL: logsURL},
			Traces:           SignalEndpoint{URL: tracesURL},
		},
		client,
	)
}

func NewWithOptions(opts BackendOptions, client *http.Client) (*Backend, error) {
	if opts.Metrics.TenantAccountID != "" {
		if _, err := strconv.ParseUint(opts.Metrics.TenantAccountID, 10, 32); err != nil {
			return nil, fmt.Errorf("metrics tenant account ID must be an unsigned 32-bit integer: %w", err)
		}
	}
	if opts.Metrics.Cluster {
		if opts.Metrics.TenantAccountID == "" {
			return nil, errors.New("metrics tenant account ID is required in cluster mode")
		}
		if opts.MetricsIngestURL == "" {
			return nil, errors.New("metrics ingest URL is required in cluster mode")
		}
	}
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	if err := validateURL(opts.MetricsQueryURL); err != nil {
		return nil, fmt.Errorf("metrics query URL: %w", err)
	}
	if opts.MetricsIngestURL != "" {
		if err := validateURL(opts.MetricsIngestURL); err != nil {
			return nil, fmt.Errorf("metrics ingest URL: %w", err)
		}
	}
	logsQueryURL, logsIngestURL, err := resolveSignalEndpoint("logs", opts.Logs)
	if err != nil {
		return nil, err
	}
	tracesQueryURL, tracesIngestURL, err := resolveSignalEndpoint("traces", opts.Traces)
	if err != nil {
		return nil, err
	}
	return &Backend{
		metricsQueryURL:  strings.TrimRight(opts.MetricsQueryURL, "/"),
		metricsIngestURL: strings.TrimRight(opts.MetricsIngestURL, "/"),
		metricsCluster:   opts.Metrics.Cluster,
		tenantAccountID:  opts.Metrics.TenantAccountID,
		logsQueryURL:     logsQueryURL,
		logsIngestURL:    logsIngestURL,
		tracesQueryURL:   tracesQueryURL,
		tracesIngestURL:  tracesIngestURL,
		client:           client,
	}, nil
}

func resolveSignalEndpoint(signal string, endpoint SignalEndpoint) (string, string, error) {
	queryURL := strings.TrimSpace(endpoint.QueryURL)
	if queryURL == "" {
		queryURL = strings.TrimSpace(endpoint.URL)
	}
	ingestURL := strings.TrimSpace(endpoint.IngestURL)
	if ingestURL == "" {
		ingestURL = strings.TrimSpace(endpoint.URL)
	}
	if err := validateURL(queryURL); err != nil {
		return "", "", fmt.Errorf("%s query URL: %w", signal, err)
	}
	if err := validateURL(ingestURL); err != nil {
		return "", "", fmt.Errorf("%s ingest URL: %w", signal, err)
	}
	return strings.TrimRight(queryURL, "/"), strings.TrimRight(ingestURL, "/"), nil
}

func (b *Backend) MetricsIngestEnabled() bool { return b.metricsIngestURL != "" }

func (b *Backend) MetricsClustered() bool { return b.metricsCluster }

func (b *Backend) LogsBase() string { return b.logsQueryURL }

func (b *Backend) LogsQueryBase() string { return b.logsQueryURL }

func (b *Backend) LogsIngestBase() string { return b.logsIngestURL }

func (b *Backend) TracesBase() string { return b.tracesQueryURL }

func (b *Backend) TracesQueryBase() string { return b.tracesQueryURL }

func (b *Backend) TracesIngestBase() string { return b.tracesIngestURL }

// TenantAccountID returns the effective Victoria account identifier across
// metrics cluster paths and VictoriaLogs/VictoriaTraces headers.
func (b *Backend) TenantAccountID() string {
	if b.tenantAccountID == "" {
		return "0"
	}
	return b.tenantAccountID
}

// ApplyTenantHeaders validates projectID fail-closed and writes the native
// VictoriaLogs/VictoriaTraces AccountID and ProjectID headers.
func (b *Backend) ApplyTenantHeaders(header http.Header, projectID int) error {
	if projectID <= 0 {
		return fmt.Errorf("%w: invalid project ID %d for tenant headers", ErrInvalidTenant, projectID)
	}
	header.Set("AccountID", b.TenantAccountID())
	header.Set("ProjectID", strconv.Itoa(projectID))
	return nil
}

// SetTenantHeaders applies the native VictoriaLogs/VictoriaTraces tenant
// boundary. The gateway strips incoming values before calling this method.
// Non-positive project IDs fail closed instead of silently landing in tenant 0.
func (b *Backend) SetTenantHeaders(header http.Header, projectID int) {
	if err := b.ApplyTenantHeaders(header, projectID); err != nil {
		panic(fmt.Sprintf("storage: invalid project ID %d for tenant headers", projectID))
	}
}

// MetricsIngestExtraLabel validates the project slug fail-closed and returns
// the trusted extra_label parameter value for OTLP metrics ingestion.
func (b *Backend) MetricsIngestExtraLabel(projectSlug string) (string, error) {
	if projectSlug == "" {
		return "", fmt.Errorf("%w: project slug is empty", ErrInvalidTenant)
	}
	return "project_id=" + projectSlug, nil
}

// ApplyMetricsQueryIsolation strips client-supplied isolation parameters and
// enforces project scoping using VictoriaMetrics extra_filters[].
func (b *Backend) ApplyMetricsQueryIsolation(values url.Values, projectSlug string) error {
	// VictoriaMetrics v1.153+ ignores empty extra_label/extra_filters values
	// instead of rejecting them, so an empty project would silently become a
	// cross-project query. Refuse it here.
	if projectSlug == "" {
		return fmt.Errorf("%w: project slug is empty", ErrInvalidTenant)
	}
	StripReservedMetricsParams(values)
	values.Set("extra_filters[]", fmt.Sprintf(`{project_id=%q}`, projectSlug))
	return nil
}

// StripReservedMetricsParams removes client-supplied isolation parameters so
// callers cannot inject arbitrary VictoriaMetrics filters or labels.
func StripReservedMetricsParams(values url.Values) {
	values.Del("extra_filters")
	values.Del("extra_filters[]")
	values.Del("extra_label")
}

// MetricsQueryBase returns the Prometheus API base. Cluster mode uses one
// platform-level VM account; project isolation remains enforced by labels.
func (b *Backend) MetricsQueryBase() string {
	if !b.metricsCluster {
		return b.metricsQueryURL
	}
	return b.metricsQueryURL + "/select/" + b.tenantAccountID + "/prometheus"
}

// MetricsIngestBase returns the tenant-scoped vminsert base. Callers append a
// protocol suffix such as /opentelemetry/v1/metrics.
func (b *Backend) MetricsIngestBase() string {
	if !b.metricsCluster {
		return b.metricsIngestURL
	}
	return b.metricsIngestURL + "/insert/" + b.tenantAccountID
}

// PrometheusRemoteWriteBase returns the base URL consumed by vmagent. Cluster
// mode needs VictoriaMetrics' tenant-scoped Prometheus compatibility prefix.
func (b *Backend) PrometheusRemoteWriteBase() string {
	if b.metricsCluster && b.metricsIngestURL != "" {
		return b.MetricsIngestBase() + "/prometheus"
	}
	return b.metricsIngestURL
}

func validateURL(raw string) error {
	if raw == "" {
		return errors.New("is required")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be an absolute http(s) URL")
	}
	return nil
}

func (b *Backend) Health(ctx context.Context) map[string]error {
	result := map[string]error{
		"metrics": b.probeHealth(ctx, b.metricsQueryURL),
		"logs":    b.probeHealth(ctx, b.logsQueryURL),
		"traces":  b.probeHealth(ctx, b.tracesQueryURL),
	}
	if b.metricsIngestURL != "" && (b.metricsCluster || b.metricsIngestURL != b.metricsQueryURL) {
		// Standalone or cluster deployments may split reads from writes (for example
		// vmselect vs. vminsert). Probe the ingest endpoint so a dead write path
		// cannot hide behind a healthy query service.
		result["metrics-ingest"] = b.probeHealth(ctx, b.metricsIngestURL)
	}
	if b.logsIngestURL != "" && b.logsIngestURL != b.logsQueryURL {
		result["logs-ingest"] = b.probeHealth(ctx, b.logsIngestURL)
	}
	if b.tracesIngestURL != "" && b.tracesIngestURL != b.tracesQueryURL {
		result["traces-ingest"] = b.probeHealth(ctx, b.tracesIngestURL)
	}
	return result
}

func (b *Backend) probeHealth(ctx context.Context, base string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("/health status=%d", resp.StatusCode)
}
