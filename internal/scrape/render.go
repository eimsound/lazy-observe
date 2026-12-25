package scrape

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"gopkg.in/yaml.v3"
)

const (
	emptyScrapeConfigYAML = "scrape_configs: []\n"
	envTemplatePrefix     = "%{"
)

func containsEnvTemplate(s string) bool {
	return strings.Contains(s, envTemplatePrefix)
}

func queryContainsEnvTemplate(values url.Values) bool {
	for k, vals := range values {
		if containsEnvTemplate(k) {
			return true
		}
		for _, v := range vals {
			if containsEnvTemplate(v) {
				return true
			}
		}
	}
	return false
}

// ErrProxyRequired is returned when enabled scrape targets are rendered without
// egress proxy settings, preventing accidental fail-open direct scraping.
var ErrProxyRequired = errors.New("scrape egress proxy settings are required to render enabled targets")

type vmagentConfig struct {
	ScrapeConfigs []scrapeConfig `yaml:"scrape_configs"`
}

type proxyBasicAuthConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type scrapeConfig struct {
	JobName          string                `yaml:"job_name"`
	ScrapeInterval   string                `yaml:"scrape_interval"`
	ScrapeTimeout    string                `yaml:"scrape_timeout"`
	FollowRedirects  bool                  `yaml:"follow_redirects"`
	DisableKeepAlive bool                  `yaml:"disable_keepalive"`
	SampleLimit      int                   `yaml:"sample_limit"`
	LabelLimit       int                   `yaml:"label_limit"`
	ProxyURL         string                `yaml:"proxy_url,omitempty"`
	ProxyBasicAuth   *proxyBasicAuthConfig `yaml:"proxy_basic_auth,omitempty"`
	Scheme           string                `yaml:"scheme"`
	MetricsPath      string                `yaml:"metrics_path"`
	Params           map[string][]string   `yaml:"params,omitempty"`
	StaticConfigs    []staticConfig        `yaml:"static_configs"`
}

type staticConfig struct {
	Targets []string          `yaml:"targets"`
	Labels  map[string]string `yaml:"labels"`
}

// JobName returns the deterministic vmagent scrape job name for a target.
func JobName(t meta.ScrapeTargetView) string { return fmt.Sprintf("scrape-%d", t.ID) }

// RenderWithProxy deterministically renders enabled scrape targets with the
// given local egress proxy settings attached to every job. Corrupt target rows
// are skipped and disallowed labels are dropped so a single malformed record
// cannot poison global scraping.
func RenderWithProxy(targets []meta.ScrapeTargetView, proxy ProxySettings) ([]byte, error) {
	return renderTargets(targets, proxy, nil)
}

func renderTargets(targets []meta.ScrapeTargetView, proxy ProxySettings, logger *slog.Logger) ([]byte, error) {
	if err := proxy.Validate(); err != nil {
		return nil, err
	}
	ordered := append([]meta.ScrapeTargetView(nil), targets...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].ID != ordered[j].ID {
			return ordered[i].ID < ordered[j].ID
		}
		if ordered[i].Project.Slug != ordered[j].Project.Slug {
			return ordered[i].Project.Slug < ordered[j].Project.Slug
		}
		return ordered[i].Name < ordered[j].Name
	})

	cfg := vmagentConfig{ScrapeConfigs: make([]scrapeConfig, 0, len(ordered))}
	for _, target := range ordered {
		if !target.Enabled {
			continue
		}
		if strings.TrimSpace(target.Project.Slug) == "" {
			if logger != nil {
				logger.Warn(
					"skipping scrape target without project slug while rendering config",
					"target_id",
					target.ID,
					"project_id",
					target.Project.ID,
				)
			}
			continue
		}
		if containsEnvTemplate(target.Project.Slug) {
			if logger != nil {
				logger.Warn(
					"skipping scrape target with disallowed placeholder in project slug while rendering config",
					"target_id",
					target.ID,
					"project_id",
					target.Project.ID,
				)
			}
			continue
		}
		proxyUsername := FormatProxyUsername(target.Project.ID, target.ID)
		if proxyUsername == "" {
			if logger != nil {
				logger.Warn(
					"skipping scrape target without valid project/target ids while rendering config",
					"target_id",
					target.ID,
					"project_id",
					target.Project.ID,
				)
			}
			continue
		}
		u, _, err := parseTargetURL(target.URL)
		if err != nil {
			if logger != nil {
				logger.Warn(
					"skipping invalid scrape target URL while rendering config",
					"target_id",
					target.ID,
					"project_id",
					target.Project.ID,
					"error",
					err,
				)
			}
			continue
		}
		intervalLiteral, intervalDur, err := normalizeInterval(target.Interval)
		if err != nil {
			if logger != nil {
				logger.Warn(
					"skipping scrape target with invalid interval while rendering config",
					"target_id",
					target.ID,
					"project_id",
					target.Project.ID,
					"error",
					err,
				)
			}
			continue
		}
		labels := make(map[string]string, len(target.Labels)+2)
		keys := make([]string, 0, len(target.Labels))
		for k := range target.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if containsEnvTemplate(k) || !isAllowedCustomLabelName(k) || len(target.Labels[k]) > maxLabelValueLen ||
				strings.ContainsAny(target.Labels[k], "\r\n\x00") || containsEnvTemplate(target.Labels[k]) {
				if logger != nil {
					logger.Warn(
						"dropping disallowed scrape target label while rendering config",
						"target_id",
						target.ID,
						"project_id",
						target.Project.ID,
					)
				}
				continue
			}
			labels[k] = target.Labels[k]
		}
		job := JobName(target)
		labels["project_id"], labels["scrape_job"] = target.Project.Slug, job
		params := make(map[string][]string, len(u.Query()))
		for k, values := range u.Query() {
			params[k] = values
		}
		if containsEnvTemplate(u.Host) || containsEnvTemplate(u.Path) || queryContainsEnvTemplate(params) {
			if logger != nil {
				logger.Warn(
					"skipping scrape target with disallowed placeholder while rendering config",
					"target_id",
					target.ID,
					"project_id",
					target.Project.ID,
				)
			}
			continue
		}
		var proxyAuth *proxyBasicAuthConfig
		if !proxy.IsZero() {
			proxyAuth = &proxyBasicAuthConfig{
				Username: proxyUsername,
				Password: proxy.Password,
			}
		}
		cfg.ScrapeConfigs = append(
			cfg.ScrapeConfigs,
			scrapeConfig{
				JobName:          job,
				ScrapeInterval:   intervalLiteral,
				ScrapeTimeout:    scrapeTimeoutForInterval(intervalDur),
				FollowRedirects:  false,
				DisableKeepAlive: !proxy.IsZero(),
				SampleLimit:      defaultSampleLimit,
				LabelLimit:       defaultLabelLimit,
				ProxyURL:         proxy.URL,
				ProxyBasicAuth:   proxyAuth,
				Scheme:           u.Scheme,
				MetricsPath:      u.Path,
				Params:           params,
				StaticConfigs:    []staticConfig{{Targets: []string{u.Host}, Labels: labels}},
			},
		)
	}
	if len(cfg.ScrapeConfigs) > 0 && proxy.IsZero() {
		return nil, ErrProxyRequired
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	if bytes.Contains(out, []byte(envTemplatePrefix)) {
		return nil, errors.New("rendered scrape config contains disallowed environment variable placeholder")
	}
	return out, nil
}

// WriteConfigWithProxy renders enabled scrape targets with egress proxy
// settings to path atomically with owner-only (0600) file permissions.
func WriteConfigWithProxy(
	ctx context.Context,
	store *meta.Store,
	path string,
	proxy ProxySettings,
	logger *slog.Logger,
) error {
	data, err := renderConfigWithProxy(ctx, store, proxy, logger)
	if err != nil {
		return err
	}
	return writeAtomicFile(path, data)
}

func WriteEmptyConfig(path string) error {
	return writeAtomicFile(path, []byte(emptyScrapeConfigYAML))
}

func renderConfigWithProxy(
	ctx context.Context,
	store *meta.Store,
	proxy ProxySettings,
	logger *slog.Logger,
) ([]byte, error) {
	if logger == nil {
		logger = slog.Default()
	}
	targets, err := store.ScrapeConfigSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return renderTargets(targets, proxy, logger)
}

func writeAtomicFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, ".scrape-*.yml.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func validateLabels(labels map[string]string) error {
	if len(labels) > maxCustomLabelsPerTarget {
		return fmt.Errorf("%w: at most %d custom labels are allowed", ErrInvalidTarget, maxCustomLabelsPerTarget)
	}
	for key, val := range labels {
		if containsEnvTemplate(key) || !isAllowedCustomLabelName(key) {
			return fmt.Errorf("%w: invalid or reserved label %q", ErrInvalidTarget, key)
		}
		if len(val) > maxLabelValueLen {
			return fmt.Errorf("%w: label %q value exceeds %d bytes", ErrInvalidTarget, key, maxLabelValueLen)
		}
		if strings.ContainsAny(val, "\r\n\x00") {
			return fmt.Errorf("%w: label %q value contains control characters", ErrInvalidTarget, key)
		}
		if containsEnvTemplate(val) {
			return fmt.Errorf(
				"%w: label %q value must not contain '%%{' environment variable placeholder syntax",
				ErrInvalidTarget,
				key,
			)
		}
	}
	return nil
}

func isAllowedCustomLabelName(key string) bool {
	if key == "" || len(key) > maxLabelNameLen {
		return false
	}
	if strings.HasPrefix(key, "__") {
		return false
	}
	switch key {
	case "project_id", "scrape_job", "job", "instance":
		return false
	}
	return validLabelNamePattern.MatchString(key)
}

func normalizeInterval(raw string) (string, time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return formatPrometheusDuration(defaultScrapeInterval), defaultScrapeInterval, nil
	}
	if trimmed != raw || strings.HasPrefix(trimmed, "+") || strings.HasPrefix(trimmed, "-") {
		return "", 0, errors.New("interval must be a positive Prometheus duration (e.g. 15s, 1m)")
	}
	matches := promDurationPattern.FindStringSubmatch(trimmed)
	if matches == nil || (matches[1] == "" && matches[2] == "" && matches[3] == "") {
		return "", 0, errors.New("interval must use whole h/m/s Prometheus duration units (e.g. 15s, 1m)")
	}
	var total time.Duration
	if matches[1] != "" {
		hours, err := strconv.ParseInt(matches[1], 10, 64)
		if err != nil || hours > 24 {
			return "", 0, errors.New("interval must be between 1s and 1h")
		}
		total += time.Duration(hours) * time.Hour
	}
	if matches[2] != "" {
		minutes, err := strconv.ParseInt(matches[2], 10, 64)
		if err != nil || minutes > 1440 {
			return "", 0, errors.New("interval must be between 1s and 1h")
		}
		total += time.Duration(minutes) * time.Minute
	}
	if matches[3] != "" {
		seconds, err := strconv.ParseInt(matches[3], 10, 64)
		if err != nil || seconds > 86400 {
			return "", 0, errors.New("interval must be between 1s and 1h")
		}
		total += time.Duration(seconds) * time.Second
	}
	if total < minScrapeInterval || total > maxScrapeInterval {
		return "", 0, errors.New("interval must be between 1s and 1h")
	}
	return formatPrometheusDuration(total), total, nil
}

func formatPrometheusDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		return strconv.FormatInt(int64(d/time.Hour), 10) + "h"
	}
	if d%time.Minute == 0 {
		return strconv.FormatInt(int64(d/time.Minute), 10) + "m"
	}
	return strconv.FormatInt(int64(d/time.Second), 10) + "s"
}

func scrapeTimeoutForInterval(interval time.Duration) string {
	timeout := defaultMaxScrapeTimeout
	if interval < timeout {
		timeout = interval
	}
	if timeout < minScrapeInterval {
		timeout = minScrapeInterval
	}
	return formatPrometheusDuration(timeout)
}

func parseTargetURL(raw string) (*url.URL, int, error) {
	trimmed := strings.TrimSpace(raw)
	if containsEnvTemplate(trimmed) {
		return nil, 0, errors.New("url must not contain '%{' environment variable placeholder syntax")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, 0, errors.New("invalid url")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Opaque != "" || u.Hostname() == "" || u.User != nil ||
		u.Fragment != "" {
		return nil, 0, errors.New("url must be http(s)://host:port/metrics")
	}
	if hasIPZone(u.Hostname()) {
		return nil, 0, errors.New("IPv6 zone identifiers are not allowed")
	}
	rawPort := u.Port()
	if rawPort == "" {
		return nil, 0, errors.New("explicit port is required")
	}
	port, canonicalPort, err := outbound.NormalizePort(rawPort)
	if err != nil {
		return nil, 0, err
	}
	u.Scheme = scheme
	u.Host = net.JoinHostPort(u.Hostname(), canonicalPort)
	if u.Path == "" {
		u.Path = "/metrics"
	}
	if containsEnvTemplate(u.Host) || containsEnvTemplate(u.Path) || queryContainsEnvTemplate(u.Query()) {
		return nil, 0, errors.New("url must not contain '%{' environment variable placeholder syntax")
	}
	return u, port, nil
}

func hasIPZone(host string) bool {
	if strings.Contains(host, "%") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() != ""
}
