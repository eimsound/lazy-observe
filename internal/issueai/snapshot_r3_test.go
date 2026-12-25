package issueai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/errortrack"
)

type warnCountingHandler struct {
	slog.Handler
	warnCount *atomic.Int64
}

func newWarnCountingLogger(buf *bytes.Buffer) (*slog.Logger, *atomic.Int64) {
	count := &atomic.Int64{}
	return slog.New(&warnCountingHandler{
		Handler:   slog.NewTextHandler(buf, nil),
		warnCount: count,
	}), count
}

func (h *warnCountingHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		h.warnCount.Add(1)
	}
	return h.Handler.Handle(ctx, r)
}

func (h *warnCountingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &warnCountingHandler{Handler: h.Handler.WithAttrs(attrs), warnCount: h.warnCount}
}

func (h *warnCountingHandler) WithGroup(name string) slog.Handler {
	return &warnCountingHandler{Handler: h.Handler.WithGroup(name), warnCount: h.warnCount}
}

func testMetricTimestampMillis(v any) (int64, bool) {
	switch raw := v.(type) {
	case time.Time:
		return raw.UTC().UnixMilli(), true
	case json.Number:
		f, err := strconv.ParseFloat(raw.String(), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return int64(math.Round(f * 1000)), true
	case float64:
		if math.IsNaN(raw) || math.IsInf(raw, 0) {
			return 0, false
		}
		return int64(math.Round(raw * 1000)), true
	case int64:
		return raw * 1000, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return int64(math.Round(f * 1000)), true
	default:
		return 0, false
	}
}

func TestSnapshotParseMetricTimestampMillisecondPrecision(t *testing.T) {
	validCases := []struct {
		name  string
		input any
		want  time.Time
	}{
		{"json_number_123", json.Number("1797811148.123"), time.Unix(1797811148, 123_000_000).UTC()},
		{"float64_123", float64(1797811148.123), time.Unix(1797811148, 123_000_000).UTC()},
		{"string_123", "1797811148.123", time.Unix(1797811148, 123_000_000).UTC()},
		{"json_number_001", json.Number("1797811148.001"), time.Unix(1797811148, 1_000_000).UTC()},
		{"float64_001", float64(1797811148.001), time.Unix(1797811148, 1_000_000).UTC()},
		{"json_number_999", json.Number("1797811148.999"), time.Unix(1797811148, 999_000_000).UTC()},
		{"float64_999", float64(1797811148.999), time.Unix(1797811148, 999_000_000).UTC()},
		{"subsecond_001", json.Number("0.001"), time.Unix(0, 1_000_000).UTC()},
		{"whole_second", json.Number("1797811148"), time.Unix(1797811148, 0).UTC()},
		{"json_number_ieee754_under_round", json.Number("2194857946.002"), time.Unix(2194857946, 2_000_000).UTC()},
		{"json_number_subms_round_up", json.Number("1797811148.1236"), time.Unix(1797811148, 124_000_000).UTC()},
		{"max_accepted", float64(maxMetricUnixTimestampSeconds), time.Unix(maxMetricUnixTimestampSeconds, 0).UTC()},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseMetricTimestamp(tc.input)
			if !ok {
				t.Fatalf("parseMetricTimestamp(%v) returned ok=false, want true", tc.input)
			}
			if !got.Equal(tc.want) || got.Nanosecond() != tc.want.Nanosecond() {
				t.Fatalf("parseMetricTimestamp(%v) = %s, want exact %s",
					tc.input, got.Format(time.RFC3339Nano), tc.want.Format(time.RFC3339Nano))
			}
		})
	}

	invalidCases := []struct {
		name  string
		input any
	}{
		{"above_cap", float64(maxMetricUnixTimestampSeconds) + 1},
		{"above_cap_json", json.Number("10000000000001")},
		{"nan", math.NaN()},
		{"pos_inf", math.Inf(1)},
		{"neg_inf", math.Inf(-1)},
		{"negative_ms", json.Number("-0.001")},
		{"negative_int", float64(-1)},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if got, ok := parseMetricTimestamp(tc.input); ok {
				t.Fatalf("parseMetricTimestamp(%v) = %s, want ok=false", tc.input, got.Format(time.RFC3339Nano))
			}
		})
	}
}

func TestSnapshotMetricCutoffMillisecondPrecision(t *testing.T) {
	forEachSnapshotDialect(t, func(t *testing.T, env snapshotDialectEnv) {
		ctx := context.Background()
		zeroWait := time.Duration(0)

		// 1. Millisecond-aligned cutoff (1797811148.123, matching SQLite and real
		// VictoriaMetrics reproduction). Test both query+post-filter and
		// post-filter-only modes so both the query end clamp and exact timestamp
		// conversion are independently exercised.
		msCutoff := time.Unix(1797811148, 123_000_000).UTC()
		for _, ignoreEnd := range []bool{false, true} {
			mode := "query_and_post_filter"
			if ignoreEnd {
				mode = "post_filter_only"
			}
			t.Run("ms_cutoff/"+mode, func(t *testing.T) {
				clock := newSnapshotAtomicClock(msCutoff)
				fp := "fp-met-ms-" + mode
				proj, _, claim := createIssueAndClaimJob(
					t, env, clock, "met-ms-"+mode, fp, "MetricMsErr",
					testDefaultContextBudgetBytes, "idem-met-ms-"+mode, "agent-met-ms",
				)
				if !claim.Job.ContextCutoffAt.Equal(msCutoff) {
					t.Fatalf("cutoff=%s want=%s", claim.Job.ContextCutoffAt.Format(time.RFC3339Nano),
						msCutoff.Format(time.RFC3339Nano))
				}

				backend := newSnapshotTestBackend()
				backend.ignoreQueryEnd = ignoreEnd
				querier, writer := newTestStorageQuerierAndWriter(t, backend)

				writeSingleEvent(t, writer, proj, fp, errortrack.Event{
					EventID:   "ev-met-ms-1",
					Timestamp: msCutoff.Add(-time.Second),
					Level:     "error",
					Exception: errortrack.Exception{Type: "MetricMsErr", Value: "boom"},
				}, nil)

				// Store three distinct series at cutoff - 1ms, cutoff, and cutoff + 1ms.
				backend.setMetrics(proj.Slug, "error_rate", []testMetricSeries{
					{
						Metric: map[string]string{"bucket": "before"},
						Values: [][]any{{json.Number("1797811148.122"), "111.25"}},
					},
					{
						Metric: map[string]string{"bucket": "at_cutoff"},
						Values: [][]any{{json.Number("1797811148.123"), "222.5"}},
					},
					{
						Metric: map[string]string{"bucket": "after"},
						Values: [][]any{{json.Number("1797811148.124"), "333.75"}},
					},
				})

				builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
					Store:          env.store,
					Querier:        querier,
					VisibilityWait: &zeroWait,
				})
				res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
				if err != nil {
					t.Fatalf("EnsureContextSnapshot err=%v", err)
				}
				m := assertManifestInvariants(
					t, res.Snapshot, testDefaultContextBudgetBytes, msCutoff, "agent-met-ms", claim.ClaimEpoch,
				)

				// Only the cutoff - 1ms sample may appear; candidate counts exclude the other two.
				if !strings.Contains(res.Snapshot.ContextText, `"111.25"`) {
					t.Fatalf("missing cutoff-1ms metric value 111.25:\n%s", res.Snapshot.ContextText)
				}
				for _, forbidden := range []string{`"222.5"`, `"333.75"`, `"at_cutoff"`, `"after"`} {
					if strings.Contains(res.Snapshot.ContextText, forbidden) {
						t.Fatalf("leaked metric marker %s at ms cutoff:\n%s", forbidden, res.Snapshot.ContextText)
					}
				}
				if m.Categories[4].CandidateItems != 1 || m.Categories[4].IncludedItems != 1 {
					t.Fatalf("Cat5 candidate/included=%d/%d want 1/1",
						m.Categories[4].CandidateItems, m.Categories[4].IncludedItems)
				}

				backend.mu.Lock()
				gotEnd := backend.lastMetricsEndParam
				backend.mu.Unlock()
				parsedEnd, parseErr := time.Parse(time.RFC3339Nano, gotEnd)
				wantEnd := msCutoff.Add(-time.Millisecond)
				if parseErr != nil || !parsedEnd.Equal(wantEnd) {
					t.Fatalf("metrics end=%q want exact %s", gotEnd, wantEnd.Format(time.RFC3339Nano))
				}
			})
		}

		// 2. Fail-closed metric cutoff precision across sub-millisecond cutoffs
		// (as stored by PostgreSQL TIMESTAMPTZ, plus nanosecond edge cases) and a
		// whole-second cutoff. VictoriaMetrics floors sample timestamps to whole
		// milliseconds, so a stored timestamp t represents [t, t + 1ms) and must
		// satisfy t + 1ms <= cutoff. Test both query+post-filter and
		// post-filter-only modes so the query end clamp and post-filter margin are
		// each independently protected.
		precisionCases := []struct {
			name    string
			cutoff  time.Time
			wantEnd time.Time
			samples []struct {
				bucket string
				ts     json.Number
				val    string
				kept   bool
			}
		}{
			{
				name:    "us_456",
				cutoff:  time.Unix(1797811148, 123_456_000).UTC(),
				wantEnd: time.Unix(1797811148, 122_000_000).UTC(),
				samples: []struct {
					bucket string
					ts     json.Number
					val    string
					kept   bool
				}{
					{"minus_2ms", json.Number("1797811148.121"), "101.1", true},
					{"minus_1ms", json.Number("1797811148.122"), "111.25", true},
					{"at_ms", json.Number("1797811148.123"), "222.5", false},
					{"plus_1ms", json.Number("1797811148.124"), "333.75", false},
				},
			},
			{
				name:    "us_654",
				cutoff:  time.Unix(1797811148, 123_654_000).UTC(),
				wantEnd: time.Unix(1797811148, 122_000_000).UTC(),
				samples: []struct {
					bucket string
					ts     json.Number
					val    string
					kept   bool
				}{
					{"minus_2ms", json.Number("1797811148.121"), "101.1", true},
					{"minus_1ms", json.Number("1797811148.122"), "111.25", true},
					{"at_ms", json.Number("1797811148.123"), "222.5", false},
					{"plus_1ms", json.Number("1797811148.124"), "333.75", false},
				},
			},
			{
				name:    "ns_000001",
				cutoff:  time.Unix(1797811148, 123_000_001).UTC(),
				wantEnd: time.Unix(1797811148, 122_000_000).UTC(),
				samples: []struct {
					bucket string
					ts     json.Number
					val    string
					kept   bool
				}{
					{"minus_1ms", json.Number("1797811148.122"), "111.25", true},
					{"at_ms", json.Number("1797811148.123"), "222.5", false},
				},
			},
			{
				name:    "ns_999999",
				cutoff:  time.Unix(1797811148, 123_999_999).UTC(),
				wantEnd: time.Unix(1797811148, 122_000_000).UTC(),
				samples: []struct {
					bucket string
					ts     json.Number
					val    string
					kept   bool
				}{
					{"minus_1ms", json.Number("1797811148.122"), "111.25", true},
					{"at_ms", json.Number("1797811148.123"), "222.5", false},
				},
			},
			{
				name:    "whole_second",
				cutoff:  time.Unix(1797811148, 0).UTC(),
				wantEnd: time.Unix(1797811147, 999_000_000).UTC(),
				samples: []struct {
					bucket string
					ts     json.Number
					val    string
					kept   bool
				}{
					{"minus_2ms", json.Number("1797811147.998"), "101.1", true},
					{"minus_1ms", json.Number("1797811147.999"), "111.25", true},
					{"at_sec", json.Number("1797811148.000"), "222.5", false},
					{"plus_1ms", json.Number("1797811148.001"), "333.75", false},
				},
			},
		}
		for _, tc := range precisionCases {
			for _, ignoreEnd := range []bool{false, true} {
				mode := "query_and_post_filter"
				if ignoreEnd {
					mode = "post_filter_only"
				}
				t.Run("precision/"+tc.name+"/"+mode, func(t *testing.T) {
					clock := newSnapshotAtomicClock(tc.cutoff)
					slug := "met-" + tc.name + "-" + mode
					fp := "fp-" + slug
					owner := "agent-" + slug
					proj, _, claim := createIssueAndClaimJob(
						t, env, clock, slug, fp, "MetricPrecisionErr",
						testDefaultContextBudgetBytes, "idem-"+slug, owner,
					)
					job := claim.Job
					job.ContextCutoffAt = tc.cutoff
					if env.isPG {
						rawDB := openRawTestDB(t, env)
						if _, err := rawDB.ExecContext(
							ctx,
							`UPDATE issue_ai_jobs SET context_cutoff_at = $1 WHERE id = $2`,
							tc.cutoff,
							job.ID,
						); err != nil {
							t.Fatalf("update pg cutoff: %v", err)
						}
					}

					backend := newSnapshotTestBackend()
					backend.ignoreQueryEnd = ignoreEnd
					querier, writer := newTestStorageQuerierAndWriter(t, backend)

					writeSingleEvent(t, writer, proj, fp, errortrack.Event{
						EventID:   "ev-" + slug,
						Timestamp: tc.cutoff.Add(-time.Second),
						Level:     "error",
						Exception: errortrack.Exception{Type: "MetricPrecisionErr", Value: "boom"},
					}, nil)

					series := make([]testMetricSeries, 0, len(tc.samples))
					wantKeptCount := 0
					for _, s := range tc.samples {
						if s.kept {
							wantKeptCount++
						}
						series = append(series, testMetricSeries{
							Metric: map[string]string{"bucket": s.bucket},
							Values: [][]any{{s.ts, s.val}},
						})
					}
					backend.setMetrics(proj.Slug, "error_rate", series)

					builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
						Store:          env.store,
						Querier:        querier,
						VisibilityWait: &zeroWait,
					})
					res, err := builder.EnsureContextSnapshot(ctx, job, claim.ClaimOwner, claim.ClaimEpoch)
					if err != nil {
						t.Fatalf("EnsureContextSnapshot err=%v", err)
					}
					m := assertManifestInvariants(
						t, res.Snapshot, testDefaultContextBudgetBytes, tc.cutoff, owner, claim.ClaimEpoch,
					)

					backend.mu.Lock()
					gotEnd := backend.lastMetricsEndParam
					backend.mu.Unlock()
					parsedEnd, parseErr := time.Parse(time.RFC3339Nano, gotEnd)
					if parseErr != nil || !parsedEnd.Equal(tc.wantEnd) {
						t.Fatalf("metrics end=%q want exact %s", gotEnd, tc.wantEnd.Format(time.RFC3339Nano))
					}
					if parsedEnd.Round(time.Millisecond).Add(snapshotMetricCutoffMargin).After(tc.cutoff) {
						t.Fatalf("rounded metrics end %s + margin exceeds cutoff %s",
							parsedEnd.Round(time.Millisecond).Format(time.RFC3339Nano),
							tc.cutoff.Format(time.RFC3339Nano))
					}

					for _, s := range tc.samples {
						quotedVal := `"` + s.val + `"`
						quotedBucket := `"` + s.bucket + `"`
						if s.kept {
							if !strings.Contains(res.Snapshot.ContextText, quotedVal) {
								t.Fatalf("missing kept metric value %s (%s):\n%s",
									quotedVal, s.bucket, res.Snapshot.ContextText)
							}
						} else {
							if strings.Contains(res.Snapshot.ContextText, quotedVal) ||
								strings.Contains(res.Snapshot.ContextText, quotedBucket) {
								t.Fatalf("leaked excluded metric sample %s (%s):\n%s",
									quotedVal, s.bucket, res.Snapshot.ContextText)
							}
						}
					}
					if m.Categories[4].CandidateItems != wantKeptCount ||
						m.Categories[4].IncludedItems != wantKeptCount {
						t.Fatalf("Cat5 candidate/included=%d/%d want %d/%d",
							m.Categories[4].CandidateItems, m.Categories[4].IncludedItems,
							wantKeptCount, wantKeptCount)
					}
				})
			}
		}
	})
}

func TestSnapshotReleaseDistributionTieBreakerDeterminism(t *testing.T) {
	tiedTS := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	events := []Event{
		{Event: errortrack.Event{EventID: "ev-d", Timestamp: tiedTS, Release: "rel-delta"}},
		{Event: errortrack.Event{EventID: "ev-b", Timestamp: tiedTS, Release: "rel-beta"}},
		{Event: errortrack.Event{EventID: "ev-g", Timestamp: tiedTS, Release: "rel-gamma"}},
		{Event: errortrack.Event{EventID: "ev-a", Timestamp: tiedTS, Release: "rel-alpha"}},
	}
	wantPrefixes := []string{
		"release=rel-alpha count=1 ",
		"release=rel-beta count=1 ",
		"release=rel-delta count=1 ",
		"release=rel-gamma count=1 ",
	}

	distinct := make(map[string]struct{})
	for run := range 200 {
		items := renderDistributionItems(events, nil)
		if len(items) < len(wantPrefixes) {
			t.Fatalf("run %d: got %d distribution items, want at least %d", run, len(items), len(wantPrefixes))
		}
		for i, prefix := range wantPrefixes {
			if !strings.HasPrefix(items[i], prefix) {
				t.Fatalf("run %d: release item[%d]=%q want prefix %q (all=%v)", run, i, items[i], prefix, items)
			}
		}
		distinct[strings.Join(items, "\n")] = struct{}{}
	}
	if len(distinct) != 1 {
		t.Fatalf("expected exactly 1 distinct distribution output across 200 runs, got %d", len(distinct))
	}
}

func TestSnapshotZeroWidthTagRemoval(t *testing.T) {
	zeroWidthChars := []struct {
		name string
		ch   string
	}{
		{"U+200B", "\u200b"},
		{"U+200C", "\u200c"},
		{"U+200D", "\u200d"},
		{"U+FEFF", "\ufeff"},
	}

	for _, zw := range zeroWidthChars {
		for _, singleLine := range []bool{false, true} {
			t.Run(fmt.Sprintf("open/%s/singleLine=%t", zw.name, singleLine), func(t *testing.T) {
				var stats ContextCleaningSummary
				in := "<untrusted" + zw.ch + "_telemetry>"
				got := sanitizeTelemetryText(in, singleLine, MaxSnapshotFieldBytes, &stats)
				const want = `<\untrusted_telemetry>`
				if got != want {
					t.Fatalf("sanitizeTelemetryText(%q) = %q, want %q", in, got, want)
				}
				if stats.ControlCharsRemoved != 1 {
					t.Fatalf("ControlCharsRemoved = %d, want 1", stats.ControlCharsRemoved)
				}
				if stats.DelimitersEscaped != 1 {
					t.Fatalf("DelimitersEscaped = %d, want 1", stats.DelimitersEscaped)
				}
			})
			t.Run(fmt.Sprintf("close/%s/singleLine=%t", zw.name, singleLine), func(t *testing.T) {
				var stats ContextCleaningSummary
				in := "</untrusted" + zw.ch + "_telemetry>"
				got := sanitizeTelemetryText(in, singleLine, MaxSnapshotFieldBytes, &stats)
				const want = `<\/untrusted_telemetry>`
				if got != want {
					t.Fatalf("sanitizeTelemetryText(%q) = %q, want %q", in, got, want)
				}
				if stats.ControlCharsRemoved != 1 {
					t.Fatalf("ControlCharsRemoved = %d, want 1", stats.ControlCharsRemoved)
				}
				if stats.DelimitersEscaped != 1 {
					t.Fatalf("DelimitersEscaped = %d, want 1", stats.DelimitersEscaped)
				}
			})
		}
	}

	// Full snapshot build: saved text contains none of the zero-width variants
	// and has exactly one opening and one closing untrusted wrapper tag.
	t.Run("full_build", func(t *testing.T) {
		ctx := context.Background()
		env := openSQLiteSnapshotEnv(t)
		clock := newSnapshotAtomicClock(time.Date(2026, 12, 20, 16, 45, 0, 0, time.UTC))
		zeroWait := time.Duration(0)
		fp := "fp-zw-full"
		proj, _, claim := createIssueAndClaimJob(
			t, env, clock, "zw-full", fp, "ZeroWidthErr",
			testDefaultContextBudgetBytes, "idem-zw-full", "agent-zw",
		)
		backend := newSnapshotTestBackend()
		querier, writer := newTestStorageQuerierAndWriter(t, backend)

		var variants []string
		for _, zw := range zeroWidthChars {
			variants = append(variants, "<untrusted"+zw.ch+"_telemetry>", "</untrusted"+zw.ch+"_telemetry>")
		}
		payload := strings.Join(variants, " ")
		writeSingleEvent(t, writer, proj, fp, errortrack.Event{
			EventID:   "ev-zw-1",
			Timestamp: claim.Job.ContextCutoffAt.Add(-time.Minute),
			Level:     "error",
			Exception: errortrack.Exception{Type: "ZeroWidthErr", Value: payload},
		}, nil)

		builder := mustNewSnapshotBuilder(t, ContextSnapshotBuilderConfig{
			Store:          env.store,
			Querier:        querier,
			VisibilityWait: &zeroWait,
		})
		res, err := builder.EnsureContextSnapshot(ctx, claim.Job, claim.ClaimOwner, claim.ClaimEpoch)
		if err != nil {
			t.Fatalf("EnsureContextSnapshot err=%v", err)
		}
		m := assertManifestInvariants(
			t, res.Snapshot, testDefaultContextBudgetBytes, claim.Job.ContextCutoffAt, "agent-zw", claim.ClaimEpoch,
		)
		if m.Cleaning.ControlCharsRemoved == 0 {
			t.Fatalf("expected ControlCharsRemoved > 0, got %+v", m.Cleaning)
		}
		for _, zw := range zeroWidthChars {
			if strings.Contains(res.Snapshot.ContextText, zw.ch) {
				t.Fatalf("zero-width character %s leaked into snapshot:\n%s", zw.name, res.Snapshot.ContextText)
			}
		}
		for _, v := range variants {
			if strings.Contains(res.Snapshot.ContextText, v) {
				t.Fatalf("zero-width tag variant %q leaked into snapshot:\n%s", v, res.Snapshot.ContextText)
			}
		}
		if !strings.Contains(res.Snapshot.ContextText, `<\untrusted_telemetry>`) ||
			!strings.Contains(res.Snapshot.ContextText, `<\/untrusted_telemetry>`) {
			t.Fatalf("expected escaped opening and closing tags in snapshot:\n%s", res.Snapshot.ContextText)
		}
	})
}
