package gateway

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/eimsound/lazy-observe/internal/management"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/selfmetrics"
	"github.com/gofiber/fiber/v3"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func TestMetricsPathContentNegotiation(t *testing.T) {
	store := testStore(t)
	ctx := t.Context()

	bootstrapGeneratedAdmin(t, store)
	project, err := store.ProjectBySlug(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	projectToken, err := store.CreateProjectAPIToken(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	viewerCookie := projectSessionCookie(t, store, project.ID, "neg-viewer", "password-123", meta.ProjectRoleViewer)
	adminCookie := sessionCookie(t, store, "neg-admin", "password-123", meta.RoleAdmin)
	adminID := mustUserID(t, store, "neg-admin")
	_, adminToken, err := store.CreateUserAPIToken(ctx, adminID, "neg-admin-tok")
	if err != nil {
		t.Fatal(err)
	}

	const (
		scrapeBearer = "neg-scrape-secret"
		spaBody      = `<!doctype html><html><body><div id="root">metrics-spa</div></body></html>`
	)
	ui := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte(spaBody)}}

	type expectedKind uint8
	const (
		expectSPA expectedKind = iota
		expectPrometheus
		expectStatusOnly
	)

	type requestCase struct {
		name         string
		method       string
		target       string
		accept       []string
		secFetchDest string
		secFetchMode string
		cookie       *http.Cookie
		bearer       string
		wantKind     expectedKind
		wantStatus   int
	}

	type modeConfig struct {
		name              string
		cfg               MetricsEndpointConfig
		nonBrowserUnauth  int
		nonBrowserAdmin   int
		nonBrowserViewer  int
		nonBrowserBearer  int
		nonBrowserProjTok int
	}

	modes := []modeConfig{
		{
			name:              "disabled",
			cfg:               MetricsEndpointConfig{Enabled: false},
			nonBrowserUnauth:  http.StatusNotFound,
			nonBrowserAdmin:   http.StatusNotFound,
			nonBrowserViewer:  http.StatusNotFound,
			nonBrowserBearer:  http.StatusNotFound,
			nonBrowserProjTok: http.StatusNotFound,
		},
		{
			name:              "enabled-admin-default",
			cfg:               MetricsEndpointConfig{Enabled: true},
			nonBrowserUnauth:  http.StatusUnauthorized,
			nonBrowserAdmin:   http.StatusOK,
			nonBrowserViewer:  http.StatusForbidden,
			nonBrowserBearer:  http.StatusForbidden,
			nonBrowserProjTok: http.StatusForbidden,
		},
		{
			name: "enabled-bearer-token",
			cfg: MetricsEndpointConfig{
				Enabled:     true,
				BearerToken: scrapeBearer,
			},
			nonBrowserUnauth:  http.StatusUnauthorized,
			nonBrowserAdmin:   http.StatusUnauthorized,
			nonBrowserViewer:  http.StatusUnauthorized,
			nonBrowserBearer:  http.StatusOK,
			nonBrowserProjTok: http.StatusUnauthorized,
		},
		{
			name: "enabled-allow-unauthenticated",
			cfg: MetricsEndpointConfig{
				Enabled:              true,
				AllowUnauthenticated: true,
			},
			nonBrowserUnauth:  http.StatusOK,
			nonBrowserAdmin:   http.StatusOK,
			nonBrowserViewer:  http.StatusOK,
			nonBrowserBearer:  http.StatusOK,
			nonBrowserProjTok: http.StatusOK,
		},
	}

	const (
		chromeAccept = "text/html,application/xhtml+xml,application/xml;q=0.9," +
			"image/avif,image/webp,image/apng,*/*;q=0.8"
		firefoxAccept = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
		promAccept    = "application/openmetrics-text;version=1.0.0,text/plain;version=0.0.4;q=0.5,*/*;q=0.1"
		prom3Accept   = "application/openmetrics-text;version=1.0.0;escaping=allow-utf-8;q=0.6," +
			"application/openmetrics-text;version=0.0.1;q=0.5," +
			"text/plain;version=1.0.0;escaping=allow-utf-8;q=0.4," +
			"text/plain;version=0.0.4;q=0.3,*/*;q=0.2"
		vmagentAccept = "text/plain;version=0.0.4;q=1,*/*;q=0.1"
		alloyAccept   = "application/openmetrics-text;version=1.0.0;q=0.5," +
			"application/openmetrics-text;version=0.0.1;q=0.4," +
			"text/plain;version=0.0.4;q=0.3,*/*;q=0.2"
	)

	nonBrowserKind := func(status int) expectedKind {
		if status == http.StatusOK {
			return expectPrometheus
		}
		return expectStatusOnly
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			metricsReg := selfmetrics.New(selfmetrics.Config{})
			gw := newMetadataTestGateway(store, Config{
				Store:           store,
				Tokens:          store,
				Management:      management.New(store),
				WebUI:           ui,
				SelfMetrics:     metricsReg,
				MetricsEndpoint: mode.cfg,
			})
			t.Cleanup(func() { _ = gw.Shutdown() })
			app := gw.App()

			cases := []requestCase{
				// Browser document navigations always receive the SPA shell,
				// never Prometheus exposition, regardless of endpoint mode or credentials.
				{
					name:         "GET chromium navigation anonymous",
					method:       http.MethodGet,
					target:       "/metrics",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					wantKind:     expectSPA,
					wantStatus:   http.StatusOK,
				},
				{
					name:       "GET firefox navigation without Sec-Fetch headers",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{firefoxAccept},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET minimal text/html accept",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET text/html with charset parameter",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html; charset=utf-8"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET multiple Accept header lines including text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"application/xhtml+xml", "text/html"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:         "GET deep link with query params",
					method:       http.MethodGet,
					target:       "/metrics?q=up&run=1",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					wantKind:     expectSPA,
					wantStatus:   http.StatusOK,
				},
				{
					name:         "GET browser navigation with admin session still gets SPA not metrics",
					method:       http.MethodGet,
					target:       "/metrics",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					cookie:       adminCookie,
					wantKind:     expectSPA,
					wantStatus:   http.StatusOK,
				},
				{
					name:         "GET browser navigation with valid scrape bearer still gets SPA not metrics",
					method:       http.MethodGet,
					target:       "/metrics",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					bearer:       scrapeBearer,
					wantKind:     expectSPA,
					wantStatus:   http.StatusOK,
				},
				{
					name:       "GET legacy Java default Accept gets SPA",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html, image/gif, image/jpeg, *; q=.2, */*; q=.2"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET text/plain version 1.0.0 with low-q text/html gets SPA",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain;version=1.0.0, text/html;q=0.1"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET text/html before text/plain at equal weight gets SPA",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html, text/plain"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET uppercase TEXT/HTML accept gets SPA",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"TEXT/HTML"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET uppercase CHARSET=UTF-8 parameter matches text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html; CHARSET=UTF-8"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET accept-ext parameter after q does not reject text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0.8;ext=1, text/plain;q=0.5"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET */* and text/html at equal weight gets SPA",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"*/*, text/html"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET text/* and text/html at equal weight gets SPA",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/*, text/html"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET text/html;q=0.5 with */*;q=0 gets SPA",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0.5, */*;q=0"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET duplicate text/html with q=0.1 and q=0.9 beats text/plain;q=0.5",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0.1, text/html;q=0.9, text/plain;q=0.5"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET demoted text/html tie with text/plain prefers text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain;q=0.5, text/html;q=0.8, text/html;charset=utf-8;q=0.5"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET demoted text/plain version 0.0.4 loses to text/html;q=0.3",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain, text/plain;version=0.0.4;q=0.2, text/html;q=0.3"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET versioned text/plain overrides generic rejection and beats text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain;q=0, text/plain;version=0.0.4;q=0.4, text/html;q=0.3"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET explicit rejection of text/plain overrides text wildcard",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0.3, text/*, text/plain;q=0"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET out-of-range q=2 defaults to 1 and beats lower-weight text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain;q=0.5,text/html;q=2"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET multiple Accept header lines prefer higher-q text/html;charset=utf-8",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain;version=0.0.4;q=0.5", "text/html;charset=utf-8;q=0.9"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET quoted matching charset and version parameters prefer text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{`text/html; charset="utf-8", text/plain; version="0.0.4"; q=0.5`},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET escaped character in quoted charset matches text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{`text/html; charset="utf\-8", text/plain; q=0.5`},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET quoted accept-ext with escaped quote and comma after q keeps text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{`text/html; q=0.8; ext="a\",b", text/plain; q=0.5`},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET q=1.000 text/html beats q=0.999 text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain; q=0.999, text/html; q=1.000"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET invalid q on text/html defaults to 1.0 and beats text/plain;q=0.5",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html; q=invalid, text/plain; q=0.5"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:       "GET scientific-notation q=1e-1 on text/html defaults to 1.0 and beats text/plain;q=0.5",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=1e-1,text/plain;q=0.5"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},
				{
					name:         "GET mixed-case Sec-Fetch headers Document/Navigate get SPA",
					method:       http.MethodGet,
					target:       "/metrics",
					accept:       []string{chromeAccept},
					secFetchDest: "Document",
					secFetchMode: "Navigate",
					wantKind:     expectSPA,
					wantStatus:   http.StatusOK,
				},
				{
					name:         "HEAD browser navigation gets 200 HTML shell headers",
					method:       http.MethodHead,
					target:       "/metrics",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					wantKind:     expectSPA,
					wantStatus:   http.StatusOK,
				},
				{
					name:       "HEAD browser navigation without Sec-Fetch headers",
					method:     http.MethodHead,
					target:     "/metrics",
					accept:     []string{"text/html"},
					wantKind:   expectSPA,
					wantStatus: http.StatusOK,
				},

				// Scraper and non-document requests keep today's contract exactly, never HTML.
				{
					name:       "GET prometheus scraper anonymous",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{promAccept},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET prometheus scraper admin token",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{promAccept},
					bearer:     adminToken,
					wantKind:   nonBrowserKind(mode.nonBrowserAdmin),
					wantStatus: mode.nonBrowserAdmin,
				},
				{
					name:       "GET prometheus scraper admin session",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{promAccept},
					cookie:     adminCookie,
					wantKind:   nonBrowserKind(mode.nonBrowserAdmin),
					wantStatus: mode.nonBrowserAdmin,
				},
				{
					name:       "GET prometheus scraper viewer session",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{promAccept},
					cookie:     viewerCookie,
					wantKind:   nonBrowserKind(mode.nonBrowserViewer),
					wantStatus: mode.nonBrowserViewer,
				},
				{
					name:       "GET prometheus scraper project token",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{promAccept},
					bearer:     projectToken,
					wantKind:   nonBrowserKind(mode.nonBrowserProjTok),
					wantStatus: mode.nonBrowserProjTok,
				},
				{
					name:       "GET prometheus scraper static bearer token",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{promAccept},
					bearer:     scrapeBearer,
					wantKind:   nonBrowserKind(mode.nonBrowserBearer),
					wantStatus: mode.nonBrowserBearer,
				},
				{
					name:       "GET prometheus 3 / OTel collector scraper",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{prom3Accept},
					bearer:     scrapeBearer,
					wantKind:   nonBrowserKind(mode.nonBrowserBearer),
					wantStatus: mode.nonBrowserBearer,
				},
				{
					name:       "GET vmagent scraper",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{vmagentAccept},
					bearer:     scrapeBearer,
					wantKind:   nonBrowserKind(mode.nonBrowserBearer),
					wantStatus: mode.nonBrowserBearer,
				},
				{
					name:       "GET grafana alloy scraper",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{alloyAccept},
					bearer:     scrapeBearer,
					wantKind:   nonBrowserKind(mode.nonBrowserBearer),
					wantStatus: mode.nonBrowserBearer,
				},
				{
					name:       "GET curl wildcard accept",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"*/*"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET absent accept",
					method:     http.MethodGet,
					target:     "/metrics",
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/* wildcard is not explicit text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/*"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/* with text/plain rejected is still not explicit text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/*;q=0.5, text/plain;q=0"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET */* with text/plain rejected is still not explicit text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"*/*, text/plain;q=0"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/html;q=0 is rejected",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/html;q=0 with */*;q=0.8 is not HTML",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0, */*;q=0.8"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/plain preferred over text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain, text/html;q=0.5"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/plain version 0.0.4 preferred over text/html;q=0.9",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain;version=0.0.4, text/html;q=0.9"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/plain version 0.0.4;q=0.5 preferred over text/html;q=0.1",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain;version=0.0.4;q=0.5, text/html;q=0.1"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/html;q=0.1 with */*;q=0.9 prefers text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0.1, */*;q=0.9"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/html;q=0.1 with text/*;q=0.9 prefers text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0.1, text/*;q=0.9"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/plain version 1.0.0 with text/html;q=0.1 and */*;q=0.2 prefers text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain;version=1.0.0, text/html;q=0.1, */*;q=0.2"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/plain before text/html at equal weight prefers text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain, text/html"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/html and text/plain;version=0.0.4 at equal weight prefers text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html, text/plain;version=0.0.4"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/html;level=1 is ignored and not HTML",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;level=1"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/html;charset=iso-8859-1 is ignored and not HTML",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;charset=iso-8859-1"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/html;level=1 with */*;q=0.1 prefers first offer text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;level=1, */*;q=0.1"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET duplicate text/html with q=0.9 and q=0 is rejected",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0.9, text/html;q=0"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET equal-weight text/html and text/plain demoted by higher wildcard prefers first offer text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0.5, text/plain;q=0.5, */*;q=0.9"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET quoted comma parameter mentioning text/html is not HTML",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{`application/x-test;param="a,text/html;b", text/plain;q=0, */*;q=0.5`},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET escaped quote inside parameter hiding text/html is not HTML",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{`application/x;p="a\",text/html,b", */*, text/plain;q=0`},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET text/html5 with text/* and text/plain;q=0 is not HTML",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html5, text/*, text/plain;q=0"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET multiple Accept header lines prefer higher-q text/plain;version=0.0.4",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;q=0.5", "text/plain;version=0.0.4;q=0.9"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET multiple Accept header lines break equal-q tie by line order",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain;q=0.5", "text/html;q=0.5"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET multiple Accept header lines let q=0 reject earlier wildcard",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"*/*;q=0.8", "text/html;q=0"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET quoted text/plain version=0.0.4 beats text/html;q=0.9",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{`text/plain; version="0.0.4", text/html; q=0.9`},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET quoted unmatched param with semicolon and comma ignores text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{`text/html; title="a;q=0,b"; q=0.9, text/plain; q=0.5`},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET uppercase Q=0.000 rejects text/html over */*;q=0.5",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html; Q=0.000, */*; q=0.5"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET unterminated quoted charset parameter ignores text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{`text/html; charset="utf-8`},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET malformed parameter without equals ignores text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;foo"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET malformed parameter without equals before q ignores text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html;foo;q=0.5"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET out-of-range q=2 on text/html defaults to 1.0 and loses tie to earlier text/plain",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/plain,text/html;q=2"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET quoted q=0 rejects text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{`text/html;q="0"`},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:       "GET spaced q = 0 rejects text/html",
					method:     http.MethodGet,
					target:     "/metrics",
					accept:     []string{"text/html; q = 0"},
					wantKind:   nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus: mode.nonBrowserUnauth,
				},
				{
					name:         "GET fetch() with Sec-Fetch-Dest empty is not document navigation",
					method:       http.MethodGet,
					target:       "/metrics",
					accept:       []string{"text/html"},
					secFetchDest: "empty",
					secFetchMode: "cors",
					wantKind:     nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus:   mode.nonBrowserUnauth,
				},
				{
					name:         "GET Sec-Fetch-Dest empty without Sec-Fetch-Mode is not document navigation",
					method:       http.MethodGet,
					target:       "/metrics",
					accept:       []string{"text/html"},
					secFetchDest: "empty",
					wantKind:     nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus:   mode.nonBrowserUnauth,
				},
				{
					name:         "GET iframe navigation with Sec-Fetch-Dest iframe and Sec-Fetch-Mode navigate is not document navigation",
					method:       http.MethodGet,
					target:       "/metrics",
					accept:       []string{chromeAccept},
					secFetchDest: "iframe",
					secFetchMode: "navigate",
					wantKind:     nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus:   mode.nonBrowserUnauth,
				},
				{
					name:         "GET fetch() with Sec-Fetch-Mode same-origin is not document navigation",
					method:       http.MethodGet,
					target:       "/metrics",
					accept:       []string{"text/html"},
					secFetchMode: "same-origin",
					wantKind:     nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus:   mode.nonBrowserUnauth,
				},

				// Non-browser HEAD requests never serve HTML or metrics (matches DisableHeadAutoRegister).
				{
					name:       "HEAD prometheus scraper returns 404",
					method:     http.MethodHead,
					target:     "/metrics",
					accept:     []string{promAccept},
					wantKind:   expectStatusOnly,
					wantStatus: http.StatusNotFound,
				},
				{
					name:       "HEAD wildcard accept returns 404",
					method:     http.MethodHead,
					target:     "/metrics",
					accept:     []string{"*/*"},
					wantKind:   expectStatusOnly,
					wantStatus: http.StatusNotFound,
				},
				{
					name:       "HEAD absent accept returns 404",
					method:     http.MethodHead,
					target:     "/metrics",
					wantKind:   expectStatusOnly,
					wantStatus: http.StatusNotFound,
				},
				{
					name:       "HEAD text/html;q=0 returns 404",
					method:     http.MethodHead,
					target:     "/metrics",
					accept:     []string{"text/html;q=0"},
					wantKind:   expectStatusOnly,
					wantStatus: http.StatusNotFound,
				},

				// Non-GET/HEAD methods never receive HTML even with browser navigation headers.
				{
					name:         "POST browser navigation returns 404",
					method:       http.MethodPost,
					target:       "/metrics",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					wantKind:     expectStatusOnly,
					wantStatus:   http.StatusNotFound,
				},

				// Trailing slash /metrics/ is not negotiated for the console; it behaves as the metrics endpoint.
				{
					name:         "GET /metrics/ browser navigation anonymous behaves as metrics endpoint",
					method:       http.MethodGet,
					target:       "/metrics/",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					wantKind:     nonBrowserKind(mode.nonBrowserUnauth),
					wantStatus:   mode.nonBrowserUnauth,
				},
				{
					name:         "GET /metrics/ browser navigation admin session behaves as metrics endpoint",
					method:       http.MethodGet,
					target:       "/metrics/",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					cookie:       adminCookie,
					wantKind:     nonBrowserKind(mode.nonBrowserAdmin),
					wantStatus:   mode.nonBrowserAdmin,
				},
				{
					name:         "GET /metrics/ browser navigation scrape bearer behaves as metrics endpoint",
					method:       http.MethodGet,
					target:       "/metrics/",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					bearer:       scrapeBearer,
					wantKind:     nonBrowserKind(mode.nonBrowserBearer),
					wantStatus:   mode.nonBrowserBearer,
				},
				{
					name:         "HEAD /metrics/ browser navigation returns 404",
					method:       http.MethodHead,
					target:       "/metrics/",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					wantKind:     expectStatusOnly,
					wantStatus:   http.StatusNotFound,
				},

				// Sub-paths under /metrics/ always return 404 even for browser document navigations.
				{
					name:         "GET /metrics/x browser navigation returns 404",
					method:       http.MethodGet,
					target:       "/metrics/x",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					wantKind:     expectStatusOnly,
					wantStatus:   http.StatusNotFound,
				},
				{
					name:         "HEAD /metrics/x browser navigation returns 404",
					method:       http.MethodHead,
					target:       "/metrics/x",
					accept:       []string{chromeAccept},
					secFetchDest: "document",
					secFetchMode: "navigate",
					wantKind:     expectStatusOnly,
					wantStatus:   http.StatusNotFound,
				},
				{
					name:       "GET /metrics/x scraper returns 404",
					method:     http.MethodGet,
					target:     "/metrics/x",
					accept:     []string{promAccept},
					wantKind:   expectStatusOnly,
					wantStatus: http.StatusNotFound,
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					req := httptest.NewRequest(tc.method, tc.target, nil)
					for _, a := range tc.accept {
						req.Header.Add("Accept", a)
					}
					if tc.secFetchDest != "" {
						req.Header.Set("Sec-Fetch-Dest", tc.secFetchDest)
					}
					if tc.secFetchMode != "" {
						req.Header.Set("Sec-Fetch-Mode", tc.secFetchMode)
					}
					if tc.cookie != nil {
						req.AddCookie(tc.cookie)
					}
					if tc.bearer != "" {
						req.Header.Set("Authorization", "Bearer "+tc.bearer)
					}

					resp, err := app.Test(req)
					if err != nil {
						t.Fatalf("%s %s failed: %v", tc.method, tc.target, err)
					}
					body, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()

					if resp.StatusCode != tc.wantStatus {
						t.Fatalf(
							"status=%d want=%d content-type=%q body=%q",
							resp.StatusCode, tc.wantStatus, resp.Header.Get("Content-Type"), string(body),
						)
					}

					reqPath, _, _ := strings.Cut(tc.target, "?")
					if reqPath == "/metrics" && (tc.method == http.MethodGet || tc.method == http.MethodHead) {
						assertMetricsVaryHeaders(t, resp)
					}

					switch tc.wantKind {
					case expectSPA:
						ct := resp.Header.Get("Content-Type")
						if !strings.HasPrefix(ct, "text/html") {
							t.Fatalf("SPA Content-Type=%q want text/html", ct)
						}
						if tc.method == http.MethodHead {
							if len(body) != 0 {
								t.Fatalf("HEAD SPA body=%q want empty", string(body))
							}
						} else {
							if string(body) != spaBody {
								t.Fatalf("SPA body=%q want %q", string(body), spaBody)
							}
							if strings.Contains(string(body), "lazy_observe_") {
								t.Fatalf("SPA response leaked Prometheus metrics: %q", string(body))
							}
						}
					case expectPrometheus:
						ct := resp.Header.Get("Content-Type")
						if ct != selfmetrics.ContentType {
							t.Fatalf("metrics Content-Type=%q want %q", ct, selfmetrics.ContentType)
						}
						if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
							t.Fatalf("metrics Cache-Control=%q want %q", cc, "no-store")
						}
						if strings.Contains(string(body), "metrics-spa") || strings.Contains(string(body), "<html") {
							t.Fatalf("metrics response leaked HTML: %q", string(body))
						}
						parser := expfmt.NewTextParser(model.UTF8Validation)
						if _, err := parser.TextToMetricFamilies(strings.NewReader(string(body))); err != nil {
							t.Fatalf("invalid prometheus body: %v", err)
						}
					case expectStatusOnly:
						ct := resp.Header.Get("Content-Type")
						if strings.HasPrefix(ct, "text/html") || strings.Contains(string(body), "metrics-spa") {
							t.Fatalf("non-browser request unexpectedly received HTML: ct=%q body=%q", ct, string(body))
						}
					}
				})
			}
		})
	}
}

func TestMetricsPathContentNegotiationWithWebUIDisabled(t *testing.T) {
	store := testStore(t)
	ctx := t.Context()
	bootstrapGeneratedAdmin(t, store)
	project, err := store.ProjectBySlug(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	adminCookie := sessionCookie(t, store, "headless-admin", "password-123", meta.RoleAdmin)
	viewerCookie := projectSessionCookie(
		t,
		store,
		project.ID,
		"headless-viewer",
		"password-123",
		meta.ProjectRoleViewer,
	)

	t.Run("disabled metrics and disabled WebUI returns 404", func(t *testing.T) {
		gw := newMetadataTestGateway(store, Config{
			Store:        store,
			Tokens:       store,
			Management:   management.New(store),
			DisableWebUI: true,
		})
		t.Cleanup(func() { _ = gw.Shutdown() })
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			req := httptest.NewRequest(method, "/metrics", nil)
			req.Header.Set("Accept", "text/html")
			resp, err := gw.App().Test(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("%s status=%d want 404", method, resp.StatusCode)
			}
			if vary := resp.Header.Values("Vary"); len(vary) != 0 {
				t.Fatalf("%s 404 Vary=%q want absent when WebUI is disabled", method, strings.Join(vary, ", "))
			}
		}
	})

	t.Run("enabled metrics and disabled WebUI serves metrics even for text/html", func(t *testing.T) {
		gw := newMetadataTestGateway(store, Config{
			Store:           store,
			Tokens:          store,
			Management:      management.New(store),
			DisableWebUI:    true,
			MetricsEndpoint: MetricsEndpointConfig{Enabled: true},
		})
		t.Cleanup(func() { _ = gw.Shutdown() })

		unauthReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		unauthReq.Header.Set("Accept", "text/html")
		unauthResp, err := gw.App().Test(unauthReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = unauthResp.Body.Close()
		if unauthResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth status=%d want 401", unauthResp.StatusCode)
		}
		if vary := unauthResp.Header.Values("Vary"); len(vary) != 0 {
			t.Fatalf("unauth 401 Vary=%q want absent when WebUI is disabled", strings.Join(vary, ", "))
		}

		viewerReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		viewerReq.Header.Set("Accept", "text/html")
		viewerReq.AddCookie(viewerCookie)
		viewerResp, err := gw.App().Test(viewerReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = viewerResp.Body.Close()
		if viewerResp.StatusCode != http.StatusForbidden {
			t.Fatalf("viewer status=%d want 403", viewerResp.StatusCode)
		}
		if vary := viewerResp.Header.Values("Vary"); len(vary) != 0 {
			t.Fatalf("viewer 403 Vary=%q want absent when WebUI is disabled", strings.Join(vary, ", "))
		}

		for _, method := range []string{http.MethodHead, http.MethodPost} {
			req := httptest.NewRequest(method, "/metrics", nil)
			req.Header.Set("Accept", "text/html")
			req.AddCookie(adminCookie)
			resp, err := gw.App().Test(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("%s status=%d want 404", method, resp.StatusCode)
			}
			if vary := resp.Header.Values("Vary"); len(vary) != 0 {
				t.Fatalf("%s 404 Vary=%q want absent when WebUI is disabled", method, strings.Join(vary, ", "))
			}
		}

		adminReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		adminReq.Header.Set("Accept", "text/html")
		adminReq.AddCookie(adminCookie)
		adminResp, err := gw.App().Test(adminReq)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(adminResp.Body)
		_ = adminResp.Body.Close()
		if adminResp.StatusCode != http.StatusOK || adminResp.Header.Get("Content-Type") != selfmetrics.ContentType {
			t.Fatalf(
				"admin status=%d ct=%q body=%q",
				adminResp.StatusCode, adminResp.Header.Get("Content-Type"), string(body),
			)
		}
		if cc := adminResp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("admin Cache-Control=%q want %q", cc, "no-store")
		}
		assertMetricsVaryHeaders(t, adminResp)
	})
}

func assertMetricsVaryHeaders(t *testing.T, resp *http.Response) {
	t.Helper()
	got := make(map[string]bool)
	for _, raw := range resp.Header.Values("Vary") {
		for _, field := range strings.Split(raw, ",") {
			if token := strings.ToLower(strings.TrimSpace(field)); token != "" {
				got[token] = true
			}
		}
	}
	for _, want := range []string{"Accept", "Sec-Fetch-Dest", "Sec-Fetch-Mode"} {
		if !got[strings.ToLower(want)] {
			t.Fatalf("Vary=%q missing %q", strings.Join(resp.Header.Values("Vary"), ", "), want)
		}
	}
}

func TestMetricsBrowserNavigationRecordedUnderPublicSurface(t *testing.T) {
	store := testStore(t)
	ui := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html>SPA</html>")}}

	for _, enabled := range []bool{false, true} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			metricsReg := selfmetrics.New(selfmetrics.Config{})
			gw := newMetadataTestGateway(store, Config{
				Store:           store,
				Tokens:          store,
				Management:      management.New(store),
				WebUI:           ui,
				SelfMetrics:     metricsReg,
				MetricsEndpoint: MetricsEndpointConfig{Enabled: enabled, AllowUnauthenticated: enabled},
			})
			t.Cleanup(func() { _ = gw.Shutdown() })

			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
			req.Header.Set("Sec-Fetch-Dest", "document")
			req.Header.Set("Sec-Fetch-Mode", "navigate")
			resp, err := gw.App().Test(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d want 200", resp.StatusCode)
			}

			var buf bytes.Buffer
			if err := metricsReg.WritePrometheus(&buf); err != nil {
				t.Fatal(err)
			}
			text := buf.String()
			if !strings.Contains(text, `lazy_observe_http_requests_total{status_class="2xx",surface="public"} 1`) {
				t.Fatalf("expected browser /metrics navigation under surface=public, got:\n%s", text)
			}
			for _, statusClass := range []string{"2xx", "4xx", "5xx"} {
				wantZero := `lazy_observe_http_requests_total{status_class="` + statusClass + `",surface="metrics"} 0`
				if !strings.Contains(text, wantZero) {
					t.Fatalf("expected %s to stay 0, got:\n%s", wantZero, text)
				}
			}
		})
	}
}

func TestMetricsPathContentNegotiationConcurrent(t *testing.T) {
	store := testStore(t)
	const spaBody = `<!doctype html><html><body><div id="root">metrics-spa</div></body></html>`
	ui := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte(spaBody)}}
	metricsReg := selfmetrics.New(selfmetrics.Config{})
	gw := newMetadataTestGateway(store, Config{
		Store:           store,
		Tokens:          store,
		Management:      management.New(store),
		WebUI:           ui,
		SelfMetrics:     metricsReg,
		MetricsEndpoint: MetricsEndpointConfig{Enabled: true, AllowUnauthenticated: true},
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	app := gw.App()

	// Warm up Fiber's startupProcess and header hook before concurrent requests.
	warmReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	warmReq.Header.Set("Accept", "*/*")
	warmResp, err := app.Test(warmReq, fiber.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("warmup request failed: %v", err)
	}
	_, _ = io.ReadAll(warmResp.Body)
	_ = warmResp.Body.Close()
	if warmResp.StatusCode != http.StatusOK {
		t.Fatalf("warmup status=%d want 200", warmResp.StatusCode)
	}

	type scenario struct {
		name     string
		accept   []string
		wantHTML bool
	}
	scenarios := []scenario{
		{
			name:     "plain version 0.0.4",
			accept:   []string{"text/plain;version=0.0.4"},
			wantHTML: false,
		},
		{
			name:     "html charset utf-8",
			accept:   []string{"text/html;charset=utf-8"},
			wantHTML: true,
		},
		{
			name:     "html level=1 ignored",
			accept:   []string{"text/html;level=1"},
			wantHTML: false,
		},
		{
			name:     "plain version 1.0.0 ignored",
			accept:   []string{"text/plain;version=1.0.0"},
			wantHTML: false,
		},
		{
			name:     "plain version 1.0.0 with low-q html",
			accept:   []string{"text/plain;version=1.0.0, text/html;q=0.1"},
			wantHTML: true,
		},
		{
			name:     "low-q html with high-q wildcard",
			accept:   []string{"text/html;q=0.1, */*;q=0.9"},
			wantHTML: false,
		},
		{
			name:     "html before plain",
			accept:   []string{"text/html, text/plain"},
			wantHTML: true,
		},
		{
			name:     "plain before html",
			accept:   []string{"text/plain, text/html"},
			wantHTML: false,
		},
		{
			name:     "demoted plain 0.0.4 loses to html",
			accept:   []string{"text/plain, text/plain;version=0.0.4;q=0.2, text/html;q=0.3"},
			wantHTML: true,
		},
		{
			name:     "html5 wildcard plain rejected",
			accept:   []string{"text/html5, text/*, text/plain;q=0"},
			wantHTML: false,
		},
		{
			name:     "multi-line html preferred",
			accept:   []string{"text/plain;version=0.0.4;q=0.5", "text/html;charset=utf-8;q=0.9"},
			wantHTML: true,
		},
		{
			name:     "multi-line plain preferred",
			accept:   []string{"text/html;q=0.5", "text/plain;version=0.0.4;q=0.9"},
			wantHTML: false,
		},
		{
			name:     "quoted matching params html wins",
			accept:   []string{`text/html; charset="utf-8", text/plain; version="0.0.4"; q=0.5`},
			wantHTML: true,
		},
		{
			name:     "quoted unmatched param ignored",
			accept:   []string{`text/html; title="a;q=0,b"; q=0.9, text/plain; q=0.5`},
			wantHTML: false,
		},
		{
			name:     "html level=1 with wildcard",
			accept:   []string{"text/html;level=1, */*;q=0.1"},
			wantHTML: false,
		},
		{
			name:     "html with accept-ext after q",
			accept:   []string{"text/html;q=0.8;ext=1, text/plain;q=0.5"},
			wantHTML: true,
		},
	}

	const (
		workers    = 16
		iterations = 32
	)
	errCh := make(chan string, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := range iterations {
				sc := scenarios[(workerID*7+i)%len(scenarios)]
				req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
				for _, line := range sc.accept {
					req.Header.Add("Accept", line)
				}
				resp, err := app.Test(req, fiber.TestConfig{Timeout: 15 * time.Second, FailOnTimeout: true})
				if err != nil {
					errCh <- fmt.Sprintf("worker=%d iter=%d scenario=%q err=%v", workerID, i, sc.name, err)
					return
				}
				body, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if readErr != nil {
					errCh <- fmt.Sprintf("worker=%d iter=%d scenario=%q readErr=%v", workerID, i, sc.name, readErr)
					return
				}
				if resp.StatusCode != http.StatusOK {
					errCh <- fmt.Sprintf(
						"worker=%d iter=%d scenario=%q status=%d want=200",
						workerID, i, sc.name, resp.StatusCode,
					)
					return
				}
				gotVary := make(map[string]bool)
				for _, raw := range resp.Header.Values("Vary") {
					for _, field := range strings.Split(raw, ",") {
						if token := strings.ToLower(strings.TrimSpace(field)); token != "" {
							gotVary[token] = true
						}
					}
				}
				for _, want := range []string{"accept", "sec-fetch-dest", "sec-fetch-mode"} {
					if !gotVary[want] {
						errCh <- fmt.Sprintf(
							"worker=%d iter=%d scenario=%q Vary=%q missing %q",
							workerID, i, sc.name, strings.Join(resp.Header.Values("Vary"), ", "), want,
						)
						return
					}
				}
				ct := resp.Header.Get("Content-Type")
				if sc.wantHTML {
					if !strings.HasPrefix(ct, "text/html") || string(body) != spaBody ||
						strings.Contains(string(body), "lazy_observe_") {
						errCh <- fmt.Sprintf(
							"worker=%d iter=%d scenario=%q want HTML got ct=%q body=%q",
							workerID, i, sc.name, ct, string(body),
						)
						return
					}
				} else {
					cc := resp.Header.Get("Cache-Control")
					if ct != selfmetrics.ContentType || cc != "no-store" ||
						strings.Contains(string(body), "metrics-spa") ||
						strings.Contains(string(body), "<html") ||
						!strings.Contains(string(body), "lazy_observe_") {
						errCh <- fmt.Sprintf(
							"worker=%d iter=%d scenario=%q want Prometheus got ct=%q cc=%q bodyPrefix=%q",
							workerID, i, sc.name, ct, cc, string(body[:min(len(body), 120)]),
						)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}

func TestMetricsPathContentNegotiationCompatibilityBoundaries(t *testing.T) {
	t.Run("negotiateAcceptOffer strict boundary cases", func(t *testing.T) {
		cases := []struct {
			name   string
			accept string
			want   string
		}{
			{
				name:   "malformed param without equals",
				accept: "text/html;foo",
				want:   "",
			},
			{
				name:   "malformed param without equals before q",
				accept: "text/html;foo;q=0.5",
				want:   "",
			},
			{
				name:   "scientific notation q defaults to 1.0",
				accept: "text/html;q=1e-1,text/plain;q=0.5",
				want:   fiber.MIMETextHTMLCharsetUTF8,
			},
			{
				name:   "out-of-range q=2 defaults to 1.0 and ties behind earlier text/plain",
				accept: "text/plain,text/html;q=2",
				want:   selfmetrics.ContentType,
			},
			{
				name:   "quoted q=0 rejects text/html",
				accept: `text/html;q="0"`,
				want:   "",
			},
			{
				name:   "spaced q = 0 rejects text/html",
				accept: "text/html; q = 0",
				want:   "",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := negotiateAcceptOffer(tc.accept, metricsNegotiationOffers)
				if got != tc.want {
					t.Fatalf("negotiateAcceptOffer(%q) = %q, want %q", tc.accept, got, tc.want)
				}
			})
		}
	})

	t.Run("consumeQuotedParamValue", func(t *testing.T) {
		cases := []struct {
			name     string
			input    string
			wantVal  string
			wantRest string
			wantOK   bool
		}{
			{
				name:     "empty quoted string",
				input:    `""`,
				wantVal:  "",
				wantRest: "",
				wantOK:   true,
			},
			{
				name:     "unescaped with trailing param",
				input:    `"utf-8"; q=0.9`,
				wantVal:  "utf-8",
				wantRest: " q=0.9",
				wantOK:   true,
			},
			{
				name:     "escaped character",
				input:    `"utf\-8"`,
				wantVal:  "utf-8",
				wantRest: "",
				wantOK:   true,
			},
			{
				name:     "escaped quote and backslash with whitespace before semicolon",
				input:    `"a\"b\\c"  ; next=1`,
				wantVal:  `a"b\c`,
				wantRest: " next=1",
				wantOK:   true,
			},
			{
				name:   "invalid trailing characters",
				input:  `"foo"bar`,
				wantOK: false,
			},
			{
				name:   "unterminated escaped quote",
				input:  `"foo\"`,
				wantOK: false,
			},
			{
				name:   "trailing lone backslash",
				input:  `"foo\`,
				wantOK: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotVal, gotRest, gotOK := consumeQuotedParamValue(tc.input)
				if gotOK != tc.wantOK || gotVal != tc.wantVal || gotRest != tc.wantRest {
					t.Fatalf(
						"consumeQuotedParamValue(%q) = (%q, %q, %v), want (%q, %q, %v)",
						tc.input, gotVal, gotRest, gotOK, tc.wantVal, tc.wantRest, tc.wantOK,
					)
				}
			})
		}
	})
}

func TestMetricsPathContentNegotiationQuotedParamAllocation(t *testing.T) {
	type family struct {
		name   string
		param  string
		counts []int
	}
	families := []family{
		{
			name:   "unescaped_empty",
			param:  `;a=""`,
			counts: []int{200, 400, 800, 1600},
		},
		{
			name:   "unescaped_short",
			param:  `;a="x"`,
			counts: []int{166, 333, 666, 1333},
		},
		{
			name:   "escaped_quote",
			param:  `;a="x\"y"`,
			counts: []int{111, 222, 444, 888},
		},
	}

	const runs = 64
	for _, fam := range families {
		t.Run(fam.name, func(t *testing.T) {
			for _, count := range fam.counts {
				header := "text/html" + strings.Repeat(fam.param, count)
				if got := negotiateAcceptOffer(header, metricsNegotiationOffers); got != "" {
					t.Fatalf("warmup negotiateAcceptOffer len=%d = %q, want empty", len(header), got)
				}
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				for range runs {
					if got := negotiateAcceptOffer(header, metricsNegotiationOffers); got != "" {
						t.Fatalf("negotiateAcceptOffer len=%d = %q, want empty", len(header), got)
					}
				}
				runtime.ReadMemStats(&after)
				bytesPerCall := (after.TotalAlloc - before.TotalAlloc) / runs
				t.Logf("%s len=%d B: %d B/call", fam.name, len(header), bytesPerCall)

				maxBytes := uint64(len(header)) * 16
				if bytesPerCall > maxBytes {
					t.Errorf(
						"%s len=%d B allocated %d B/call, want <= %d B/call",
						fam.name, len(header), bytesPerCall, maxBytes,
					)
				}
			}
		})
	}
}
