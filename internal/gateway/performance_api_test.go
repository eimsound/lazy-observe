package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
	storagepkg "github.com/eimsound/lazy-observe/internal/storage"
)

func TestPerformanceEndpointsUsesHistogramMetricsAndPreservesContract(t *testing.T) {
	start := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Minute)
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		query := r.URL.Query()
		if query.Get("extra_filters[]") != `{project_id="alpha"}` {
			t.Errorf("project filter=%q", query.Get("extra_filters[]"))
		}
		expression := query.Get("query")
		if strings.Contains(expression, "span") {
			t.Errorf("query=%q", expression)
		}

		resultType := "vector"
		switch r.URL.Path {
		case "/api/v1/query_range":
			resultType = "matrix"
			if !strings.Contains(expression, "[60s]") {
				t.Errorf("range query=%q want [60s]", expression)
			}
			if query.Get("start") != start.Format(time.RFC3339Nano) ||
				query.Get("end") != end.Format(time.RFC3339Nano) ||
				query.Get("step") != "60" {
				t.Errorf("range query=%v", query)
			}
		case "/api/v1/query":
			if !strings.Contains(expression, "[120s]") {
				t.Errorf("instant query=%q want [120s]", expression)
			}
			if query.Get("time") != end.Format(time.RFC3339Nano) {
				t.Errorf("instant query=%v", query)
			}
		default:
			t.Errorf("path=%q", r.URL.Path)
		}

		// HTTP/HTTPS and different 5xx codes can split one route into multiple
		// series. Combine rates before computing quantiles or the error ratio.
		const endpoint = `service\.name, http\.request\.method, http\.route`
		group := endpoint
		if strings.Contains(expression, "histogram_quantiles") {
			group = "le, " + endpoint
		}
		if strings.Count(expression, "sum by ("+group+") (rate(") != strings.Count(expression, "rate(") ||
			!strings.Contains(expression, "rate(") {
			t.Errorf("expected every rate grouped by %s: %q", group, expression)
		}

		var result []map[string]any
		switch {
		case strings.Contains(expression, "histogram_quantiles"):
			if !strings.Contains(expression, performanceDurationBucketMetric) {
				t.Errorf("quantiles query=%q", expression)
			}
			result = performanceQuantileFixture(resultType, start)
		case strings.Contains(expression, `http\.response\.status_code=~"5.."`):
			if !strings.Contains(expression, " or ") {
				t.Errorf("error rate query must preserve zero-error endpoints: %q", expression)
			}
			result = performanceScalarFixture(resultType, start, 2.0/3.0, 0.5)
		default:
			if !strings.Contains(expression, performanceDurationCountMetric) {
				t.Errorf("throughput query=%q", expression)
			}
			result = performanceScalarFixture(resultType, start, 3.0/120.0, 2.0/60.0)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": resultType,
				"result":     result,
			},
		})
	}))
	defer upstream.Close()

	app := newTestGateway(Config{
		Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 42, Slug: "alpha"}},
		Metrics: upstream.URL,
		Now:     func() time.Time { return end },
	}).App()
	target := "/api/v1/performance/endpoints?" + url.Values{
		"start": {fmt.Sprint(start.Unix())},
		"end":   {fmt.Sprint(end.Unix())},
		"step":  {"60"},
	}.Encode()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer "+"lou_valid")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if requests.Load() != 6 {
		t.Fatalf("metrics requests=%d want=6", requests.Load())
	}

	var got performanceResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Start != start.UnixMilli() || got.End != end.UnixMilli() || got.StepSeconds != 60 || got.Truncated ||
		len(got.Endpoints) != 2 {
		t.Fatalf("response=%s", body)
	}
	checkout := got.Endpoints[0]
	if checkout.Service != "checkout" || checkout.Method != "POST" ||
		checkout.Route == nil || *checkout.Route != "/orders/:id" || checkout.RouteUnmatched ||
		!closeFloat(checkout.Throughput, 3.0/120.0) || checkout.P50 != 30 || checkout.P95 != 48 ||
		!closeFloat(checkout.P99, 49.6) || !closeFloat(checkout.ErrorRate, 2.0/3.0) ||
		len(checkout.Series) != 2 {
		t.Fatalf("checkout=%#v", checkout)
	}
	if checkout.Series[0].Time != start.UnixMilli() ||
		!closeFloat(checkout.Series[0].Throughput, 2.0/60.0) ||
		checkout.Series[0].P50 != 20 ||
		checkout.Series[0].P95 != 29 ||
		checkout.Series[0].P99 != 30 ||
		checkout.Series[0].ErrorRate != 0.5 {
		t.Fatalf("first point=%#v", checkout.Series[0])
	}
}

func performanceQuantileFixture(resultType string, start time.Time) []map[string]any {
	quantiles := []struct {
		label   string
		summary float64
		first   float64
		second  float64
	}{
		{label: "0.5", summary: 0.030, first: 0.020, second: 0.050},
		{label: "0.95", summary: 0.048, first: 0.029, second: 0.050},
		{label: "0.99", summary: 0.0496, first: 0.030, second: 0.050},
	}
	result := make([]map[string]any, 0, len(quantiles)+1)
	for _, quantile := range quantiles {
		metric := map[string]string{
			"service.name":        "checkout",
			"http.request.method": "POST",
			"http.route":          "/orders/:id",
			"quantile":            quantile.label,
		}
		item := map[string]any{"metric": metric}
		if resultType == "matrix" {
			item["values"] = [][]any{
				{start.Unix(), fmt.Sprint(quantile.first)},
				{start.Add(time.Minute).Unix(), fmt.Sprint(quantile.second)},
			}
		} else {
			item["value"] = []any{start.Add(2 * time.Minute).Unix(), fmt.Sprint(quantile.summary)}
		}
		result = append(result, item)
	}
	if resultType == "vector" {
		result = append(result, map[string]any{
			"metric": map[string]string{
				"service.name":        "gateway",
				"http.request.method": "GET",
				"http.route":          "/healthz",
				"quantile":            "0.95",
			},
			"value": []any{start.Add(2 * time.Minute).Unix(), "0.005"},
		})
	}
	return result
}

func performanceScalarFixture(
	resultType string,
	start time.Time,
	summary float64,
	first float64,
) []map[string]any {
	checkout := map[string]any{
		"metric": map[string]string{
			"service.name":        "checkout",
			"http.request.method": "POST",
			"http.route":          "/orders/:id",
		},
	}
	if resultType == "matrix" {
		checkout["values"] = [][]any{
			{start.Unix(), fmt.Sprint(first)},
			{start.Add(time.Minute).Unix(), fmt.Sprint(first / 2)},
		}
		return []map[string]any{checkout}
	}
	checkout["value"] = []any{start.Add(2 * time.Minute).Unix(), fmt.Sprint(summary)}
	gateway := map[string]any{
		"metric": map[string]string{
			"service.name":        "gateway",
			"http.request.method": "GET",
			"http.route":          "/healthz",
		},
		"value": []any{start.Add(2 * time.Minute).Unix(), "0"},
	}
	return []map[string]any{checkout, gateway}
}

func TestPerformanceTrendRateWindow(t *testing.T) {
	for _, test := range []struct {
		window time.Duration
		step   time.Duration
		want   time.Duration
	}{
		{window: time.Hour, step: 5 * time.Second, want: time.Minute},
		{window: time.Hour, step: 5 * time.Minute, want: 5 * time.Minute},
		{window: 2 * time.Minute, step: time.Minute, want: time.Minute},
		{window: 30 * time.Second, step: 10 * time.Second, want: 30 * time.Second},
	} {
		if got := performanceTrendRateWindow(test.window, test.step); got != test.want {
			t.Errorf("window=%s step=%s got=%s want=%s", test.window, test.step, got, test.want)
		}
	}
}

func TestPerformanceEndpointsRejectInvalidWindowAndMalformedBackend(t *testing.T) {
	now := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	badBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "not-json\n")
	}))
	defer badBackend.Close()
	app := newTestGateway(Config{
		Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 7, Slug: "alpha"}},
		Metrics: badBackend.URL,
		Now:     func() time.Time { return now },
	}).App()

	for _, test := range []struct {
		target string
		want   int
	}{
		{"/api/v1/performance/endpoints?start=bad", http.StatusBadRequest},
		{
			"/api/v1/performance/endpoints?start=" + fmt.Sprint(now.Unix()) +
				"&end=" + fmt.Sprint(now.Add(-time.Minute).Unix()),
			http.StatusBadRequest,
		},
		{"/api/v1/performance/endpoints?step=0", http.StatusBadRequest},
		{"/api/v1/performance/endpoints?step=1", http.StatusBadRequest},
		{"/api/v1/performance/endpoints", http.StatusBadGateway},
	} {
		req := httptest.NewRequest(http.MethodGet, test.target, nil)
		req.Header.Set("Authorization", "Bearer "+"lou_valid")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != test.want {
			t.Errorf("%s status=%d want=%d", test.target, resp.StatusCode, test.want)
		}
	}
}

func closeFloat(got, want float64) bool {
	return math.Abs(got-want) < 1e-12
}

func TestPerformanceEndpointsMergesNormalizedKeyCollisions(t *testing.T) {
	start := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expression := r.URL.Query().Get("query")
		resultType := "vector"
		if r.URL.Path == "/api/v1/query_range" {
			resultType = "matrix"
		}
		var result []map[string]any
		makeSeries := func(method string, val float64) map[string]any {
			item := map[string]any{
				"metric": map[string]string{
					"service.name":        "api",
					"http.request.method": method,
					"http.route":          "/items",
				},
			}
			if resultType == "matrix" {
				item["values"] = [][]any{{start.Unix(), fmt.Sprint(val)}}
			} else {
				item["value"] = []any{end.Unix(), fmt.Sprint(val)}
			}
			return item
		}
		switch {
		case strings.Contains(expression, "histogram_quantiles"):
			for _, pair := range []struct {
				method string
				val    float64
			}{{"get", 0.020}, {"GET", 0.050}} {
				item := makeSeries(pair.method, pair.val)
				item["metric"].(map[string]string)["quantile"] = "0.95"
				result = append(result, item)
			}
		case strings.Contains(expression, `http\.response\.status_code=~"5.."`):
			result = []map[string]any{makeSeries("get", 0.5), makeSeries("GET", 0.0)}
		default:
			result = []map[string]any{makeSeries("get", 2.0), makeSeries("GET", 3.0)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": resultType, "result": result},
		})
	}))
	defer upstream.Close()
	app := newTestGateway(Config{
		Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 42, Slug: "alpha"}},
		Metrics: upstream.URL,
		Now:     func() time.Time { return end },
	}).App()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/performance/endpoints?"+url.Values{
		"start": {fmt.Sprint(start.Unix())},
		"end":   {fmt.Sprint(end.Unix())},
		"step":  {"60"},
	}.Encode(), nil)
	req.Header.Set("Authorization", "Bearer lou_valid")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got performanceResponse
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.Endpoints) != 1 {
		t.Fatalf("endpoints=%#v want 1 merged endpoint", got.Endpoints)
	}
	ep := got.Endpoints[0]
	// Throughput must sum (2 + 3 = 5), not overwrite; weighted error rate = (2*0.5 + 3*0)/(2+3) = 0.2; P95 = max(20, 50) = 50.
	if !closeFloat(ep.Throughput, 5.0) || !closeFloat(ep.ErrorRate, 0.2) || !closeFloat(ep.P95, 50.0) {
		t.Fatalf("merged endpoint=%+v want throughput=5 errorRate=0.2 p95=50", ep)
	}
}

func TestPerformanceEndpointsTruncatesHighCardinalityAndRejectsSubSecondWindow(t *testing.T) {
	start := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resultType := "vector"
		if r.URL.Path == "/api/v1/query_range" {
			resultType = "matrix"
		}
		var result []map[string]any
		if resultType == "vector" && strings.Contains(r.URL.Query().Get("query"), performanceDurationCountMetric) &&
			!strings.Contains(r.URL.Query().Get("query"), `5..`) {
			for i := range performanceMaxEndpoints + 15 {
				result = append(result, map[string]any{
					"metric": map[string]string{
						"service.name":        "api",
						"http.request.method": "GET",
						"http.route":          fmt.Sprintf("/route/%03d", i),
					},
					"value": []any{end.Unix(), "1"},
				})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": resultType, "result": result},
		})
	}))
	defer upstream.Close()
	app := newTestGateway(Config{
		Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 42, Slug: "alpha"}},
		Metrics: upstream.URL,
		Now:     func() time.Time { return end },
	}).App()

	// Sub-second time range must be rejected with 400.
	subSecReq := httptest.NewRequest(http.MethodGet, "/api/v1/performance/endpoints?"+url.Values{
		"start": {start.Format(time.RFC3339Nano)},
		"end":   {start.Add(200 * time.Millisecond).Format(time.RFC3339Nano)},
	}.Encode(), nil)
	subSecReq.Header.Set("Authorization", "Bearer lou_valid")
	subSecResp, err := app.Test(subSecReq)
	if err != nil {
		t.Fatal(err)
	}
	subSecResp.Body.Close()
	if subSecResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("sub-second window status=%d want=400", subSecResp.StatusCode)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/performance/endpoints?"+url.Values{
		"start": {fmt.Sprint(start.Unix())},
		"end":   {fmt.Sprint(end.Unix())},
		"step":  {"60"},
	}.Encode(), nil)
	req.Header.Set("Authorization", "Bearer lou_valid")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got performanceResponse
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Truncated || len(got.Endpoints) != performanceMaxEndpoints {
		t.Fatalf("truncated=%v len=%d want true/%d", got.Truncated, len(got.Endpoints), performanceMaxEndpoints)
	}
}

func TestPerformanceEndpointsIsolationTopkFallbackAndErrorSanitization(t *testing.T) {
	start := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Minute)

	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		q := r.URL.Query()
		expr := q.Get("query")
		if got := q.Get("extra_filters[]"); got != `{project_id="alpha"}` {
			t.Errorf("extra_filters[]=%q", got)
		}

		resultType := "vector"
		if r.URL.Path == "/api/v1/query_range" {
			resultType = "matrix"
		}
		var result []map[string]any
		switch {
		case strings.Contains(expr, "histogram_quantile"):
			result = performanceQuantileFixture(resultType, start)
		case strings.Contains(expr, `5..`):
			result = performanceScalarFixture(resultType, start, 2.0/3.0, 0.5)
		default:
			result = performanceScalarFixture(resultType, start, 3.0/120.0, 2.0/60.0)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": resultType, "result": result},
		})
	}))
	defer upstream.Close()

	backend, err := storagepkg.New(upstream.URL, upstream.URL, upstream.URL, upstream.URL, upstream.Client())
	if err != nil {
		t.Fatal(err)
	}
	app := newTestGateway(Config{
		Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 42, Slug: "alpha"}},
		Storage: backend,
		Client:  upstream.Client(),
		Now:     func() time.Time { return end },
	}).App()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/performance/endpoints?"+url.Values{
		"start": {fmt.Sprint(start.Unix())},
		"end":   {fmt.Sprint(end.Unix())},
		"step":  {"60"},
	}.Encode(), nil)
	req.Header.Set("Authorization", "Bearer lou_valid")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if requests.Load() != 6 {
		t.Fatalf("requests=%d want=6", requests.Load())
	}
	var out performanceResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Endpoints) != 2 || out.Endpoints[0].Service != "checkout" || out.Endpoints[0].Method != "POST" ||
		out.Endpoints[0].Route == nil || *out.Endpoints[0].Route != "/orders/:id" || out.Endpoints[0].RouteUnmatched ||
		out.Endpoints[0].P50 != 30 || out.Endpoints[0].P95 != 48 {
		t.Fatalf("unexpected performance response: %+v", out)
	}

	// Verify oversized response triggers graceful topk(...) fallback via MetricsClient.
	t.Run("oversized response falls back to topk and marks truncated", func(t *testing.T) {
		var sawTopk atomic.Bool
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			expr := r.URL.Query().Get("query")
			resultType := "vector"
			if r.URL.Path == "/api/v1/query_range" {
				resultType = "matrix"
			}
			if !strings.HasPrefix(expr, "topk(") {
				// Return a payload exceeding performanceMaxResponseBody (16 MiB) on one query.
				if resultType == "vector" && strings.Contains(expr, "histogram_quantiles") {
					_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[`)
					padding := strings.Repeat(" ", 1<<20)
					for range 17 {
						_, _ = io.WriteString(w, padding)
					}
					_, _ = io.WriteString(w, `]}}`)
					return
				}
			} else {
				sawTopk.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"resultType": resultType, "result": []any{}},
			})
		}))
		defer upstream.Close()

		app := newTestGateway(Config{
			Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 42, Slug: "alpha"}},
			Metrics: upstream.URL,
			Now:     func() time.Time { return end },
		}).App()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/performance/endpoints?"+url.Values{
			"start": {fmt.Sprint(start.Unix())},
			"end":   {fmt.Sprint(end.Unix())},
			"step":  {"60"},
		}.Encode(), nil)
		req.Header.Set("Authorization", "Bearer lou_valid")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var got performanceResponse
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || !got.Truncated || !sawTopk.Load() {
			t.Fatalf("status=%d truncated=%v sawTopk=%v", resp.StatusCode, got.Truncated, sawTopk.Load())
		}
	})

	// Verify transport errors are sanitized and never leak internal metrics addresses.
	t.Run("sanitizes internal backend address on failure", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		app := newTestGateway(Config{
			Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 42, Slug: "alpha"}},
			Metrics: "http://" + closedAddr,
			Now:     func() time.Time { return end },
		}).App()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/performance/endpoints?"+url.Values{
			"start": {fmt.Sprint(start.Unix())},
			"end":   {fmt.Sprint(end.Unix())},
			"step":  {"60"},
		}.Encode(), nil)
		req.Header.Set("Authorization", "Bearer lou_valid")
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
				t.Fatalf("performance error leaked %q: %s", forbidden, raw)
			}
		}
	})
}

func TestPerformanceEndpointsSharedHTTPRouteContract(t *testing.T) {
	rawFixture, err := os.ReadFile("../../sdk/testdata/http/route_contract.json")
	if err != nil {
		t.Fatalf("read shared route contract fixture: %v", err)
	}
	var contract struct {
		Attributes struct {
			HTTPRoute  string `json:"http_route"`
			HTTPMethod string `json:"http_method"`
		} `json:"attributes"`
		Cases []struct {
			Name   string `json:"name"`
			Method string `json:"method"`
			Expect struct {
				HTTPMethod       string  `json:"http_method"`
				HasHTTPRoute     bool    `json:"has_http_route"`
				HTTPRoute        *string `json:"http_route"`
				GatewayMethod    string  `json:"gateway_method"`
				GatewayRoute     *string `json:"gateway_route"`
				GatewayUnmatched bool    `json:"gateway_unmatched"`
			} `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(rawFixture, &contract); err != nil {
		t.Fatalf("parse shared route contract fixture: %v", err)
	}
	if len(contract.Cases) == 0 {
		t.Fatal("empty route contract cases")
	}

	type uniqueSeriesKey struct {
		method   string
		hasRoute bool
		route    string
	}
	uniqueCases := make([]struct {
		method   string
		hasRoute bool
		route    string
	}, 0, len(contract.Cases))
	seenSeries := map[uniqueSeriesKey]bool{}
	for _, tc := range contract.Cases {
		r := ""
		if tc.Expect.HasHTTPRoute && tc.Expect.HTTPRoute != nil {
			r = *tc.Expect.HTTPRoute
		}
		k := uniqueSeriesKey{method: tc.Expect.HTTPMethod, hasRoute: tc.Expect.HasHTTPRoute, route: r}
		if seenSeries[k] {
			continue
		}
		seenSeries[k] = true
		uniqueCases = append(uniqueCases, struct {
			method   string
			hasRoute bool
			route    string
		}{method: tc.Expect.HTTPMethod, hasRoute: tc.Expect.HasHTTPRoute, route: r})
	}

	start := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Minute)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expression := r.URL.Query().Get("query")
		resultType := "vector"
		if r.URL.Path == "/api/v1/query_range" {
			resultType = "matrix"
		}
		result := make([]map[string]any, 0, len(uniqueCases))
		for idx, series := range uniqueCases {
			labels := map[string]string{
				"service.name":                 "checkout",
				contract.Attributes.HTTPMethod: series.method,
			}
			if series.hasRoute {
				labels[contract.Attributes.HTTPRoute] = series.route
			}
			val := fmt.Sprint(0.01 * float64(idx+1))
			switch {
			case strings.Contains(expression, "histogram_quantiles"):
				labels["quantile"] = "0.95"
			case strings.Contains(expression, `5..`):
				val = "0"
			default:
				val = "1.5"
			}
			item := map[string]any{"metric": labels}
			if resultType == "matrix" {
				item["values"] = [][]any{{start.Unix(), val}}
			} else {
				item["value"] = []any{end.Unix(), val}
			}
			result = append(result, item)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": resultType, "result": result},
		})
	}))
	defer upstream.Close()

	app := newTestGateway(Config{
		Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 42, Slug: "alpha"}},
		Metrics: upstream.URL,
		Now:     func() time.Time { return end },
	}).App()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/performance/endpoints?"+url.Values{
		"start": {fmt.Sprint(start.Unix())},
		"end":   {fmt.Sprint(end.Unix())},
		"step":  {"60"},
	}.Encode(), nil)
	req.Header.Set("Authorization", "Bearer lou_valid")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}

	var wire struct {
		Endpoints []struct {
			Service        string  `json:"service"`
			Method         string  `json:"method"`
			Route          *string `json:"route"`
			RouteUnmatched bool    `json:"route_unmatched"`
			Throughput     float64 `json:"throughput"`
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("unmarshal response: %v body=%s", err, body)
	}
	if len(wire.Endpoints) != len(uniqueCases) {
		t.Fatalf("endpoints=%d want=%d body=%s", len(wire.Endpoints), len(uniqueCases), body)
	}

	for _, tc := range contract.Cases {
		matched := false
		for _, ep := range wire.Endpoints {
			if ep.Service != "checkout" || ep.Method != tc.Expect.GatewayMethod {
				continue
			}
			if ep.RouteUnmatched != tc.Expect.GatewayUnmatched {
				continue
			}
			if tc.Expect.GatewayRoute == nil && ep.Route == nil {
				matched = true
				break
			}
			if tc.Expect.GatewayRoute != nil && ep.Route != nil && *ep.Route == *tc.Expect.GatewayRoute {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("case %s: missing expected endpoint (method=%s unmatched=%v route=%v) in %s",
				tc.Name, tc.Expect.GatewayMethod, tc.Expect.GatewayUnmatched, tc.Expect.GatewayRoute, body)
		}
	}

	t.Run("merges unmatched series with normalized method collisions", func(t *testing.T) {
		mergeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			expr := r.URL.Query().Get("query")
			resultType := "vector"
			if r.URL.Path == "/api/v1/query_range" {
				resultType = "matrix"
			}
			makeSeries := func(method string, val float64) map[string]any {
				item := map[string]any{
					"metric": map[string]string{
						"service.name":        "checkout",
						"http.request.method": method,
					},
				}
				if resultType == "matrix" {
					item["values"] = [][]any{{start.Unix(), fmt.Sprint(val)}}
				} else {
					item["value"] = []any{end.Unix(), fmt.Sprint(val)}
				}
				return item
			}
			var result []map[string]any
			switch {
			case strings.Contains(expr, "histogram_quantiles"):
				for _, pair := range []struct {
					method string
					val    float64
				}{{"get", 0.015}, {"GET", 0.040}} {
					item := makeSeries(pair.method, pair.val)
					item["metric"].(map[string]string)["quantile"] = "0.95"
					result = append(result, item)
				}
			case strings.Contains(expr, `5..`):
				result = []map[string]any{makeSeries("get", 0.25), makeSeries("GET", 0.0)}
			default:
				result = []map[string]any{makeSeries("get", 1.0), makeSeries("GET", 3.0)}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"resultType": resultType, "result": result},
			})
		}))
		defer mergeUpstream.Close()

		mergeApp := newTestGateway(Config{
			Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 42, Slug: "alpha"}},
			Metrics: mergeUpstream.URL,
			Now:     func() time.Time { return end },
		}).App()
		mReq := httptest.NewRequest(http.MethodGet, "/api/v1/performance/endpoints?"+url.Values{
			"start": {fmt.Sprint(start.Unix())},
			"end":   {fmt.Sprint(end.Unix())},
			"step":  {"60"},
		}.Encode(), nil)
		mReq.Header.Set("Authorization", "Bearer lou_valid")
		mResp, err := mergeApp.Test(mReq)
		if err != nil {
			t.Fatal(err)
		}
		defer mResp.Body.Close()
		var merged performanceResponse
		if err := json.NewDecoder(mResp.Body).Decode(&merged); err != nil {
			t.Fatal(err)
		}
		if len(merged.Endpoints) != 1 {
			t.Fatalf("endpoints=%#v want 1 merged unmatched endpoint", merged.Endpoints)
		}
		ep := merged.Endpoints[0]
		if !ep.RouteUnmatched || ep.Route != nil || ep.Method != "GET" ||
			!closeFloat(ep.Throughput, 4.0) || !closeFloat(ep.ErrorRate, 0.0625) || !closeFloat(ep.P95, 40.0) {
			t.Fatalf("merged unmatched endpoint=%+v", ep)
		}
	})

	t.Run("merges absent and whitespace-only http.route series without overwriting", func(t *testing.T) {
		wsUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			expr := r.URL.Query().Get("query")
			resultType := "vector"
			if r.URL.Path == "/api/v1/query_range" {
				resultType = "matrix"
			}
			makeSeries := func(route *string, val float64) map[string]any {
				labels := map[string]string{
					"service.name":        "checkout",
					"http.request.method": "GET",
				}
				if route != nil {
					labels["http.route"] = *route
				}
				item := map[string]any{"metric": labels}
				if resultType == "matrix" {
					item["values"] = [][]any{{start.Unix(), fmt.Sprint(val)}}
				} else {
					item["value"] = []any{end.Unix(), fmt.Sprint(val)}
				}
				return item
			}
			spaces := "   "
			var result []map[string]any
			switch {
			case strings.Contains(expr, "histogram_quantiles"):
				for _, pair := range []struct {
					route *string
					val   float64
				}{{nil, 0.025}, {&spaces, 0.060}} {
					item := makeSeries(pair.route, pair.val)
					item["metric"].(map[string]string)["quantile"] = "0.95"
					result = append(result, item)
				}
			case strings.Contains(expr, `5..`):
				result = []map[string]any{makeSeries(nil, 1.0), makeSeries(&spaces, 0.0)}
			default:
				result = []map[string]any{makeSeries(nil, 1.0), makeSeries(&spaces, 3.0)}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"resultType": resultType, "result": result},
			})
		}))
		defer wsUpstream.Close()

		wsApp := newTestGateway(Config{
			Tokens:  &fakeTokens{project: meta.ProjectInfo{ID: 42, Slug: "alpha"}},
			Metrics: wsUpstream.URL,
			Now:     func() time.Time { return end },
		}).App()
		wReq := httptest.NewRequest(http.MethodGet, "/api/v1/performance/endpoints?"+url.Values{
			"start": {fmt.Sprint(start.Unix())},
			"end":   {fmt.Sprint(end.Unix())},
			"step":  {"60"},
		}.Encode(), nil)
		wReq.Header.Set("Authorization", "Bearer lou_valid")
		wResp, err := wsApp.Test(wReq)
		if err != nil {
			t.Fatal(err)
		}
		defer wResp.Body.Close()
		var merged performanceResponse
		if err := json.NewDecoder(wResp.Body).Decode(&merged); err != nil {
			t.Fatal(err)
		}
		if len(merged.Endpoints) != 1 {
			t.Fatalf("endpoints=%#v want 1 merged unmatched endpoint", merged.Endpoints)
		}
		ep := merged.Endpoints[0]
		// Throughput = 1 + 3 = 4; weighted error rate = (1*1.0 + 3*0.0) / 4 = 0.25; P95 = max(25, 60) = 60.
		if !ep.RouteUnmatched || ep.Route != nil || ep.Method != "GET" ||
			!closeFloat(ep.Throughput, 4.0) || !closeFloat(ep.ErrorRate, 0.25) || !closeFloat(ep.P95, 60.0) {
			t.Fatalf("merged absent+whitespace endpoint=%+v want throughput=4 errorRate=0.25 p95=60", ep)
		}
	})
}
