// Package selfmetrics provides a zero-dependency, lock-free, fixed-cardinality
// Prometheus text format 0.0.4 metrics registry for the lazy-observe gateway
// and OTLP/gRPC server.
package selfmetrics

import (
	"io"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// ContentType is the Prometheus text exposition format 0.0.4 media type.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// Surface is the bounded HTTP routing surface label enum.
type Surface uint8

const (
	SurfaceAdmin Surface = iota
	SurfaceIngest
	SurfaceMetrics
	SurfacePublic
	SurfaceQuery
	surfaceCount
)

var surfaceLabels = [surfaceCount]string{
	SurfaceAdmin:   "admin",
	SurfaceIngest:  "ingest",
	SurfaceMetrics: "metrics",
	SurfacePublic:  "public",
	SurfaceQuery:   "query",
}

// String returns the canonical low-cardinality label value for s.
func (s Surface) String() string {
	if s < surfaceCount {
		return surfaceLabels[s]
	}
	return "public"
}

type statusClass uint8

const (
	status2xx statusClass = iota
	status3xx
	status4xx
	status5xx
	statusClassCount
)

var statusClassLabels = [statusClassCount]string{
	status2xx: "2xx",
	status3xx: "3xx",
	status4xx: "4xx",
	status5xx: "5xx",
}

func classifyHTTPStatus(code int) statusClass {
	switch {
	case code >= 500:
		return status5xx
	case code >= 400:
		return status4xx
	case code >= 300:
		return status3xx
	default:
		return status2xx
	}
}

// Protocol is the bounded telemetry ingest transport protocol label enum.
type Protocol uint8

const (
	ProtocolGRPC Protocol = iota
	ProtocolHTTP
	protocolCount
)

var protocolLabels = [protocolCount]string{
	ProtocolGRPC: "grpc",
	ProtocolHTTP: "http",
}

// Signal is the bounded telemetry ingest signal label enum.
type Signal uint8

const (
	SignalDiagnostics Signal = iota
	SignalErrors
	SignalLogs
	SignalMetrics
	SignalProfiles
	SignalReplay
	SignalTraces
	SignalVitals
	signalCount
)

var signalLabels = [signalCount]string{
	SignalDiagnostics: "diagnostics",
	SignalErrors:      "errors",
	SignalLogs:        "logs",
	SignalMetrics:     "metrics",
	SignalProfiles:    "profiles",
	SignalReplay:      "replay",
	SignalTraces:      "traces",
	SignalVitals:      "vitals",
}

// Outcome is the bounded telemetry ingest outcome label enum.
type Outcome uint8

const (
	OutcomeAccepted Outcome = iota
	OutcomeRateLimited
	OutcomeRejected
	OutcomeUpstreamError
	outcomeCount
)

var outcomeLabels = [outcomeCount]string{
	OutcomeAccepted:      "accepted",
	OutcomeRateLimited:   "rate_limited",
	OutcomeRejected:      "rejected",
	OutcomeUpstreamError: "upstream_error",
}

// ScrapeEgressBlockReason is the bounded label enum for scrape egress proxy blocks.
type ScrapeEgressBlockReason uint8

const (
	ScrapeEgressBlockCapacityGlobal ScrapeEgressBlockReason = iota
	ScrapeEgressBlockCapacityProject
	ScrapeEgressBlockCapacityTarget
	ScrapeEgressBlockInvalidTarget
	ScrapeEgressBlockPolicy
	ScrapeEgressBlockUnauthorized
	scrapeEgressBlockReasonCount
)

var scrapeEgressBlockReasonLabels = [scrapeEgressBlockReasonCount]string{
	ScrapeEgressBlockCapacityGlobal:  "capacity_global",
	ScrapeEgressBlockCapacityProject: "capacity_project",
	ScrapeEgressBlockCapacityTarget:  "capacity_target",
	ScrapeEgressBlockInvalidTarget:   "invalid_target",
	ScrapeEgressBlockPolicy:          "policy",
	ScrapeEgressBlockUnauthorized:    "unauthorized",
}

// AuthCacheKind is the bounded auth-cache partition label enum.
type AuthCacheKind uint8

const (
	AuthCacheProjectAccess AuthCacheKind = iota
	AuthCacheSession
	AuthCacheUserToken
	authCacheKindCount
)

var authCacheKindLabels = [authCacheKindCount]string{
	AuthCacheProjectAccess: "project_access",
	AuthCacheSession:       "session",
	AuthCacheUserToken:     "user_token",
}

// AuthCacheOutcome is the bounded auth-cache lookup outcome label enum.
type AuthCacheOutcome uint8

const (
	AuthCacheBypass AuthCacheOutcome = iota
	AuthCacheHit
	AuthCacheMiss
	authCacheOutcomeCount
)

var authCacheOutcomeLabels = [authCacheOutcomeCount]string{
	AuthCacheBypass: "bypass",
	AuthCacheHit:    "hit",
	AuthCacheMiss:   "miss",
}

var validProtocolSignals = [protocolCount][]Signal{
	ProtocolGRPC: {SignalLogs, SignalMetrics, SignalTraces},
	ProtocolHTTP: {
		SignalDiagnostics,
		SignalErrors,
		SignalLogs,
		SignalMetrics,
		SignalProfiles,
		SignalReplay,
		SignalTraces,
		SignalVitals,
	},
}

var durationBucketBounds = [...]float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

var durationBucketLabels = [...]string{
	"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10",
}

type atomicHistogram struct {
	buckets  [len(durationBucketBounds)]atomic.Uint64
	count    atomic.Uint64
	sumNanos atomic.Uint64
}

func (h *atomicHistogram) observe(d time.Duration) {
	if d < 0 {
		d = 0
	}
	secs := d.Seconds()
	for i, bound := range durationBucketBounds {
		if secs <= bound {
			h.buckets[i].Add(1)
			break
		}
	}
	h.sumNanos.Add(uint64(d.Nanoseconds()))
	h.count.Add(1)
}

// Config configures a Registry.
type Config struct {
	Version   string
	Commit    string
	StartedAt time.Time
	Now       func() time.Time
}

// Registry stores all self-observability metrics using fixed-size atomic arrays
// and renders them deterministically in Prometheus text exposition format 0.0.4.
type Registry struct {
	version   string
	commit    string
	startedAt time.Time
	now       func() time.Time

	httpRequests          [surfaceCount][statusClassCount]atomic.Uint64
	httpDurations         [surfaceCount]atomicHistogram
	ingestRequests        [protocolCount][signalCount][outcomeCount]atomic.Uint64
	ingestRateLimits      [protocolCount][signalCount]atomic.Uint64
	authCacheLookups      [authCacheKindCount][authCacheOutcomeCount]atomic.Uint64
	authCacheInvalidation atomic.Uint64
	grpcInFlight          atomic.Int64
	scrapeEgressBlocked   [scrapeEgressBlockReasonCount]atomic.Uint64
}

// New constructs a Registry with static build metadata and clock settings.
func New(cfg Config) *Registry {
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = "dev"
	}
	commit := strings.TrimSpace(cfg.Commit)
	if commit == "" {
		commit = "none"
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	startedAt := cfg.StartedAt
	if startedAt.IsZero() {
		startedAt = nowFn()
	}
	return &Registry{
		version:   version,
		commit:    commit,
		startedAt: startedAt,
		now:       nowFn,
	}
}

// ObserveHTTP records one completed HTTP request's status class and duration.
func (r *Registry) ObserveHTTP(surface Surface, statusCode int, duration time.Duration) {
	if r == nil {
		return
	}
	if surface >= surfaceCount {
		surface = SurfacePublic
	}
	class := classifyHTTPStatus(statusCode)
	r.httpRequests[surface][class].Add(1)
	r.httpDurations[surface].observe(duration)
}

// ObserveIngest records one telemetry ingest attempt outcome. When outcome is
// OutcomeRateLimited, it also increments lazy_observe_ingest_rate_limited_total.
func (r *Registry) ObserveIngest(protocol Protocol, signal Signal, outcome Outcome) {
	if r == nil || protocol >= protocolCount || signal >= signalCount || outcome >= outcomeCount {
		return
	}
	r.ingestRequests[protocol][signal][outcome].Add(1)
	if outcome == OutcomeRateLimited {
		r.ingestRateLimits[protocol][signal].Add(1)
	}
}

// IncGRPCInFlight increments the in-flight OTLP/gRPC request gauge.
func (r *Registry) IncGRPCInFlight() {
	if r == nil {
		return
	}
	r.grpcInFlight.Add(1)
}

// DecGRPCInFlight decrements the in-flight OTLP/gRPC request gauge.
func (r *Registry) DecGRPCInFlight() {
	if r == nil {
		return
	}
	r.grpcInFlight.Add(-1)
}

// ObserveScrapeEgressBlocked records one request refused by the local scrape egress proxy.
func (r *Registry) ObserveScrapeEgressBlocked(reason ScrapeEgressBlockReason) {
	if r == nil || reason >= scrapeEgressBlockReasonCount {
		return
	}
	r.scrapeEgressBlocked[reason].Add(1)
}

// ObserveAuthCacheLookup records one auth/RBAC local cache lookup outcome.
func (r *Registry) ObserveAuthCacheLookup(kind AuthCacheKind, outcome AuthCacheOutcome) {
	if r == nil || kind >= authCacheKindCount || outcome >= authCacheOutcomeCount {
		return
	}
	r.authCacheLookups[kind][outcome].Add(1)
}

// ObserveAuthCacheInvalidation records one auth/RBAC local cache invalidation.
func (r *Registry) ObserveAuthCacheInvalidation() {
	if r == nil {
		return
	}
	r.authCacheInvalidation.Add(1)
}

// WritePrometheus writes all registered metrics in deterministic, sorted
// Prometheus Text Exposition Format 0.0.4.
func (r *Registry) WritePrometheus(w io.Writer) error {
	if r == nil {
		return nil
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	var b strings.Builder
	b.Grow(8192)

	// Go runtime metrics (alphabetical).
	writeMetricHeader(&b, "go_gc_completed_cycles_total", "Total number of completed GC cycles.", "counter")
	b.WriteString("go_gc_completed_cycles_total ")
	b.WriteString(strconv.FormatUint(uint64(ms.NumGC), 10))
	b.WriteByte('\n')

	writeMetricHeader(&b, "go_goroutines", "Number of goroutines that currently exist.", "gauge")
	b.WriteString("go_goroutines ")
	b.WriteString(strconv.Itoa(runtime.NumGoroutine()))
	b.WriteByte('\n')

	writeMetricHeader(&b, "go_memstats_alloc_bytes", "Number of bytes allocated in heap and currently in use.", "gauge")
	b.WriteString("go_memstats_alloc_bytes ")
	b.WriteString(strconv.FormatUint(ms.Alloc, 10))
	b.WriteByte('\n')

	writeMetricHeader(&b, "go_memstats_heap_inuse_bytes", "Number of heap bytes that are in use.", "gauge")
	b.WriteString("go_memstats_heap_inuse_bytes ")
	b.WriteString(strconv.FormatUint(ms.HeapInuse, 10))
	b.WriteByte('\n')

	writeMetricHeader(&b, "go_memstats_sys_bytes", "Number of bytes obtained from system.", "gauge")
	b.WriteString("go_memstats_sys_bytes ")
	b.WriteString(strconv.FormatUint(ms.Sys, 10))
	b.WriteByte('\n')

	// lazy_observe_auth_cache_invalidations_total
	writeMetricHeader(
		&b,
		"lazy_observe_auth_cache_invalidations_total",
		"Total number of local auth and RBAC cache invalidations.",
		"counter",
	)
	b.WriteString("lazy_observe_auth_cache_invalidations_total ")
	b.WriteString(strconv.FormatUint(r.authCacheInvalidation.Load(), 10))
	b.WriteByte('\n')

	// lazy_observe_auth_cache_lookups_total
	writeMetricHeader(
		&b,
		"lazy_observe_auth_cache_lookups_total",
		"Total number of local auth and RBAC cache lookups by cache partition and outcome.",
		"counter",
	)
	for k := AuthCacheKind(0); k < authCacheKindCount; k++ {
		for o := AuthCacheOutcome(0); o < authCacheOutcomeCount; o++ {
			b.WriteString(`lazy_observe_auth_cache_lookups_total{cache="`)
			b.WriteString(authCacheKindLabels[k])
			b.WriteString(`",outcome="`)
			b.WriteString(authCacheOutcomeLabels[o])
			b.WriteString(`"} `)
			b.WriteString(strconv.FormatUint(r.authCacheLookups[k][o].Load(), 10))
			b.WriteByte('\n')
		}
	}

	// lazy_observe_build_info
	writeMetricHeader(&b, "lazy_observe_build_info", "Build information for the lazy-observe server.", "gauge")
	b.WriteString(`lazy_observe_build_info{commit="`)
	b.WriteString(escapeLabelValue(r.commit))
	b.WriteString(`",version="`)
	b.WriteString(escapeLabelValue(r.version))
	b.WriteString(`"} 1`)
	b.WriteByte('\n')

	// lazy_observe_http_request_duration_seconds
	writeMetricHeader(
		&b,
		"lazy_observe_http_request_duration_seconds",
		"HTTP request duration in seconds by gateway surface.",
		"histogram",
	)
	for s := Surface(0); s < surfaceCount; s++ {
		label := surfaceLabels[s]
		h := &r.httpDurations[s]
		var cum uint64
		for i, le := range durationBucketLabels {
			cum += h.buckets[i].Load()
			b.WriteString(`lazy_observe_http_request_duration_seconds_bucket{surface="`)
			b.WriteString(label)
			b.WriteString(`",le="`)
			b.WriteString(le)
			b.WriteString(`"} `)
			b.WriteString(strconv.FormatUint(cum, 10))
			b.WriteByte('\n')
		}
		totalCount := h.count.Load()
		if totalCount < cum {
			totalCount = cum
		}
		b.WriteString(`lazy_observe_http_request_duration_seconds_bucket{surface="`)
		b.WriteString(label)
		b.WriteString(`",le="+Inf"} `)
		b.WriteString(strconv.FormatUint(totalCount, 10))
		b.WriteByte('\n')

		sumSeconds := float64(h.sumNanos.Load()) / float64(time.Second)
		b.WriteString(`lazy_observe_http_request_duration_seconds_sum{surface="`)
		b.WriteString(label)
		b.WriteString(`"} `)
		b.WriteString(strconv.FormatFloat(sumSeconds, 'g', -1, 64))
		b.WriteByte('\n')

		b.WriteString(`lazy_observe_http_request_duration_seconds_count{surface="`)
		b.WriteString(label)
		b.WriteString(`"} `)
		b.WriteString(strconv.FormatUint(totalCount, 10))
		b.WriteByte('\n')
	}

	// lazy_observe_http_requests_total
	writeMetricHeader(
		&b,
		"lazy_observe_http_requests_total",
		"Total number of HTTP requests handled by the gateway.",
		"counter",
	)
	for s := Surface(0); s < surfaceCount; s++ {
		for sc := statusClass(0); sc < statusClassCount; sc++ {
			b.WriteString(`lazy_observe_http_requests_total{status_class="`)
			b.WriteString(statusClassLabels[sc])
			b.WriteString(`",surface="`)
			b.WriteString(surfaceLabels[s])
			b.WriteString(`"} `)
			b.WriteString(strconv.FormatUint(r.httpRequests[s][sc].Load(), 10))
			b.WriteByte('\n')
		}
	}

	// lazy_observe_ingest_rate_limited_total
	writeMetricHeader(
		&b,
		"lazy_observe_ingest_rate_limited_total",
		"Total number of telemetry ingest requests rejected by rate limiting.",
		"counter",
	)
	for p := Protocol(0); p < protocolCount; p++ {
		for _, sig := range validProtocolSignals[p] {
			b.WriteString(`lazy_observe_ingest_rate_limited_total{protocol="`)
			b.WriteString(protocolLabels[p])
			b.WriteString(`",signal="`)
			b.WriteString(signalLabels[sig])
			b.WriteString(`"} `)
			b.WriteString(strconv.FormatUint(r.ingestRateLimits[p][sig].Load(), 10))
			b.WriteByte('\n')
		}
	}

	// lazy_observe_ingest_requests_total
	writeMetricHeader(
		&b,
		"lazy_observe_ingest_requests_total",
		"Total number of telemetry ingest requests by protocol, signal, and outcome.",
		"counter",
	)
	for p := Protocol(0); p < protocolCount; p++ {
		for _, sig := range validProtocolSignals[p] {
			for o := Outcome(0); o < outcomeCount; o++ {
				b.WriteString(`lazy_observe_ingest_requests_total{outcome="`)
				b.WriteString(outcomeLabels[o])
				b.WriteString(`",protocol="`)
				b.WriteString(protocolLabels[p])
				b.WriteString(`",signal="`)
				b.WriteString(signalLabels[sig])
				b.WriteString(`"} `)
				b.WriteString(strconv.FormatUint(r.ingestRequests[p][sig][o].Load(), 10))
				b.WriteByte('\n')
			}
		}
	}

	// lazy_observe_otlp_grpc_in_flight_requests
	writeMetricHeader(
		&b,
		"lazy_observe_otlp_grpc_in_flight_requests",
		"Number of OTLP/gRPC ingest requests currently in flight.",
		"gauge",
	)
	inFlight := r.grpcInFlight.Load()
	if inFlight < 0 {
		inFlight = 0
	}
	b.WriteString("lazy_observe_otlp_grpc_in_flight_requests ")
	b.WriteString(strconv.FormatInt(inFlight, 10))
	b.WriteByte('\n')

	// lazy_observe_process_uptime_seconds
	writeMetricHeader(
		&b,
		"lazy_observe_process_uptime_seconds",
		"Elapsed process uptime in seconds.",
		"gauge",
	)
	uptime := r.now().Sub(r.startedAt).Seconds()
	if uptime < 0 {
		uptime = 0
	}
	b.WriteString("lazy_observe_process_uptime_seconds ")
	b.WriteString(strconv.FormatFloat(uptime, 'g', -1, 64))
	b.WriteByte('\n')

	// lazy_observe_scrape_egress_blocked_total
	writeMetricHeader(
		&b,
		"lazy_observe_scrape_egress_blocked_total",
		"Total number of scrape egress proxy requests refused by reason.",
		"counter",
	)
	for reason := ScrapeEgressBlockReason(0); reason < scrapeEgressBlockReasonCount; reason++ {
		b.WriteString(`lazy_observe_scrape_egress_blocked_total{reason="`)
		b.WriteString(scrapeEgressBlockReasonLabels[reason])
		b.WriteString(`"} `)
		b.WriteString(strconv.FormatUint(r.scrapeEgressBlocked[reason].Load(), 10))
		b.WriteByte('\n')
	}

	_, err := io.WriteString(w, b.String())
	return err
}

func writeMetricHeader(b *strings.Builder, name, help, metricType string) {
	b.WriteString("# HELP ")
	b.WriteString(name)
	b.WriteByte(' ')
	b.WriteString(help)
	b.WriteByte('\n')
	b.WriteString("# TYPE ")
	b.WriteString(name)
	b.WriteByte(' ')
	b.WriteString(metricType)
	b.WriteByte('\n')
}

var promLabelReplacer = strings.NewReplacer(
	`\`, `\\`,
	`"`, `\"`,
	"\n", `\n`,
)

// escapeLabelValue encodes a Prometheus 0.0.4 label value using only the three
// escape sequences permitted by the exposition format (\\, \", \n) after
// replacing invalid UTF-8 sequences.
func escapeLabelValue(raw string) string {
	return promLabelReplacer.Replace(strings.ToValidUTF8(raw, "\ufffd"))
}
