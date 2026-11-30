package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MetricLabel is one structured label pair attached to a written metric sample.
type MetricLabel struct {
	Name  string
	Value string
}

// MetricSample is one structured metric data point written through the storage
// boundary without coupling callers to backend-specific wire formats or paths.
type MetricSample struct {
	Name      string
	Labels    []MetricLabel
	Value     float64
	Timestamp time.Time
}

// WriteMetricSamples writes structured samples to VictoriaMetrics in Prometheus
// text exposition format on /api/v1/import/prometheus (with cluster prefix when
// clustered).
func WriteMetricSamples(
	ctx context.Context,
	backend SignalBackend,
	client *http.Client,
	samples []MetricSample,
) error {
	if len(samples) == 0 {
		return nil
	}
	if backend == nil || !backend.MetricsIngestEnabled() {
		return errors.New("metrics ingest is not configured")
	}
	if client == nil {
		client = http.DefaultClient
	}
	text, encodeErr := EncodePrometheusText(samples)
	if encodeErr != nil {
		return encodeErr
	}
	importPath := "/api/v1/import/prometheus"
	if backend.MetricsClustered() {
		importPath = "/prometheus" + importPath
	}
	target := strings.TrimRight(backend.MetricsIngestBase(), "/") + importPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(text))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("metrics ingest status %d", resp.StatusCode)
	}
	return nil
}

// EncodePrometheusText encodes structured samples into Prometheus text
// exposition format with strict metric/label name validation and spec-compliant
// label value escaping.
func EncodePrometheusText(samples []MetricSample) (string, error) {
	var b strings.Builder
	for i, sample := range samples {
		if err := validateMetricSample(sample); err != nil {
			return "", fmt.Errorf("sample[%d]: %w", i, err)
		}
		b.WriteString(sample.Name)
		if len(sample.Labels) > 0 {
			b.WriteByte('{')
			for idx, label := range sample.Labels {
				if idx > 0 {
					b.WriteByte(',')
				}
				b.WriteString(label.Name)
				b.WriteByte('=')
				b.WriteString(FormatPromLabelValue(label.Value))
			}
			b.WriteByte('}')
		}
		b.WriteByte(' ')
		b.WriteString(strconv.FormatFloat(sample.Value, 'g', -1, 64))
		b.WriteByte(' ')
		b.WriteString(strconv.FormatInt(sample.Timestamp.UTC().UnixMilli(), 10))
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// FormatPromLabelValue formats a Prometheus text exposition label value using
// only the three escapes allowed by the Prometheus exposition spec (\, ", \n),
// preventing Go-only strconv.Quote escapes (\t, \r, \x.., \u....) from causing
// VictoriaMetrics 400 rejections.
func FormatPromLabelValue(value string) string {
	valid := sanitizeMetricLabelValue(value)
	var b strings.Builder
	b.Grow(len(valid) + 2)
	b.WriteByte('"')
	for i := 0; i < len(valid); i++ {
		switch valid[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteByte(valid[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func sanitizeMetricLabelValue(value string) string {
	valid := strings.ToValidUTF8(value, "\ufffd")
	if !strings.ContainsRune(valid, '\r') {
		return valid
	}
	// Strip CR so it cannot split line-oriented exposition records.
	return strings.ReplaceAll(valid, "\r", "")
}

func validateMetricSample(sample MetricSample) error {
	if !validMetricName(sample.Name) {
		return fmt.Errorf("invalid metric name %q", sample.Name)
	}
	if math.IsNaN(sample.Value) || math.IsInf(sample.Value, 0) {
		return errors.New("metric value must be finite")
	}
	if sample.Timestamp.IsZero() {
		return errors.New("metric timestamp is required")
	}
	for _, label := range sample.Labels {
		if !validMetricLabelName(label.Name) {
			return fmt.Errorf("invalid label name %q", label.Name)
		}
	}
	return nil
}

func validMetricName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isLetter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 {
			if !isLetter && ch != '_' && ch != ':' {
				return false
			}
			continue
		}
		if !isLetter && !isDigit && ch != '_' && ch != ':' {
			return false
		}
	}
	return true
}

func validMetricLabelName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		isLetter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 {
			if !isLetter && ch != '_' {
				return false
			}
			continue
		}
		if !isLetter && !isDigit && ch != '_' {
			return false
		}
	}
	return true
}
