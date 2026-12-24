package gateway

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/eimsound/lazy-observe/internal/ingestlimit"
	"github.com/eimsound/lazy-observe/internal/selfmetrics"
	"github.com/gofiber/fiber/v3"
)

const surfaceLocal = "lazy-observe.http-surface"

// MetricsEndpointConfig controls exposition and authentication of GET /metrics.
type MetricsEndpointConfig struct {
	Enabled              bool
	BearerToken          string
	AllowUnauthenticated bool
}

type metricsEndpointState struct {
	enabled              bool
	requireBearerToken   bool
	hasBearerToken       bool
	bearerTokenHash      [32]byte
	allowUnauthenticated bool
}

func newMetricsEndpointState(cfg MetricsEndpointConfig) metricsEndpointState {
	state := metricsEndpointState{
		enabled:              cfg.Enabled,
		allowUnauthenticated: cfg.AllowUnauthenticated,
	}
	if cfg.BearerToken != "" {
		// Fail-closed: any non-empty bearer token input (including whitespace-only
		// values from callers bypassing Config.Validate) disables unauthenticated
		// access and enforces the bearer-token auth mode.
		state.allowUnauthenticated = false
		state.requireBearerToken = true
		if token := strings.TrimSpace(cfg.BearerToken); token != "" {
			state.hasBearerToken = true
			state.bearerTokenHash = sha256.Sum256([]byte(token))
		}
	}
	return state
}

func (s metricsEndpointState) routePolicy() routePolicy {
	if s.requireBearerToken {
		return routePolicy{auth: authMetricsScrapeToken}
	}
	if s.allowUnauthenticated {
		return routePolicy{auth: authPublic}
	}
	return routePolicy{auth: authUser, role: roleAdmin}
}

func (g *Gateway) metricsScrapeTokenMiddleware(c fiber.Ctx) error {
	if !g.metricsEndpoint.hasBearerToken {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	token := bearerCredential(c)
	if token == "" {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	sum := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(sum[:], g.metricsEndpoint.bearerTokenHash[:]) != 1 {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
	}
	return c.Next()
}

func (g *Gateway) serveMetricsPageIfBrowser(c fiber.Ctx) error {
	if g.webUI != nil && c.Path() == "/metrics" {
		c.Vary(fiber.HeaderAccept, "Sec-Fetch-Dest", "Sec-Fetch-Mode")
		if isBrowserDocumentNavigation(c) {
			return g.serveWebUI(c)
		}
	}
	return c.Next()
}

// isBrowserDocumentNavigation conservatively identifies browser top-level
// document navigations so Prometheus-compatible scrapers (which never list
// text/html in Accept) can never receive the SPA shell on /metrics.
func isBrowserDocumentNavigation(c fiber.Ctx) bool {
	if c.Method() != fiber.MethodGet && c.Method() != fiber.MethodHead {
		return false
	}
	if dest := strings.TrimSpace(c.Get("Sec-Fetch-Dest")); dest != "" && !strings.EqualFold(dest, "document") {
		return false
	}
	if mode := strings.TrimSpace(c.Get("Sec-Fetch-Mode")); mode != "" && !strings.EqualFold(mode, "navigate") {
		return false
	}
	accept := joinedAcceptHeader(c)
	if !acceptHeaderListsHTML(accept) {
		return false
	}
	return negotiateAcceptOffer(accept, metricsNegotiationOffers) == fiber.MIMETextHTMLCharsetUTF8
}

const (
	acceptSpecificityNone        = 0
	acceptSpecificityAny         = 1 // "*/*"
	acceptSpecificityTypeAny     = 2 // "type/*"
	acceptSpecificityTypeSubtype = 3 // "type/subtype"
)

type acceptSpecificity struct {
	coarse int
	params int
}

func (s acceptSpecificity) compare(other acceptSpecificity) int {
	return cmp.Or(cmp.Compare(s.coarse, other.coarse), cmp.Compare(s.params, other.params))
}

type acceptMediaOffer struct {
	raw     string
	typ     string
	subtype string
	params  map[string]string
}

type acceptMediaRange struct {
	typ     string
	subtype string
	coarse  int
	quality float64
	order   int
	params  map[string]string
}

// metricsNegotiationOffers defines the /metrics offers in server priority order
// using the canonical media type constants directly.
var metricsNegotiationOffers = []acceptMediaOffer{
	parseAcceptOffer(selfmetrics.ContentType),
	parseAcceptOffer(fiber.MIMETextHTMLCharsetUTF8),
}

// joinedAcceptHeader copies all Accept header lines into an immutable Go string
// joined with commas per RFC 9110 §5.3 so negotiation never aliases fasthttp's
// pooled request header buffers.
func joinedAcceptHeader(c fiber.Ctx) string {
	rawLines := c.Request().Header.PeekAll(fiber.HeaderAccept)
	switch len(rawLines) {
	case 0:
		return ""
	case 1:
		return string(rawLines[0])
	default:
		total := len(rawLines) - 1
		for _, line := range rawLines {
			total += len(line)
		}
		var b strings.Builder
		b.Grow(total)
		for i, line := range rawLines {
			if i > 0 {
				b.WriteByte(',')
			}
			b.Write(line)
		}
		return b.String()
	}
}

// acceptHeaderListsHTML reports whether an Accept header value explicitly lists
// a text/html media range (not merely matched by */* or text/*).
func acceptHeaderListsHTML(acceptHeader string) bool {
	s := acceptHeader
	for len(s) > 0 {
		var elem string
		elem, s = nextAcceptElement(s)
		mediaType, _, _ := strings.Cut(elem, ";")
		if strings.EqualFold(strings.TrimSpace(mediaType), fiber.MIMETextHTML) {
			return true
		}
	}
	return false
}

func parseAcceptOffer(raw string) acceptMediaOffer {
	mediaType, rawParams, hasParams := strings.Cut(raw, ";")
	typ, subtype, _ := strings.Cut(strings.TrimSpace(mediaType), "/")
	offer := acceptMediaOffer{
		raw:     raw,
		typ:     strings.ToLower(typ),
		subtype: strings.ToLower(subtype),
	}
	if hasParams {
		params, _, _ := parseAcceptParams(rawParams)
		offer.params = params
	}
	return offer
}

// negotiateAcceptOffer selects the best offer for acceptHeader using immutable
// Go strings only, matching RFC 9110 §12.5.1 and the /metrics negotiation
// contract without pooled maps or unsafe header-buffer aliasing.
func negotiateAcceptOffer(acceptHeader string, offers []acceptMediaOffer) string {
	if len(offers) == 0 {
		return ""
	}
	if acceptHeader == "" {
		return offers[0].raw
	}

	var ranges []acceptMediaRange
	s := acceptHeader
	order := 0
	for len(s) > 0 {
		var elem string
		elem, s = nextAcceptElement(s)
		order++
		if r, ok := parseAcceptRange(elem, order); ok {
			ranges = append(ranges, r)
		}
	}
	if len(ranges) == 0 {
		return ""
	}

	if len(ranges) > 1 {
		slices.SortFunc(ranges, func(a, b acceptMediaRange) int {
			return cmp.Or(
				cmp.Compare(b.quality, a.quality),
				cmp.Compare(b.coarse, a.coarse),
				cmp.Compare(len(b.params), len(a.params)),
				cmp.Compare(a.order, b.order),
			)
		})
	}

	bestOffer := ""
	bestQuality := 0.0
	bestRank := 0
	for _, offer := range offers {
		quality, rank, ok := resolveAcceptOfferQuality(ranges, offer)
		if !ok {
			continue
		}
		if bestOffer == "" || quality > bestQuality || (quality == bestQuality && rank < bestRank) {
			bestOffer, bestQuality, bestRank = offer.raw, quality, rank
		}
	}
	return bestOffer
}

// resolveAcceptOfferQuality resolves offer against ranges sorted in client
// preference order. rank records the index of the first matching range so ties
// on equal non-zero quality follow the documented tie-break contract, while the
// most specific match determines quality (with q=0 winning equal specificity).
func resolveAcceptOfferQuality(ranges []acceptMediaRange, offer acceptMediaOffer) (float64, int, bool) {
	var bestSpec acceptSpecificity
	quality := 0.0
	rank := 0
	for i := range ranges {
		spec := matchAcceptRange(ranges[i], offer)
		if spec.coarse == acceptSpecificityNone {
			continue
		}
		if bestSpec.coarse == acceptSpecificityNone {
			rank = i
		}
		diff := spec.compare(bestSpec)
		if diff > 0 || (diff == 0 && ranges[i].quality == 0) {
			bestSpec = spec
			quality = ranges[i].quality
		}
	}
	return quality, rank, bestSpec.coarse != acceptSpecificityNone && quality > 0
}

func parseAcceptRange(elem string, order int) (acceptMediaRange, bool) {
	mediaType, rawParams, hasParams := strings.Cut(elem, ";")
	mediaType = strings.TrimSpace(mediaType)
	typ, subtype, ok := strings.Cut(mediaType, "/")
	if !ok || typ == "" || subtype == "" {
		return acceptMediaRange{}, false
	}

	typ = strings.ToLower(typ)
	subtype = strings.ToLower(subtype)
	var coarse int
	switch {
	case typ == "*" && subtype == "*":
		coarse = acceptSpecificityAny
	case typ == "*":
		return acceptMediaRange{}, false
	case subtype == "*":
		coarse = acceptSpecificityTypeAny
	default:
		coarse = acceptSpecificityTypeSubtype
	}

	quality := 1.0
	var params map[string]string
	if hasParams {
		var paramsOK bool
		params, quality, paramsOK = parseAcceptParams(rawParams)
		if !paramsOK {
			return acceptMediaRange{}, false
		}
	}

	return acceptMediaRange{
		typ:     typ,
		subtype: subtype,
		coarse:  coarse,
		quality: quality,
		order:   order,
		params:  params,
	}, true
}

func parseAcceptParams(s string) (map[string]string, float64, bool) {
	quality := 1.0
	var params map[string]string

	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t")
		if len(s) == 0 {
			break
		}
		if s[0] == ';' {
			s = s[1:]
			continue
		}

		eqIdx := -1
		semiIdx := -1
		for i := range len(s) {
			if s[i] == ';' {
				semiIdx = i
				break
			}
			if s[i] == '=' && eqIdx == -1 {
				eqIdx = i
			}
		}
		if eqIdx == -1 {
			return nil, 0, false
		}
		name := strings.TrimSpace(s[:eqIdx])
		if name == "" {
			return nil, 0, false
		}

		valStart := strings.TrimLeft(s[eqIdx+1:], " \t")
		var val string
		var validVal bool
		if len(valStart) > 0 && valStart[0] == '"' {
			val, s, validVal = consumeQuotedParamValue(valStart)
		} else {
			rawLen := len(valStart)
			if semiIdx != -1 {
				rawLen = semiIdx - (len(s) - len(valStart))
			}
			val = strings.TrimSpace(valStart[:rawLen])
			validVal = true
			if semiIdx != -1 {
				s = s[semiIdx+1:]
			} else {
				s = ""
			}
		}
		if !validVal {
			return nil, 0, false
		}

		if strings.EqualFold(name, "q") {
			if q, ok := parseAcceptQuality(val); ok {
				quality = q
			}
			// Parameters after q are accept-ext per RFC 9110 §12.5.1.
			break
		}
		if params == nil {
			params = make(map[string]string)
		}
		params[strings.ToLower(name)] = val
	}

	return params, quality, true
}

func consumeQuotedParamValue(s string) (string, string, bool) {
	if len(s) == 0 || s[0] != '"' {
		return "", "", false
	}
	closeIdx := -1
	hasEscape := false
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		switch s[i] {
		case '\\':
			hasEscape = true
			escaped = true
		case '"':
			closeIdx = i
		}
		if closeIdx != -1 {
			break
		}
	}
	if closeIdx == -1 {
		return "", "", false
	}

	after := strings.TrimLeft(s[closeIdx+1:], " \t")
	var rest string
	switch {
	case after == "":
		rest = ""
	case after[0] == ';':
		rest = after[1:]
	default:
		return "", "", false
	}

	raw := s[1:closeIdx]
	if !hasEscape {
		return raw, rest, true
	}

	var b strings.Builder
	b.Grow(len(raw))
	escaped = false
	for i := range len(raw) {
		ch := raw[i]
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		b.WriteByte(ch)
	}
	return b.String(), rest, true
}

func parseAcceptQuality(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	hasDigit := false
	hasDot := false
	for i := range len(s) {
		ch := s[i]
		switch {
		case ch >= '0' && ch <= '9':
			hasDigit = true
		case ch == '.' && !hasDot:
			hasDot = true
		default:
			return 0, false
		}
	}
	if !hasDigit {
		return 0, false
	}
	q, err := strconv.ParseFloat(s, 64)
	if err != nil || q < 0 || q > 1 {
		return 0, false
	}
	return q, true
}

func matchAcceptRange(r acceptMediaRange, offer acceptMediaOffer) acceptSpecificity {
	switch r.coarse {
	case acceptSpecificityAny:
	case acceptSpecificityTypeAny:
		if r.typ != offer.typ {
			return acceptSpecificity{}
		}
	case acceptSpecificityTypeSubtype:
		if r.typ != offer.typ || r.subtype != offer.subtype {
			return acceptSpecificity{}
		}
	default:
		return acceptSpecificity{}
	}
	if !acceptParamsMatch(r.params, offer.params) {
		return acceptSpecificity{}
	}
	return acceptSpecificity{coarse: r.coarse, params: len(r.params)}
}

func acceptParamsMatch(rangeParams, offerParams map[string]string) bool {
	if len(rangeParams) == 0 {
		return true
	}
	if len(rangeParams) > len(offerParams) {
		return false
	}
	for k, wantVal := range rangeParams {
		offerVal, ok := offerParams[k]
		if !ok || !strings.EqualFold(offerVal, wantVal) {
			return false
		}
	}
	return true
}

func nextAcceptElement(s string) (string, string) {
	inQuotes := false
	escaped := false
	for i := range len(s) {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuotes {
			switch ch {
			case '\\':
				escaped = true
			case '"':
				inQuotes = false
			}
			continue
		}
		switch ch {
		case '"':
			inQuotes = true
		case ',':
			return s[:i], s[i+1:]
		}
	}
	return s, ""
}

func (g *Gateway) prometheusMetrics(c fiber.Ctx) error {
	var buf bytes.Buffer
	if err := g.selfMetrics.WritePrometheus(&buf); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "failed to render metrics")
	}
	c.Set(fiber.HeaderContentType, selfmetrics.ContentType)
	c.Set(fiber.HeaderCacheControl, "no-store")
	c.Vary(fiber.HeaderAccept, "Sec-Fetch-Dest", "Sec-Fetch-Mode")
	return c.Status(fiber.StatusOK).Send(buf.Bytes())
}

func (g *Gateway) httpMetricsMiddleware(c fiber.Ctx) error {
	if g.selfMetrics == nil {
		return c.Next()
	}
	start := g.now()
	err := c.Next()
	elapsed := g.now().Sub(start)

	surface, ok := c.Locals(surfaceLocal).(selfmetrics.Surface)
	if !ok {
		surface = fallbackSurfaceForPath(c.Path())
	}
	statusCode := effectiveHTTPStatus(c, err)
	g.selfMetrics.ObserveHTTP(surface, statusCode, elapsed)
	return err
}

func (g *Gateway) authenticateAndLimitIngest(c fiber.Ctx, policy routePolicy) error {
	project, ok, err := g.auth.authenticateIngest(c)
	if !ok {
		if g.selfMetrics != nil {
			g.selfMetrics.ObserveIngest(
				selfmetrics.ProtocolHTTP,
				policy.ingestSignal,
				ingestOutcomeFromHTTPStatus(effectiveHTTPStatus(c, err)),
			)
		}
		return err
	}
	c.Locals(projectLocal, project)

	if g.ingestLimiter != nil && g.ingestLimiter.Enabled() {
		payloadBytes := ingestPayloadBytes(c)
		decision := g.ingestLimiter.Allow(project.ID, payloadBytes)
		if !decision.Allowed {
			retryAfterSecs := ingestlimit.RetryAfterSeconds(decision.RetryAfter)
			c.Set(fiber.HeaderRetryAfter, strconv.FormatInt(retryAfterSecs, 10))
			if g.selfMetrics != nil {
				g.selfMetrics.ObserveIngest(
					selfmetrics.ProtocolHTTP,
					policy.ingestSignal,
					selfmetrics.OutcomeRateLimited,
				)
			}
			return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
				"code":  "ingest_rate_limited",
				"error": "project ingest rate limit exceeded",
			})
		}
	}

	completed := false
	defer func() {
		if !completed && g.selfMetrics != nil {
			g.selfMetrics.ObserveIngest(
				selfmetrics.ProtocolHTTP,
				policy.ingestSignal,
				selfmetrics.OutcomeUpstreamError,
			)
		}
	}()

	nextErr := c.Next()
	completed = true
	if g.selfMetrics != nil {
		g.selfMetrics.ObserveIngest(
			selfmetrics.ProtocolHTTP,
			policy.ingestSignal,
			ingestOutcomeFromHTTPStatus(effectiveHTTPStatus(c, nextErr)),
		)
	}
	return nextErr
}

func ingestPayloadBytes(c fiber.Ctx) int64 {
	if decodedSize, ok := c.Locals(decodedBodySizeLocal).(int64); ok && decodedSize >= 0 {
		return decodedSize
	}
	return int64(len(c.Request().Body()))
}

func effectiveHTTPStatus(c fiber.Ctx, err error) int {
	if err != nil && !errors.Is(err, errResponseWritten) {
		var fiberErr *fiber.Error
		if errors.As(err, &fiberErr) && fiberErr.Code >= 400 && fiberErr.Code <= 599 {
			return fiberErr.Code
		}
		return fiber.StatusInternalServerError
	}
	code := c.Response().StatusCode()
	if code <= 0 {
		return fiber.StatusOK
	}
	return code
}

func ingestOutcomeFromHTTPStatus(statusCode int) selfmetrics.Outcome {
	switch {
	case statusCode >= 200 && statusCode < 300:
		return selfmetrics.OutcomeAccepted
	case statusCode == fiber.StatusTooManyRequests:
		return selfmetrics.OutcomeRateLimited
	case statusCode >= 400 && statusCode < 500:
		return selfmetrics.OutcomeRejected
	default:
		return selfmetrics.OutcomeUpstreamError
	}
}

func isAdminAPIPath(requestPath string) bool {
	return strings.HasPrefix(requestPath, "/api/users") ||
		strings.HasPrefix(requestPath, "/api/projects") ||
		strings.HasPrefix(requestPath, "/api/audit") ||
		strings.HasPrefix(requestPath, "/api/ai/agent-tokens") ||
		strings.HasPrefix(requestPath, "/api/ai/agents") ||
		strings.HasPrefix(requestPath, "/api/ai/settings") ||
		strings.HasPrefix(requestPath, "/api/ai/test") ||
		strings.HasPrefix(requestPath, "/api/system/error-inbox")
}

func surfaceForRoute(routePath string, policy routePolicy) selfmetrics.Surface {
	if routePath == "/metrics" {
		return selfmetrics.SurfaceMetrics
	}
	switch policy.auth {
	case authAgentToken:
		return selfmetrics.SurfaceAdmin
	case authProjectToken, authUploadToken:
		return selfmetrics.SurfaceIngest
	case authPublic:
		return selfmetrics.SurfacePublic
	case authMetricsScrapeToken:
		return selfmetrics.SurfaceMetrics
	}
	if policy.role == roleAdmin || isAdminAPIPath(routePath) {
		return selfmetrics.SurfaceAdmin
	}
	return selfmetrics.SurfaceQuery
}

func fallbackSurfaceForPath(requestPath string) selfmetrics.Surface {
	switch {
	case requestPath == "/metrics":
		return selfmetrics.SurfaceMetrics
	case requestPath == "/api/auth/login":
		return selfmetrics.SurfacePublic
	case strings.HasPrefix(requestPath, "/v1/"),
		requestPath == "/api/v1/write",
		strings.HasPrefix(requestPath, "/api/events/"),
		requestPath == "/api/replay/segments",
		requestPath == "/api/profiles":
		return selfmetrics.SurfaceIngest
	case isAdminAPIPath(requestPath):
		return selfmetrics.SurfaceAdmin
	case strings.HasPrefix(requestPath, "/api/"),
		requestPath == "/mcp",
		strings.HasPrefix(requestPath, "/mcp/"):
		return selfmetrics.SurfaceQuery
	default:
		return selfmetrics.SurfacePublic
	}
}
