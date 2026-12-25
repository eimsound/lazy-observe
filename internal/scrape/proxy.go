package scrape

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eimsound/lazy-observe/internal/ingestlimit"
	"github.com/eimsound/lazy-observe/internal/outbound"
)

const (
	scrapeProxySecretBytes = 32
	// defaultProxyDialTimeout matches defaultMaxScrapeTimeout because one
	// deadline covers DNS lookup plus all resolved addresses and a scrape
	// cannot legitimately spend longer dialing than its maximum scrape timeout.
	defaultProxyDialTimeout = defaultMaxScrapeTimeout
	// defaultProxyResponseHeaderTimeout matches defaultMaxScrapeTimeout so an
	// unresponsive HTTP target cannot hold a proxy slot past the scrape timeout.
	defaultProxyResponseHeaderTimeout = defaultMaxScrapeTimeout
	// defaultProxyIdleTimeout matches defaultMaxScrapeTimeout: if neither side
	// transfers bytes for a full scrape timeout, the scrape has already failed.
	defaultProxyIdleTimeout = defaultMaxScrapeTimeout
	// defaultProxyMaxLifetime caps total tunnel and plain-HTTP forwarding
	// duration at twice defaultMaxScrapeTimeout (headroom for dial + TLS + body
	// transfer). Because every proxied scrape job renders disable_keepalive:
	// true (one connection per scrape) and the longest legitimate scrape is
	// defaultMaxScrapeTimeout, a healthy scrape can never be cut off by
	// defaultProxyMaxLifetime, while slow-drip peers cannot hold descriptors
	// indefinitely.
	defaultProxyMaxLifetime = 2 * defaultMaxScrapeTimeout
	// defaultProxyShutdownTimeout bounds graceful proxy drain when Shutdown is
	// called without a context, derived as half defaultMaxScrapeTimeout (5 s).
	defaultProxyShutdownTimeout = defaultMaxScrapeTimeout / 2
	// defaultProxyMaxConcurrent caps total simultaneous in-flight plain-HTTP
	// forwards and CONNECT tunnels across all projects at
	// 4 * DefaultMaxTargetsPerProject (400 slots). Combined with explicit
	// context-bound dialing (no detached dials) and disabled keep-alive on both
	// proxy sides, active in-slot exchanges hold at most
	// 2 * defaultProxyMaxConcurrent (800) sockets (1 downstream + 1 upstream
	// per slot), plus 1 listener socket and transient pre-slot accepted
	// connections bounded by ReadHeaderTimeout while reading headers or writing
	// an immediate 407/405/503 rejection.
	defaultProxyMaxConcurrent = 4 * DefaultMaxTargetsPerProject
	// defaultProxyMaxConcurrentPerProject caps simultaneous in-flight exchanges
	// for one project at DefaultMaxTargetsPerProject (100 slots, 1/4 of
	// defaultProxyMaxConcurrent), giving every target in a full project one
	// concurrent scrape while preventing one saturating project from exhausting
	// the shared pool for other projects.
	defaultProxyMaxConcurrentPerProject = DefaultMaxTargetsPerProject
	// defaultProxyMaxConcurrentPerTarget caps simultaneous in-flight exchanges
	// for one scrape target at 2 slots: vmagent scrapes a single target
	// sequentially (1 active exchange) plus 1 slot of headroom for a
	// just-abandoned exchange still tearing down, preventing one hung target
	// from starving sibling targets in the same project.
	defaultProxyMaxConcurrentPerTarget = 2
	// defaultProxyWarnLogWindow matches defaultScrapeInterval so a 1s failing
	// target logs at most once per default scrape interval per reason class.
	defaultProxyWarnLogWindow = defaultScrapeInterval
	// defaultProxyWarnLogLimit allows one warning per low-cardinality reason
	// class per defaultProxyWarnLogWindow while metrics count every block.
	defaultProxyWarnLogLimit = 1
	// egressBlockReasonCount bounds the warn-log rate limiter to the fixed set
	// of 6 EgressBlockReason values.
	egressBlockReasonCount = 6
	// proxyCopyBufferSize matches Go's io.Copy default 32 KiB transfer buffer.
	proxyCopyBufferSize = 32 * 1024
	// defaultProxyMaxResponseHeaderBytes caps total upstream status-line and
	// header bytes read across all 1xx interim responses and the final response
	// head. Derived from net/http.DefaultMaxHeaderBytes (1 MiB) so legitimate
	// scrape targets succeed while hostile targets cannot exhaust gateway memory.
	defaultProxyMaxResponseHeaderBytes = http.DefaultMaxHeaderBytes
	// maxInformationalResponses bounds 1xx interim responses read before a
	// final plain-HTTP response status.
	maxInformationalResponses = 5
	// maxOwnerUsernameIDDigits bounds decimal digits per positive ID in the
	// platform-generated proxy username p<projectID>-t<targetID>.
	maxOwnerUsernameIDDigits = 18

	maxTrackedBlockedTargets = 1024
	blockedTargetReasonTTL   = 15 * time.Minute
	proxyUnavailableReason   = "scrape egress proxy is not serving"
	capacityGlobalReason     = "scrape egress proxy global concurrency limit reached"
	capacityProjectReason    = "scrape egress proxy per-project concurrency limit reached"
	capacityTargetReason     = "scrape egress proxy per-target concurrency limit reached"
)

var (
	errResponseHeaderTooLarge  = errors.New("upstream response headers exceeded limit")
	errInvalidUpstreamResponse = errors.New("upstream returned invalid HTTP response")
)

// EgressBlockReason classifies low-cardinality refusal reasons on the scrape
// egress proxy.
type EgressBlockReason string

const (
	EgressBlockUnauthorized    EgressBlockReason = "unauthorized"
	EgressBlockPolicy          EgressBlockReason = "policy"
	EgressBlockInvalidTarget   EgressBlockReason = "invalid_target"
	EgressBlockCapacityGlobal  EgressBlockReason = "capacity_global"
	EgressBlockCapacityProject EgressBlockReason = "capacity_project"
	EgressBlockCapacityTarget  EgressBlockReason = "capacity_target"
)

type proxyOwnerKey struct {
	projectID int
	targetID  int
}

// FormatProxyUsername returns the platform-generated Basic auth username
// identifying a project and scrape target (`p<projectID>-t<targetID>`).
func FormatProxyUsername(projectID, targetID int) string {
	if projectID <= 0 || targetID <= 0 {
		return ""
	}
	return fmt.Sprintf("p%d-t%d", projectID, targetID)
}

func parseProxyOwnerUsername(raw string) (proxyOwnerKey, bool) {
	if len(raw) < 4 || raw[0] != 'p' {
		return proxyOwnerKey{}, false
	}
	projectPart, targetPart, found := strings.Cut(raw[1:], "-t")
	if !found {
		return proxyOwnerKey{}, false
	}
	projectID, ok := parsePositiveDecimalID(projectPart)
	if !ok {
		return proxyOwnerKey{}, false
	}
	targetID, ok := parsePositiveDecimalID(targetPart)
	if !ok {
		return proxyOwnerKey{}, false
	}
	return proxyOwnerKey{projectID: projectID, targetID: targetID}, true
}

func parsePositiveDecimalID(s string) (int, bool) {
	if len(s) == 0 || len(s) > maxOwnerUsernameIDDigits || s[0] < '1' || s[0] > '9' {
		return 0, false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// ProxySettings holds the loopback URL and per-process Basic password emitted
// into rendered vmagent scrape_configs alongside per-job accounting usernames.
type ProxySettings struct {
	URL      string
	Password string
}

// IsZero reports whether no proxy settings are configured.
func (p ProxySettings) IsZero() bool {
	return p.URL == "" && p.Password == ""
}

// Validate checks that ProxySettings is either completely empty or carries a
// valid proxy URL together with a non-empty per-process password.
func (p ProxySettings) Validate() error {
	if p.IsZero() {
		return nil
	}
	if strings.TrimSpace(p.URL) == "" || strings.TrimSpace(p.Password) == "" {
		return errors.New("scrape proxy settings require url and password together")
	}
	parsed, err := url.Parse(p.URL)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" || parsed.User != nil {
		return errors.New("scrape proxy url must be http://host:port without userinfo")
	}
	return nil
}

// String redacts the proxy password so formatted output never leaks credentials.
func (p ProxySettings) String() string {
	if p.IsZero() {
		return "ProxySettings{}"
	}
	return fmt.Sprintf("ProxySettings{URL:%q, Password:%q}", p.URL, outbound.RedactedValue)
}

// GoString redacts the proxy password for %#v formatting.
func (p ProxySettings) GoString() string {
	return p.String()
}

// EgressProxyConfig configures the loopback forward proxy that enforces
// outbound.Policy at connection time for managed vmagent scrapes.
type EgressProxyConfig struct {
	Policy                outbound.Policy
	Resolver              outbound.Resolver
	DialTimeout           time.Duration
	ResponseHeaderTimeout time.Duration
	IdleTimeout           time.Duration
	MaxLifetime           time.Duration
	MaxConcurrent         int
	MaxConcurrentPerProj  int
	MaxConcurrentPerTgt   int
	WarnLogWindow         time.Duration
	Logger                *slog.Logger
	OnBlocked             func(EgressBlockReason)
	Now                   func() time.Time
}

type blockedTargetEntry struct {
	reason string
	at     time.Time
}

type proxySlotTracker struct {
	mu            sync.Mutex
	maxGlobal     int
	maxPerProject int
	maxPerTarget  int
	activeGlobal  int
	byProject     map[int]int
	byTarget      map[int]int
}

func newProxySlotTracker(maxGlobal, maxPerProject, maxPerTarget int) *proxySlotTracker {
	return &proxySlotTracker{
		maxGlobal:     maxGlobal,
		maxPerProject: maxPerProject,
		maxPerTarget:  maxPerTarget,
		byProject:     make(map[int]int),
		byTarget:      make(map[int]int),
	}
}

func (s *proxySlotTracker) tryAcquire(owner proxyOwnerKey) (EgressBlockReason, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeGlobal >= s.maxGlobal {
		return EgressBlockCapacityGlobal, false
	}
	if s.maxPerTarget > 0 && s.byTarget[owner.targetID] >= s.maxPerTarget {
		return EgressBlockCapacityTarget, false
	}
	if s.maxPerProject > 0 && s.byProject[owner.projectID] >= s.maxPerProject {
		return EgressBlockCapacityProject, false
	}
	s.activeGlobal++
	s.byProject[owner.projectID]++
	s.byTarget[owner.targetID]++
	return "", true
}

func (s *proxySlotTracker) release(owner proxyOwnerKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeGlobal > 0 {
		s.activeGlobal--
	}
	if n := s.byProject[owner.projectID]; n <= 1 {
		delete(s.byProject, owner.projectID)
	} else {
		s.byProject[owner.projectID] = n - 1
	}
	if n := s.byTarget[owner.targetID]; n <= 1 {
		delete(s.byTarget, owner.targetID)
	} else {
		s.byTarget[owner.targetID] = n - 1
	}
}

func (s *proxySlotTracker) snapshot() (activeGlobal, projectKeys, targetKeys int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeGlobal, len(s.byProject), len(s.byTarget)
}

// EgressProxy is a loopback-only authenticated HTTP/HTTPS forward proxy that
// dials exclusively through outbound.SafeDialer so vmagent scrapes enforce the
// platform SSRF policy at connection time.
type EgressProxy struct {
	addr                  string
	port                  int
	settings              ProxySettings
	expectedPassword      []byte
	policy                outbound.Policy
	dialer                *outbound.SafeDialer
	dialFn                func(ctx context.Context, network, addr string) (net.Conn, error)
	server                *http.Server
	baseCancel            context.CancelFunc
	logger                *slog.Logger
	onBlocked             func(EgressBlockReason)
	now                   func() time.Time
	dialTimeout           time.Duration
	responseHeaderTimeout time.Duration
	idleTimeout           time.Duration
	maxLifetime           time.Duration
	slots                 *proxySlotTracker
	warnLogLimiter        *ingestlimit.Window

	serving       atomic.Bool
	inFlightDials atomic.Int64
	serveDone     chan struct{}

	connMu      sync.Mutex
	shutting    bool
	activeConns map[net.Conn]struct{}
	connWG      sync.WaitGroup

	blockedMu      sync.RWMutex
	blockedTargets map[string]blockedTargetEntry
	targetErrors   map[int]blockedTargetEntry

	shutdownOnce sync.Once
	shutdownErr  error
}

// StartEgressProxy binds an ephemeral loopback listener and starts serving
// authenticated plain-HTTP and HTTPS CONNECT scrape forwarding.
func StartEgressProxy(cfg EgressProxyConfig) (*EgressProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen scrape egress proxy: %w", err)
	}
	return startEgressProxyWithListener(ln, cfg)
}

func startEgressProxyWithListener(ln net.Listener, cfg EgressProxyConfig) (*EgressProxy, error) {
	secret := make([]byte, scrapeProxySecretBytes)
	if _, err := rand.Read(secret); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("generate scrape egress proxy credential: %w", err)
	}
	password := hex.EncodeToString(secret)

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		return nil, errors.New("scrape egress proxy did not bind a valid TCP port")
	}

	policy := cfg.Policy.Clone()
	if policy.BlockedPorts == nil {
		policy.BlockedPorts = make(map[int]struct{})
	}
	// Never allow scrape targets to dial back into the proxy listener itself.
	policy.BlockedPorts[tcpAddr.Port] = struct{}{}

	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultProxyDialTimeout
	}
	responseHeaderTimeout := cfg.ResponseHeaderTimeout
	if responseHeaderTimeout <= 0 {
		responseHeaderTimeout = defaultProxyResponseHeaderTimeout
	}
	idleTimeout := cfg.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultProxyIdleTimeout
	}
	maxLifetime := cfg.MaxLifetime
	if maxLifetime <= 0 {
		maxLifetime = defaultProxyMaxLifetime
	}
	if maxLifetime < idleTimeout {
		maxLifetime = idleTimeout
	}
	maxConcurrent := cfg.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = defaultProxyMaxConcurrent
	}
	maxPerProj := cfg.MaxConcurrentPerProj
	if maxPerProj <= 0 {
		maxPerProj = defaultProxyMaxConcurrentPerProject
	}
	maxPerTgt := cfg.MaxConcurrentPerTgt
	if maxPerTgt <= 0 {
		maxPerTgt = defaultProxyMaxConcurrentPerTarget
	}
	warnLogWindow := cfg.WarnLogWindow
	if warnLogWindow <= 0 {
		warnLogWindow = defaultProxyWarnLogWindow
	}

	dialer := outbound.NewDialer(policy)
	dialer.Dialer.Timeout = dialTimeout
	dialer.Resolver = cfg.Resolver

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	addr := ln.Addr().String()
	settings := ProxySettings{
		URL:      "http://" + addr,
		Password: password,
	}

	warnLogLimiter := ingestlimit.NewWindow(ingestlimit.WindowConfig{
		Limit:   defaultProxyWarnLogLimit,
		Window:  warnLogWindow,
		MaxKeys: egressBlockReasonCount,
		Now:     nowFn,
	})

	baseCtx, baseCancel := context.WithCancel(context.Background())

	p := &EgressProxy{
		addr:                  addr,
		port:                  tcpAddr.Port,
		settings:              settings,
		expectedPassword:      []byte(password),
		policy:                policy,
		dialer:                dialer,
		baseCancel:            baseCancel,
		logger:                logger,
		onBlocked:             cfg.OnBlocked,
		now:                   nowFn,
		dialTimeout:           dialTimeout,
		responseHeaderTimeout: responseHeaderTimeout,
		idleTimeout:           idleTimeout,
		maxLifetime:           maxLifetime,
		slots:                 newProxySlotTracker(maxConcurrent, maxPerProj, maxPerTgt),
		warnLogLimiter:        warnLogLimiter,
		serveDone:             make(chan struct{}),
		activeConns:           make(map[net.Conn]struct{}),
		blockedTargets:        make(map[string]blockedTargetEntry),
		targetErrors:          make(map[int]blockedTargetEntry),
	}
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: dialTimeout,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}
	// Proxied scrape jobs use disable_keepalive: true; closing downstream HTTP
	// connections after each response ensures no idle sockets accumulate.
	p.server.SetKeepAlivesEnabled(false)
	p.serving.Store(true)

	go func() {
		defer func() {
			p.serving.Store(false)
			close(p.serveDone)
		}()
		if serveErr := p.server.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			p.logger.Warn("scrape egress proxy stopped unexpectedly", "error", serveErr)
		}
	}()
	return p, nil
}

// Serving reports whether the proxy accept loop is still running.
func (p *EgressProxy) Serving() bool {
	return p != nil && p.serving.Load()
}

// Addr returns the bound loopback host:port address.
func (p *EgressProxy) Addr() string {
	if p == nil {
		return ""
	}
	return p.addr
}

// Port returns the bound loopback TCP port.
func (p *EgressProxy) Port() int {
	if p == nil {
		return 0
	}
	return p.port
}

// ProxyURL returns the http://127.0.0.1:<port> URL without embedded credentials.
func (p *EgressProxy) ProxyURL() string {
	if p == nil {
		return ""
	}
	return p.settings.URL
}

// Settings returns the proxy URL and per-process credentials for vmagent config rendering.
func (p *EgressProxy) Settings() ProxySettings {
	if p == nil {
		return ProxySettings{}
	}
	return p.settings
}

// LastBlockedReason returns the most recent sanitized egress refusal reason
// for rawURL if it was recorded within the retention window. It does not mutate
// state.
func (p *EgressProxy) LastBlockedReason(rawURL string) string {
	if p == nil {
		return ""
	}
	u, port, err := parseTargetURL(rawURL)
	if err != nil {
		return ""
	}
	key := outbound.HostPortKey(u.Hostname(), port)
	p.blockedMu.RLock()
	entry, ok := p.blockedTargets[key]
	p.blockedMu.RUnlock()
	if !ok {
		return ""
	}
	if p.now().Sub(entry.at) > blockedTargetReasonTTL {
		return ""
	}
	return entry.reason
}

// LastTargetError returns the most recent sanitized egress refusal reason
// recorded for a specific target ID (or falling back to rawURL when targetID <=
// 0) within the retention window. It does not mutate state.
func (p *EgressProxy) LastTargetError(targetID int, rawURL string) string {
	if p == nil {
		return ""
	}
	if targetID > 0 {
		p.blockedMu.RLock()
		entry, ok := p.targetErrors[targetID]
		p.blockedMu.RUnlock()
		if !ok {
			return ""
		}
		if p.now().Sub(entry.at) > blockedTargetReasonTTL {
			return ""
		}
		return entry.reason
	}
	return p.LastBlockedReason(rawURL)
}

// Shutdown stops accepting new proxy requests, drains active plain-HTTP scrapes
// until ctx expires, closes any active upstream and CONNECT sockets, and waits
// for all tracked connection goroutines to exit.
func (p *EgressProxy) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.shutdownOnce.Do(func() {
		shutdownCtx := ctx
		if shutdownCtx == nil {
			var cancel context.CancelFunc
			shutdownCtx, cancel = context.WithTimeout(context.Background(), defaultProxyShutdownTimeout)
			defer cancel()
		}
		err := p.server.Shutdown(shutdownCtx)
		p.baseCancel()
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			_ = p.server.Close()
		}
		p.closeActiveConns()
		<-p.serveDone
		p.connWG.Wait()
		if !errors.Is(err, http.ErrServerClosed) {
			p.shutdownErr = err
		}
	})
	return p.shutdownErr
}

// ServeHTTP authenticates vmagent proxy requests and forwards allowed HTTP or
// HTTPS CONNECT traffic through outbound.SafeDialer.
func (p *EgressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	owner, authReason, ok := p.authenticate(r)
	if !ok {
		p.notifyBlocked(EgressBlockUnauthorized)
		p.warnBlocked(
			EgressBlockUnauthorized,
			"scrape egress proxy rejected unauthorized request",
			"method",
			r.Method,
			"remote_addr",
			r.RemoteAddr,
			"auth_reason",
			authReason,
		)
		w.Header().Set("Proxy-Authenticate", `Basic realm="lazy-observe-scrape-proxy"`)
		w.Header().Set("Connection", "close")
		http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
		return
	}

	switch r.Method {
	case http.MethodConnect, http.MethodGet, http.MethodHead:
	default:
		p.notifyBlocked(EgressBlockInvalidTarget)
		p.warnBlocked(
			EgressBlockInvalidTarget,
			"scrape egress proxy rejected unsupported method",
			"method",
			r.Method,
			"reason",
			EgressBlockInvalidTarget,
		)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	capReason, acquired := p.slots.tryAcquire(owner)
	if !acquired {
		msg := capacityReasonMessage(capReason)
		host, port := extractRequestHostPort(r)
		p.recordTargetError(owner.targetID, host, port, msg)
		p.notifyBlocked(capReason)
		p.warnBlocked(
			capReason,
			msg,
			"method",
			r.Method,
			"reason",
			capReason,
		)
		w.Header().Set("Retry-After", "1")
		http.Error(w, msg, http.StatusServiceUnavailable)
		return
	}
	defer p.slots.release(owner)

	if r.Method == http.MethodConnect {
		p.handleConnect(w, r, owner)
		return
	}
	p.handleHTTP(w, r, owner)
}

func capacityReasonMessage(reason EgressBlockReason) string {
	switch reason {
	case EgressBlockCapacityProject:
		return capacityProjectReason
	case EgressBlockCapacityTarget:
		return capacityTargetReason
	default:
		return capacityGlobalReason
	}
}

func (p *EgressProxy) authenticate(r *http.Request) (proxyOwnerKey, string, bool) {
	auth := r.Header.Get("Proxy-Authorization")
	const basicPrefix = "Basic "
	if len(auth) < len(basicPrefix) || !strings.EqualFold(auth[:len(basicPrefix)], basicPrefix) {
		return proxyOwnerKey{}, "missing_or_invalid_scheme", false
	}
	decoded, err := base64.StdEncoding.DecodeString(auth[len(basicPrefix):])
	if err != nil {
		return proxyOwnerKey{}, "invalid_base64", false
	}
	username, password, hasColon := strings.Cut(string(decoded), ":")
	if !hasColon {
		return proxyOwnerKey{}, "missing_separator", false
	}
	// Constant-time password verification runs first, before inspecting username.
	if subtle.ConstantTimeCompare([]byte(password), p.expectedPassword) != 1 {
		return proxyOwnerKey{}, "invalid_password", false
	}
	owner, ok := parseProxyOwnerUsername(username)
	if !ok {
		return proxyOwnerKey{}, "malformed_username", false
	}
	return owner, "", true
}

func extractRequestHostPort(r *http.Request) (string, int) {
	if r == nil || r.URL == nil || r.URL.Host == "" {
		return "", 0
	}
	if r.Method == http.MethodConnect {
		host, portStr, err := net.SplitHostPort(r.URL.Host)
		if err != nil {
			return "", 0
		}
		port, _, err := outbound.NormalizePort(portStr)
		if err != nil {
			return "", 0
		}
		return host, port
	}
	host := r.URL.Hostname()
	if host == "" {
		return "", 0
	}
	if rawPort := r.URL.Port(); rawPort != "" {
		port, _, err := outbound.NormalizePort(rawPort)
		if err != nil {
			return "", 0
		}
		return host, port
	}
	if strings.EqualFold(r.URL.Scheme, "https") {
		return host, 443
	}
	if strings.EqualFold(r.URL.Scheme, "http") {
		return host, 80
	}
	return "", 0
}

func (p *EgressProxy) dialGuarded(ctx context.Context, host, canonicalPort string) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, p.dialTimeout)
	defer cancel()
	p.inFlightDials.Add(1)
	defer p.inFlightDials.Add(-1)
	targetAddr := net.JoinHostPort(host, canonicalPort)
	if p.dialFn != nil {
		return p.dialFn(dialCtx, "tcp", targetAddr)
	}
	return p.dialer.DialContext(dialCtx, "tcp", targetAddr)
}

func (p *EgressProxy) handleHTTP(w http.ResponseWriter, r *http.Request, owner proxyOwnerKey) {
	if r.URL == nil || !strings.EqualFold(r.URL.Scheme, "http") || r.URL.Host == "" ||
		r.URL.Opaque != "" || r.URL.User != nil {
		p.rejectInvalidTarget(w, r.Method, "invalid proxy target URL")
		return
	}
	host := r.URL.Hostname()
	if hasIPZone(host) {
		p.rejectInvalidTarget(w, r.Method, "invalid target: IPv6 zone identifiers are not allowed")
		return
	}

	port := 80
	canonicalPort := "80"
	if rawPort := r.URL.Port(); rawPort != "" {
		normalizedPort, normStr, portErr := outbound.NormalizePort(rawPort)
		if portErr != nil {
			p.rejectInvalidTarget(w, r.Method, outbound.SanitizeError(portErr))
			return
		}
		port = normalizedPort
		canonicalPort = normStr
	}

	targetURL := r.URL.String()
	parsed, err := outbound.ValidateURL(targetURL, p.policy)
	if err != nil {
		p.writeTargetError(w, r.Method, owner.targetID, host, port, err)
		return
	}

	upstreamConn, err := p.dialGuarded(r.Context(), host, canonicalPort)
	if err != nil {
		p.writeTargetError(w, r.Method, owner.targetID, host, port, err)
		return
	}
	if !p.registerConns(upstreamConn) {
		_ = upstreamConn.Close()
		http.Error(w, "scrape egress proxy is shutting down", http.StatusServiceUnavailable)
		return
	}
	defer p.unregisterConns(upstreamConn)

	p.clearTargetError(owner.targetID, host, port)

	var closeOnce sync.Once
	closeUpstream := func() {
		closeOnce.Do(func() {
			_ = upstreamConn.Close()
		})
	}
	var abortedByProxy atomic.Bool
	var lifetimeExpired atomic.Bool
	stopCtxWatch := context.AfterFunc(r.Context(), func() {
		abortedByProxy.Store(true)
		closeUpstream()
	})
	defer stopCtxWatch()

	lifetimeTimer := time.AfterFunc(p.maxLifetime, func() {
		lifetimeExpired.Store(true)
		abortedByProxy.Store(true)
		closeUpstream()
	})
	defer lifetimeTimer.Stop()

	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, parsed.String(), nil)
	if err != nil {
		p.rejectInvalidTarget(w, r.Method, "invalid proxy target URL")
		return
	}
	outReq.Host = parsed.Host
	outReq.Close = true
	copyForwardedHeaders(outReq.Header, r.Header)

	if p.responseHeaderTimeout > 0 {
		headerDeadline := time.Now().Add(p.responseHeaderTimeout)
		_ = upstreamConn.SetWriteDeadline(headerDeadline)
		_ = upstreamConn.SetReadDeadline(headerDeadline)
	}
	if err := outReq.Write(upstreamConn); err != nil {
		if lifetimeExpired.Load() {
			err = context.DeadlineExceeded
		}
		p.writeTargetError(w, r.Method, owner.targetID, host, port, err)
		return
	}
	resp, err := readFinalHTTPResponse(upstreamConn, outReq, defaultProxyMaxResponseHeaderBytes)
	if err != nil {
		if lifetimeExpired.Load() {
			err = context.DeadlineExceeded
		}
		p.writeTargetError(w, r.Method, owner.targetID, host, port, err)
		return
	}
	defer resp.Body.Close()

	// Clear the header deadline so body streaming is governed by idleTimeout
	// and maxLifetime independently.
	_ = upstreamConn.SetWriteDeadline(time.Time{})
	_ = upstreamConn.SetReadDeadline(time.Time{})

	copyForwardedHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		if err := p.copyHTTPBody(w, resp.Body, &abortedByProxy, closeUpstream); err != nil {
			// Abort the client connection without writing a clean chunked
			// terminator so truncated or timed-out upstream responses always
			// surface as a transport error instead of partial success.
			panic(http.ErrAbortHandler)
		}
	}
}

type boundedHeaderReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
	unlimited bool
}

func (b *boundedHeaderReader) Read(p []byte) (int, error) {
	if b.unlimited {
		return b.r.Read(p)
	}
	if b.remaining <= 0 {
		b.exceeded = true
		return 0, errResponseHeaderTooLarge
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.r.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *boundedHeaderReader) lift() {
	b.unlimited = true
}

func readFinalHTTPResponse(r io.Reader, req *http.Request, maxHeaderBytes int64) (*http.Response, error) {
	lr := &boundedHeaderReader{r: r, remaining: maxHeaderBytes}
	br := bufio.NewReaderSize(lr, proxyCopyBufferSize)
	for i := 0; i <= maxInformationalResponses; i++ {
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			if lr.exceeded {
				return nil, errResponseHeaderTooLarge
			}
			return nil, err
		}
		if lr.exceeded {
			_ = resp.Body.Close()
			return nil, errResponseHeaderTooLarge
		}
		if resp.StatusCode < 100 || resp.StatusCode > 999 {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: invalid HTTP status code", errInvalidUpstreamResponse)
		}
		if resp.StatusCode >= 100 && resp.StatusCode <= 199 && resp.StatusCode != http.StatusSwitchingProtocols {
			_ = resp.Body.Close()
			continue
		}
		lr.lift()
		return resp, nil
	}
	return nil, errors.New("upstream sent too many informational responses")
}

func (p *EgressProxy) copyHTTPBody(
	w http.ResponseWriter,
	body io.Reader,
	abortedByProxy *atomic.Bool,
	closeUpstream func(),
) error {
	rc := http.NewResponseController(w)
	if p.idleTimeout > 0 {
		defer func() {
			_ = rc.SetWriteDeadline(time.Time{})
		}()
	}
	idleTimer := newActivityTimer(p.idleTimeout, func() {
		abortedByProxy.Store(true)
		closeUpstream()
	})
	defer idleTimer.Stop()

	buf := make([]byte, proxyCopyBufferSize)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			idleTimer.Touch()
			if p.idleTimeout > 0 {
				_ = rc.SetWriteDeadline(time.Now().Add(p.idleTimeout))
			}
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
			if flushErr := rc.Flush(); flushErr != nil {
				return flushErr
			}
			idleTimer.Touch()
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && !abortedByProxy.Load() {
				return nil
			}
			if errors.Is(readErr, io.EOF) {
				return errors.New("proxy aborted upstream response")
			}
			return readErr
		}
	}
}

func (p *EgressProxy) handleConnect(w http.ResponseWriter, r *http.Request, owner proxyOwnerKey) {
	// vmagent sends "CONNECT target:port HTTP/1.1" with Host set to the proxy's
	// own address, so always read the authority from r.URL.Host.
	if r.URL == nil || r.URL.Host == "" || r.URL.Path != "" || r.URL.RawQuery != "" {
		p.rejectInvalidTarget(w, http.MethodConnect, "invalid CONNECT authority")
		return
	}
	host, portStr, err := net.SplitHostPort(r.URL.Host)
	if err != nil {
		p.rejectInvalidTarget(w, http.MethodConnect, "invalid CONNECT authority")
		return
	}
	if hasIPZone(host) {
		p.rejectInvalidTarget(w, http.MethodConnect, "invalid target: IPv6 zone identifiers are not allowed")
		return
	}
	port, canonicalPort, err := outbound.NormalizePort(portStr)
	if err != nil {
		p.rejectInvalidTarget(w, http.MethodConnect, outbound.SanitizeError(err))
		return
	}
	if err := outbound.ValidateHostPort(host, port, p.policy); err != nil {
		p.writeTargetError(w, http.MethodConnect, owner.targetID, host, port, err)
		return
	}

	upstreamConn, err := p.dialGuarded(r.Context(), host, canonicalPort)
	if err != nil {
		p.writeTargetError(w, http.MethodConnect, owner.targetID, host, port, err)
		return
	}

	p.clearTargetError(owner.targetID, host, port)

	rc := http.NewResponseController(w)
	clientConn, bufRW, err := rc.Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		http.Error(w, "proxy tunnel hijack failed", http.StatusBadGateway)
		return
	}

	if !p.registerConns(clientConn, upstreamConn) {
		_ = clientConn.Close()
		_ = upstreamConn.Close()
		return
	}
	defer p.unregisterConns(clientConn, upstreamConn)

	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			_ = clientConn.Close()
			_ = upstreamConn.Close()
		})
	}

	idleTimer := newActivityTimer(p.idleTimeout, closeBoth)
	defer idleTimer.Stop()
	lifetimeTimer := time.AfterFunc(p.maxLifetime, closeBoth)
	defer lifetimeTimer.Stop()

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		closeBoth()
		return
	}
	idleTimer.Touch()

	// Drain any pipelined TLS ClientHello bytes already buffered by net/http.
	var clientReader io.Reader = clientConn
	if bufRW != nil && bufRW.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(
			io.LimitReader(bufRW.Reader, int64(bufRW.Reader.Buffered())),
			clientConn,
		)
	}

	var copyWG sync.WaitGroup
	copyWG.Add(1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				p.logger.Error(
					"scrape egress proxy tunnel recovered from panic",
					"panic",
					rec,
					"stack",
					string(debug.Stack()),
				)
			}
			closeBoth()
			copyWG.Done()
		}()
		copyTunnelDirection(upstreamConn, clientReader, idleTimer)
	}()

	copyTunnelDirection(clientConn, upstreamConn, idleTimer)
	closeBoth()
	copyWG.Wait()
}

func copyTunnelDirection(dst io.Writer, src io.Reader, idleTimer *activityTimer) {
	buf := make([]byte, proxyCopyBufferSize)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return
			}
			idleTimer.Touch()
		}
		if readErr != nil {
			return
		}
	}
}

type activityTimer struct {
	mu      sync.Mutex
	timer   *time.Timer
	timeout time.Duration
	stopped bool
}

func newActivityTimer(timeout time.Duration, onExpire func()) *activityTimer {
	t := &activityTimer{timeout: timeout}
	if timeout > 0 && onExpire != nil {
		t.timer = time.AfterFunc(timeout, onExpire)
	}
	return t
}

func (t *activityTimer) Touch() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.stopped && t.timer != nil {
		t.timer.Reset(t.timeout)
	}
	t.mu.Unlock()
}

func (t *activityTimer) Stop() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.stopped = true
	if t.timer != nil {
		t.timer.Stop()
	}
	t.mu.Unlock()
}

func (p *EgressProxy) rejectInvalidTarget(w http.ResponseWriter, method, msg string) {
	p.notifyBlocked(EgressBlockInvalidTarget)
	p.warnBlocked(
		EgressBlockInvalidTarget,
		"scrape egress proxy rejected invalid target",
		"method",
		method,
		"reason",
		EgressBlockInvalidTarget,
	)
	http.Error(w, msg, http.StatusBadRequest)
}

func (p *EgressProxy) writeTargetError(
	w http.ResponseWriter,
	method string,
	targetID int,
	host string,
	port int,
	err error,
) {
	if errors.Is(err, outbound.ErrBlockedAddress) {
		reason := outbound.ErrBlockedAddress.Error()
		p.recordTargetError(targetID, host, port, reason)
		p.notifyBlocked(EgressBlockPolicy)
		p.warnBlocked(
			EgressBlockPolicy,
			"scrape egress proxy blocked outbound target",
			"method",
			method,
			"target_host",
			host,
			"target_port",
			port,
			"reason",
			EgressBlockPolicy,
		)
		http.Error(w, reason, http.StatusForbidden)
		return
	}
	if errors.Is(err, outbound.ErrInvalidTarget) {
		p.notifyBlocked(EgressBlockInvalidTarget)
		p.warnBlocked(
			EgressBlockInvalidTarget,
			"scrape egress proxy rejected invalid target",
			"method",
			method,
			"target_host",
			host,
			"target_port",
			port,
			"reason",
			EgressBlockInvalidTarget,
		)
		http.Error(w, outbound.SanitizeError(err), http.StatusBadRequest)
		return
	}
	if errors.Is(err, errResponseHeaderTooLarge) || errors.Is(err, errInvalidUpstreamResponse) {
		p.clearTargetError(targetID, host, port)
		p.notifyBlocked(EgressBlockInvalidTarget)
		p.warnBlocked(
			EgressBlockInvalidTarget,
			"scrape egress proxy rejected invalid upstream response",
			"method",
			method,
			"target_host",
			host,
			"target_port",
			port,
			"reason",
			EgressBlockInvalidTarget,
			"error",
			outbound.SanitizeError(err),
		)
		http.Error(w, outbound.SanitizeError(err), http.StatusBadGateway)
		return
	}
	// Any non-policy failure (e.g. connection refused, timeout, DNS NXDOMAIN)
	// clears a previously recorded policy or capacity error for this target so
	// scrape health does not show a stale refusal reason.
	p.clearTargetError(targetID, host, port)
	status := http.StatusBadGateway
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		status = http.StatusGatewayTimeout
	}
	http.Error(w, outbound.SanitizeError(err), status)
}

func (p *EgressProxy) warnBlocked(reason EgressBlockReason, msg string, args ...any) {
	if p.warnLogLimiter != nil && !p.warnLogLimiter.Allow(string(reason)).Allowed {
		return
	}
	p.logger.Warn(msg, args...)
}

func (p *EgressProxy) notifyBlocked(reason EgressBlockReason) {
	if p.onBlocked != nil {
		p.onBlocked(reason)
	}
}

func (p *EgressProxy) recordTargetError(targetID int, host string, port int, reason string) {
	if reason == "" {
		return
	}
	now := p.now()
	p.blockedMu.Lock()
	defer p.blockedMu.Unlock()
	if targetID > 0 {
		evictExpiredOrOldestInt(p.targetErrors, targetID, now)
		p.targetErrors[targetID] = blockedTargetEntry{reason: reason, at: now}
	}
	if host != "" && port > 0 {
		key := outbound.HostPortKey(host, port)
		evictExpiredOrOldestString(p.blockedTargets, key, now)
		p.blockedTargets[key] = blockedTargetEntry{reason: reason, at: now}
	}
}

func evictExpiredOrOldestString(m map[string]blockedTargetEntry, incoming string, now time.Time) {
	if len(m) < maxTrackedBlockedTargets {
		return
	}
	if _, exists := m[incoming]; exists {
		return
	}
	var oldestKey string
	var oldestAt time.Time
	for k, v := range m {
		if now.Sub(v.at) > blockedTargetReasonTTL {
			delete(m, k)
			continue
		}
		if oldestKey == "" || v.at.Before(oldestAt) {
			oldestKey = k
			oldestAt = v.at
		}
	}
	if len(m) >= maxTrackedBlockedTargets && oldestKey != "" {
		delete(m, oldestKey)
	}
}

func evictExpiredOrOldestInt(m map[int]blockedTargetEntry, incoming int, now time.Time) {
	if len(m) < maxTrackedBlockedTargets {
		return
	}
	if _, exists := m[incoming]; exists {
		return
	}
	var oldestKey int
	var oldestAt time.Time
	hasOldest := false
	for k, v := range m {
		if now.Sub(v.at) > blockedTargetReasonTTL {
			delete(m, k)
			continue
		}
		if !hasOldest || v.at.Before(oldestAt) {
			oldestKey = k
			oldestAt = v.at
			hasOldest = true
		}
	}
	if len(m) >= maxTrackedBlockedTargets && hasOldest {
		delete(m, oldestKey)
	}
}

func (p *EgressProxy) clearTargetError(targetID int, host string, port int) {
	p.blockedMu.Lock()
	if targetID > 0 {
		delete(p.targetErrors, targetID)
	}
	if host != "" && port > 0 {
		delete(p.blockedTargets, outbound.HostPortKey(host, port))
	}
	p.blockedMu.Unlock()
}

func (p *EgressProxy) registerConns(conns ...net.Conn) bool {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	if p.shutting {
		return false
	}
	for _, conn := range conns {
		if conn != nil {
			p.activeConns[conn] = struct{}{}
		}
	}
	p.connWG.Add(1)
	return true
}

func (p *EgressProxy) unregisterConns(conns ...net.Conn) {
	for _, conn := range conns {
		if conn != nil {
			_ = conn.Close()
		}
	}
	p.connMu.Lock()
	for _, conn := range conns {
		if conn != nil {
			delete(p.activeConns, conn)
		}
	}
	p.connMu.Unlock()
	p.connWG.Done()
}

func (p *EgressProxy) closeActiveConns() {
	p.connMu.Lock()
	p.shutting = true
	conns := make([]net.Conn, 0, len(p.activeConns))
	for conn := range p.activeConns {
		conns = append(conns, conn)
	}
	p.connMu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

func (p *EgressProxy) activeConnCount() int {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	return len(p.activeConns)
}

var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Proxy-Connection":    {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

func copyForwardedHeaders(dst, src http.Header) {
	connTokens := make(map[string]struct{})
	for _, val := range src.Values("Connection") {
		for _, token := range strings.Split(val, ",") {
			if trimmed := strings.TrimSpace(token); trimmed != "" {
				connTokens[http.CanonicalHeaderKey(trimmed)] = struct{}{}
			}
		}
	}
	for k, vals := range src {
		ck := http.CanonicalHeaderKey(k)
		if _, skip := hopByHopHeaders[ck]; skip {
			continue
		}
		if _, skip := connTokens[ck]; skip {
			continue
		}
		for _, v := range vals {
			dst.Add(ck, v)
		}
	}
}
