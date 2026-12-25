package lazyobserve

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type httpRouteContractFixture struct {
	Version      int      `json:"version"`
	KnownMethods []string `json:"known_methods"`
	Attributes   struct {
		HTTPRoute          string `json:"http_route"`
		HTTPMethod         string `json:"http_method"`
		HTTPMethodOriginal string `json:"http_method_original"`
		HTTPStatusCode     string `json:"http_status_code"`
		URLScheme          string `json:"url_scheme"`
		ErrorType          string `json:"error_type"`
	} `json:"attributes"`
	Metrics struct {
		Duration       string   `json:"duration"`
		ActiveRequests string   `json:"active_requests"`
		Allowed        []string `json:"allowed"`
	} `json:"metrics"`
	MetricCases []struct {
		Name           string  `json:"name"`
		TrustProxy     bool    `json:"trust_proxy"`
		ForwardedProto string  `json:"forwarded_proto"`
		Path           string  `json:"path"`
		Raise          bool    `json:"raise"`
		Status         int     `json:"status"`
		URLScheme      string  `json:"url_scheme"`
		ErrorType      *string `json:"error_type"`
	} `json:"metric_cases"`
	Cases []httpRouteContractCase `json:"cases"`
}

type httpRouteMountedSpec struct {
	FiberPrefix string `json:"fiber_prefix"`
	FiberPath   string `json:"fiber_path"`
}

type httpRouteContractCase struct {
	Name              string                `json:"name"`
	Method            string                `json:"method"`
	RequestPath       string                `json:"request_path"`
	Matched           bool                  `json:"matched"`
	Mounted           *httpRouteMountedSpec `json:"mounted"`
	Route             *string               `json:"route"`
	FrameworkRoutes   map[string]*string    `json:"framework_routes"`
	FrameworkBehavior map[string]string     `json:"framework_behavior"`
	Expect            struct {
		HTTPMethod         string  `json:"http_method"`
		HTTPMethodOriginal *string `json:"http_method_original"`
		HasHTTPRoute       bool    `json:"has_http_route"`
		HTTPRoute          *string `json:"http_route"`
		SpanName           string  `json:"span_name"`
		GatewayMethod      string  `json:"gateway_method"`
		GatewayRoute       *string `json:"gateway_route"`
		GatewayUnmatched   bool    `json:"gateway_unmatched"`
	} `json:"expect"`
}

func loadHTTPRouteContract(t *testing.T) httpRouteContractFixture {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to resolve test file path")
	}
	fixturePath := filepath.Join(filepath.Dir(file), "..", "testdata", "http", "route_contract.json")
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read %s: %v", fixturePath, err)
	}
	var fixture httpRouteContractFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("unmarshal %s: %v", fixturePath, err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatalf("empty cases in %s", fixturePath)
	}
	return fixture
}

func spanHasAttr(attrs []attribute.KeyValue, key string) (attribute.Value, bool) {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func newFiberContractClient(t *testing.T) (*Client, *tracetest.InMemoryExporter, *sdkmetric.ManualReader) {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	traceProvider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = traceProvider.Shutdown(context.Background()) })
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = meterProvider.Shutdown(context.Background()) })

	client := &Client{
		cfg:        Config{ServiceName: "fiber-route-contract"},
		meter:      meterProvider,
		tracer:     traceProvider,
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		propagator: propagation.TraceContext{},
	}
	return client, exporter, reader
}

func TestFiberSharedHTTPMetrics(t *testing.T) {
	t.Parallel()
	contract := loadHTTPRouteContract(t)
	if contract.Version != 3 || len(contract.MetricCases) == 0 {
		t.Fatal("expected HTTP metrics contract v3")
	}
	keys := contract.Attributes
	for _, tc := range contract.MetricCases {
		t.Run(tc.Name, func(t *testing.T) {
			client, exporter, reader := newFiberContractClient(t)
			app := fiber.New(fiber.Config{
				TrustProxy:       tc.TrustProxy,
				TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0/0"}},
			})
			app.Use(client.Fiber())
			app.Get("/", func(c fiber.Ctx) error {
				if tc.Raise {
					panic("dynamic failure /orders/42")
				}
				return c.SendStatus(tc.Status)
			})
			req := httptest.NewRequest(http.MethodGet, tc.Path, nil)
			req.Header.Set(fiber.HeaderXForwardedProto, tc.ForwardedProto)
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.Status {
				t.Fatalf("status=%d want %d", resp.StatusCode, tc.Status)
			}

			base := []attribute.KeyValue{
				attribute.String(keys.HTTPMethod, "GET"),
				attribute.String(keys.URLScheme, tc.URLScheme),
			}
			active := attribute.NewSet(base...)
			attrs := append(base, attribute.Int(keys.HTTPStatusCode, tc.Status))
			if tc.Path == "/" {
				attrs = append(attrs, attribute.String(keys.HTTPRoute, "/"))
			}
			if tc.ErrorType != nil {
				attrs = append(attrs, attribute.String(keys.ErrorType, *tc.ErrorType))
			}
			duration := attribute.NewSet(attrs...)
			var data metricdata.ResourceMetrics
			if err := reader.Collect(t.Context(), &data); err != nil {
				t.Fatal(err)
			}
			var activePoints, durationPoints int
			for _, scope := range data.ScopeMetrics {
				for _, m := range scope.Metrics {
					switch m.Name {
					case contract.Metrics.ActiveRequests:
						for _, pt := range m.Data.(metricdata.Sum[int64]).DataPoints {
							activePoints++
							if !pt.Attributes.Equals(&active) || pt.Value != 0 {
								t.Errorf("active=%d %v want zero with %v", pt.Value, pt.Attributes, active)
							}
						}
					case contract.Metrics.Duration:
						for _, pt := range m.Data.(metricdata.Histogram[float64]).DataPoints {
							durationPoints++
							if !pt.Attributes.Equals(&duration) || pt.Count != 1 {
								t.Errorf("duration=%v want one with %v", pt.Attributes, duration)
							}
						}
					}
				}
			}
			if activePoints != 1 || durationPoints != 1 {
				t.Errorf("active=%d duration=%d want one each", activePoints, durationPoints)
			}
			spans := exporter.GetSpans()
			if len(spans) != 1 {
				t.Fatalf("spans=%d want one", len(spans))
			}
			span := spans[0]
			for _, key := range []string{keys.URLScheme, keys.ErrorType} {
				got, ok := spanHasAttr(span.Attributes, key)
				want, present := duration.Value(attribute.Key(key))
				if ok != present || got != want {
					t.Errorf("span %s=%v want %v", key, got, want)
				}
			}
		})
	}
}

func TestFiberSharedHTTPRouteContract(t *testing.T) {
	t.Parallel()
	contract := loadHTTPRouteContract(t)

	client, exporter, reader := newFiberContractClient(t)
	app := fiber.New()
	app.Use(client.Fiber())

	registeredDirect := map[string]bool{}
	groups := map[string]fiber.Router{}
	registeredMounted := map[string]bool{}
	for _, tc := range contract.Cases {
		if !tc.Matched {
			continue
		}
		if tc.Mounted != nil {
			grp, exists := groups[tc.Mounted.FiberPrefix]
			if !exists {
				grp = app.Group(tc.Mounted.FiberPrefix)
				groups[tc.Mounted.FiberPrefix] = grp
			}
			key := tc.Method + "|" + tc.Mounted.FiberPrefix + "|" + tc.Mounted.FiberPath
			if !registeredMounted[key] {
				registeredMounted[key] = true
				grp.Add([]string{tc.Method}, tc.Mounted.FiberPath, func(c fiber.Ctx) error {
					return c.SendStatus(fiber.StatusOK)
				})
			}
			continue
		}
		routePtr := tc.FrameworkRoutes["fiber"]
		if routePtr == nil {
			t.Fatalf("case %s missing fiber route", tc.Name)
		}
		key := tc.Method + "|" + *routePtr
		if !registeredDirect[key] {
			registeredDirect[key] = true
			app.Add([]string{tc.Method}, *routePtr, func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusOK)
			})
		}
	}

	var middlewareCases []httpRouteContractCase
	for _, tc := range contract.Cases {
		resp, err := app.Test(httptest.NewRequest(tc.Method, tc.RequestPath, nil), fiber.TestConfig{Timeout: 0})
		if err != nil {
			t.Fatalf("case %s request failed: %v", tc.Name, err)
		}
		status := resp.StatusCode
		_ = resp.Body.Close()
		if tc.FrameworkBehavior["fiber"] == "rejected_before_middleware" {
			if status != http.StatusNotImplemented {
				t.Errorf("case %s: expected Fiber 501 before middleware, got %d", tc.Name, status)
			}
			continue
		}
		middlewareCases = append(middlewareCases, tc)
	}

	spans := exporter.GetSpans()
	if len(spans) != len(middlewareCases) {
		t.Fatalf("spans=%d want=%d", len(spans), len(middlewareCases))
	}
	for i, tc := range middlewareCases {
		span := spans[i]
		if span.Name != tc.Expect.SpanName {
			t.Errorf("case %s: span.Name=%q want=%q", tc.Name, span.Name, tc.Expect.SpanName)
		}
		methodVal, hasMethod := spanHasAttr(span.Attributes, contract.Attributes.HTTPMethod)
		if !hasMethod || methodVal.AsString() != tc.Expect.HTTPMethod {
			t.Errorf("case %s: span %s=%q (present=%v) want=%q",
				tc.Name, contract.Attributes.HTTPMethod, methodVal.AsString(), hasMethod, tc.Expect.HTTPMethod)
		}
		origVal, hasOrig := spanHasAttr(span.Attributes, contract.Attributes.HTTPMethodOriginal)
		if tc.Expect.HTTPMethodOriginal != nil {
			if !hasOrig || origVal.AsString() != *tc.Expect.HTTPMethodOriginal {
				t.Errorf(
					"case %s: span %s=%q (present=%v) want=%q",
					tc.Name,
					contract.Attributes.HTTPMethodOriginal,
					origVal.AsString(),
					hasOrig,
					*tc.Expect.HTTPMethodOriginal,
				)
			}
		} else if hasOrig {
			t.Errorf(
				"case %s: unexpected span %s=%q",
				tc.Name,
				contract.Attributes.HTTPMethodOriginal,
				origVal.AsString(),
			)
		}
		routeVal, hasRoute := spanHasAttr(span.Attributes, contract.Attributes.HTTPRoute)
		if hasRoute != tc.Expect.HasHTTPRoute {
			t.Errorf("case %s: span has %s=%v (val=%q) want=%v",
				tc.Name, contract.Attributes.HTTPRoute, hasRoute, routeVal.AsString(), tc.Expect.HasHTTPRoute)
		}
		if tc.Expect.HasHTTPRoute {
			wantRoute := *tc.FrameworkRoutes["fiber"]
			if routeVal.AsString() != wantRoute {
				t.Errorf("case %s: span %s=%q want=%q",
					tc.Name, contract.Attributes.HTTPRoute, routeVal.AsString(), wantRoute)
			}
		} else if strings.Contains(span.Name, tc.RequestPath) {
			t.Errorf("case %s: raw path %q leaked into span name %q", tc.Name, tc.RequestPath, span.Name)
		}
	}

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
		t.Fatal(err)
	}
	type dpKey struct {
		method   string
		hasRoute bool
		route    string
	}
	durationCounts := map[dpKey]uint64{}
	exportedMetricNames := map[string]bool{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			exportedMetricNames[m.Name] = true
			if !slices.Contains(contract.Metrics.Allowed, m.Name) {
				t.Errorf("unexpected HTTP server metric exported: %q (allowed=%v)", m.Name, contract.Metrics.Allowed)
			}
			if m.Name != contract.Metrics.Duration {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("metric %s has unexpected type %T", m.Name, m.Data)
			}
			for _, pt := range hist.DataPoints {
				if origVal, hasOrig := pt.Attributes.Value(
					attribute.Key(contract.Attributes.HTTPMethodOriginal),
				); hasOrig {
					t.Errorf(
						"metric point unexpectedly carries %s=%q",
						contract.Attributes.HTTPMethodOriginal,
						origVal.AsString(),
					)
				}
				methodVal, _ := pt.Attributes.Value(attribute.Key(contract.Attributes.HTTPMethod))
				routeVal, hasRoute := pt.Attributes.Value(attribute.Key(contract.Attributes.HTTPRoute))
				routeStr := ""
				if hasRoute {
					routeStr = routeVal.AsString()
				}
				durationCounts[dpKey{
					method:   methodVal.AsString(),
					hasRoute: hasRoute,
					route:    routeStr,
				}] += pt.Count
			}
		}
	}
	for _, wantMetric := range contract.Metrics.Allowed {
		if !exportedMetricNames[wantMetric] {
			t.Errorf("expected HTTP server metric %q was not exported", wantMetric)
		}
	}
	expectedCounts := map[dpKey]uint64{}
	for _, tc := range middlewareCases {
		wantRoute := ""
		if tc.Expect.HasHTTPRoute {
			wantRoute = *tc.FrameworkRoutes["fiber"]
		}
		key := dpKey{method: tc.Expect.HTTPMethod, hasRoute: tc.Expect.HasHTTPRoute, route: wantRoute}
		expectedCounts[key]++
	}
	if len(durationCounts) != len(expectedCounts) {
		t.Fatalf(
			"duration series=%d (%v) want=%d (%v)",
			len(durationCounts),
			durationCounts,
			len(expectedCounts),
			expectedCounts,
		)
	}
	for key, wantCount := range expectedCounts {
		if durationCounts[key] != wantCount {
			t.Errorf(
				"duration count for %+v = %d want %d (all=%v)",
				key,
				durationCounts[key],
				wantCount,
				durationCounts,
			)
		}
	}
}

func TestFiberUnknownMethodNormalizedWhenCustomMethodsAllowed(t *testing.T) {
	t.Parallel()
	contract := loadHTTPRouteContract(t)

	exporter := tracetest.NewInMemoryExporter()
	traceProvider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = traceProvider.Shutdown(context.Background()) })
	reader := sdkmetric.NewManualReader()
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = meterProvider.Shutdown(context.Background()) })

	collector := &errorEventCollector{}
	server := httptest.NewServer(http.HandlerFunc(collector.handler))
	t.Cleanup(server.Close)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := &Client{
		cfg:        Config{ServiceName: "fiber-unknown-method"},
		meter:      meterProvider,
		tracer:     traceProvider,
		logger:     logger,
		propagator: propagation.TraceContext{},
		errorTransport: newErrorTransport(
			newIngestClient(server.URL, "secret", nil),
			logger,
			defaultDeliveryConfig(t),
			nil,
		),
	}

	customMethods := append(slices.Clone(fiber.DefaultMethods), "PROPFIND", "FOO123")
	app := fiber.New(fiber.Config{RequestMethods: customMethods})
	app.Use(client.Fiber())
	app.Add([]string{"PROPFIND"}, "/dav/:id", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Add([]string{"FOO123"}, "/panic-custom", func(fiber.Ctx) error {
		panic("custom method panic")
	})

	for _, tc := range []struct {
		method string
		path   string
		status int
	}{
		{"PROPFIND", "/nope/1", http.StatusNotFound},
		{"FOO123", "/nope/2", http.StatusNotFound},
		{"PROPFIND", "/dav/42", http.StatusOK},
		{"FOO123", "/panic-custom", http.StatusInternalServerError},
	} {
		resp, err := app.Test(httptest.NewRequest(tc.method, tc.path, nil), fiber.TestConfig{Timeout: 0})
		if err != nil {
			t.Fatalf("%s %s failed: %v", tc.method, tc.path, err)
		}
		if resp.StatusCode != tc.status {
			t.Errorf("%s %s status=%d want=%d", tc.method, tc.path, resp.StatusCode, tc.status)
		}
		_ = resp.Body.Close()
	}

	spans := exporter.GetSpans()
	if len(spans) != 4 {
		t.Fatalf("spans=%d want 4", len(spans))
	}
	wantSpans := []struct {
		name     string
		orig     string
		hasRoute bool
		route    string
	}{
		{"HTTP", "PROPFIND", false, ""},
		{"HTTP", "FOO123", false, ""},
		{"HTTP /dav/:id", "PROPFIND", true, "/dav/:id"},
		{"HTTP /panic-custom", "FOO123", true, "/panic-custom"},
	}
	for i, want := range wantSpans {
		span := spans[i]
		if span.Name != want.name {
			t.Errorf("span[%d].Name=%q want=%q", i, span.Name, want.name)
		}
		if v, ok := spanHasAttr(span.Attributes, contract.Attributes.HTTPMethod); !ok || v.AsString() != "_OTHER" {
			t.Errorf("span[%d] %s=%q (ok=%v) want=_OTHER", i, contract.Attributes.HTTPMethod, v.AsString(), ok)
		}
		if v, ok := spanHasAttr(
			span.Attributes,
			contract.Attributes.HTTPMethodOriginal,
		); !ok ||
			v.AsString() != want.orig {
			t.Errorf(
				"span[%d] %s=%q (ok=%v) want=%q",
				i,
				contract.Attributes.HTTPMethodOriginal,
				v.AsString(),
				ok,
				want.orig,
			)
		}
		routeVal, hasRoute := spanHasAttr(span.Attributes, contract.Attributes.HTTPRoute)
		if hasRoute != want.hasRoute || (want.hasRoute && routeVal.AsString() != want.route) {
			t.Errorf(
				"span[%d] %s=(%v,%q) want=(%v,%q)",
				i,
				contract.Attributes.HTTPRoute,
				hasRoute,
				routeVal.AsString(),
				want.hasRoute,
				want.route,
			)
		}
	}

	var collected metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &collected); err != nil {
		t.Fatal(err)
	}
	unmatchedOtherCount := uint64(0)
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != contract.Metrics.Duration {
				continue
			}
			hist := m.Data.(metricdata.Histogram[float64])
			for _, pt := range hist.DataPoints {
				if v, ok := pt.Attributes.Value(
					attribute.Key(contract.Attributes.HTTPMethod),
				); !ok ||
					v.AsString() != "_OTHER" {
					t.Errorf("duration point %s=%q want _OTHER", contract.Attributes.HTTPMethod, v.AsString())
				}
				if orig, hasOrig := pt.Attributes.Value(
					attribute.Key(contract.Attributes.HTTPMethodOriginal),
				); hasOrig {
					t.Errorf(
						"duration point unexpectedly has %s=%q",
						contract.Attributes.HTTPMethodOriginal,
						orig.AsString(),
					)
				}
				if _, hasRoute := pt.Attributes.Value(attribute.Key(contract.Attributes.HTTPRoute)); !hasRoute {
					unmatchedOtherCount += pt.Count
				}
			}
		}
	}
	if unmatchedOtherCount != 2 {
		t.Fatalf("unmatched _OTHER count=%d want 2", unmatchedOtherCount)
	}

	shutdownClient(t, client)
	_, _, events := collector.snapshot()
	if len(events) != 1 {
		t.Fatalf("events=%d want 1", len(events))
	}
	if got := events[0].Tags[contract.Attributes.HTTPMethod]; got != "_OTHER" {
		t.Fatalf("error event tag %s=%q want _OTHER", contract.Attributes.HTTPMethod, got)
	}
	if orig, hasOrig := events[0].Tags[contract.Attributes.HTTPMethodOriginal]; hasOrig {
		t.Fatalf("error event unexpectedly has %s=%q", contract.Attributes.HTTPMethodOriginal, orig)
	}
}

func TestFiberUnmatchedPanicOmitsHTTPRouteTag(t *testing.T) {
	t.Parallel()
	exporter := tracetest.NewInMemoryExporter()
	traceProvider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = traceProvider.Shutdown(context.Background()) })
	meterProvider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader()))
	t.Cleanup(func() { _ = meterProvider.Shutdown(context.Background()) })

	collector := &errorEventCollector{}
	server := httptest.NewServer(http.HandlerFunc(collector.handler))
	t.Cleanup(server.Close)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := &Client{
		cfg:        Config{ServiceName: "fiber-unmatched-panic"},
		meter:      meterProvider,
		tracer:     traceProvider,
		logger:     logger,
		propagator: propagation.TraceContext{},
		errorTransport: newErrorTransport(
			newIngestClient(server.URL, "secret", nil),
			logger,
			defaultDeliveryConfig(t),
			nil,
		),
	}

	app := fiber.New()
	app.Use(client.Fiber())
	app.Use(func(fiber.Ctx) error { panic("middleware panic before match") })

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/no-match/999", nil), fiber.TestConfig{Timeout: 0})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	shutdownClient(t, client)

	_, _, events := collector.snapshot()
	if len(events) != 1 {
		t.Fatalf("events=%d want 1", len(events))
	}
	if route, exists := events[0].Tags["http.route"]; exists {
		t.Fatalf("unmatched error event unexpectedly has http.route=%q", route)
	}
}

func TestKnownHTTPMethodsMatchFixture(t *testing.T) {
	t.Parallel()
	contract := loadHTTPRouteContract(t)
	if len(contract.KnownMethods) == 0 {
		t.Fatal("fixture known_methods is empty")
	}

	for _, m := range contract.KnownMethods {
		gotMethod, gotSpanMethod, gotOriginal := normalizeHTTPMethod(m)
		if gotMethod == "_OTHER" || gotMethod != m || gotSpanMethod != m || gotOriginal != "" {
			t.Errorf(
				"normalizeHTTPMethod(%q) = (%q, %q, %q), want (%q, %q, \"\")",
				m,
				gotMethod,
				gotSpanMethod,
				gotOriginal,
				m,
				m,
			)
		}
	}

	gotSet := make([]string, 0, len(knownHTTPMethods))
	for m := range knownHTTPMethods {
		gotSet = append(gotSet, m)
	}
	slices.Sort(gotSet)
	wantSet := slices.Clone(contract.KnownMethods)
	slices.Sort(wantSet)
	if !slices.Equal(gotSet, wantSet) {
		t.Fatalf("knownHTTPMethods=%v want fixture known_methods=%v", gotSet, wantSet)
	}

	for _, unknown := range []string{"PROPFIND", "FOO123"} {
		gotMethod, gotSpanMethod, gotOriginal := normalizeHTTPMethod(unknown)
		if gotMethod != "_OTHER" || gotSpanMethod != "HTTP" || gotOriginal != unknown {
			t.Errorf(
				"normalizeHTTPMethod(%q) = (%q, %q, %q), want (\"_OTHER\", \"HTTP\", %q)",
				unknown,
				gotMethod,
				gotSpanMethod,
				gotOriginal,
				unknown,
			)
		}
	}
}
