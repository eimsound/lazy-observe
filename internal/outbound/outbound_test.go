package outbound

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type staticResolver struct {
	addrs []netip.Addr
	err   error
	calls int
}

func (r *staticResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return r.addrs, nil
}

func TestIsBlockedIPAndCheckIP(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.1.2.3",
		"127.0.0.1",
		"127.255.255.254",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"100.100.100.200",
		"198.18.0.1",
		"224.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"fc00::1",
		"fe80::1",
		"fd00:ec2::254",
		"ff02::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"::ffff:10.0.0.5",
	}
	var strict Policy
	for _, raw := range blocked {
		ip := netip.MustParseAddr(raw)
		if !IsBlockedIP(ip) {
			t.Errorf("IsBlockedIP(%s) = false, want true", raw)
		}
		if err := strict.CheckIP(ip, raw, 80); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("strict.CheckIP(%s) = %v, want ErrBlockedAddress", raw, err)
		}
	}

	allowed := []string{"1.1.1.1", "8.8.8.8", "93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"}
	for _, raw := range allowed {
		ip := netip.MustParseAddr(raw)
		if IsBlockedIP(ip) {
			t.Errorf("IsBlockedIP(%s) = true, want false", raw)
		}
		if err := strict.CheckIP(ip, raw, 443); err != nil {
			t.Errorf("strict.CheckIP(%s) = %v, want nil", raw, err)
		}
	}
}

func TestAllowlistAndBlockedPlatformPorts(t *testing.T) {
	policy, err := ParseAllowlist([]string{"127.0.0.1:11434", "10.0.0.0/8", "ollama.internal:11434"})
	if err != nil {
		t.Fatal(err)
	}
	policy.BlockedPorts = map[int]struct{}{18428: {}, 3100: {}}

	if err := policy.CheckIP(netip.MustParseAddr("127.0.0.1"), "127.0.0.1", 11434); err != nil {
		t.Fatalf("allowlisted 127.0.0.1:11434 rejected: %v", err)
	}
	if err := policy.CheckIP(netip.MustParseAddr("127.0.0.1"), "127.0.0.1", 18428); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("loopback platform port 18428 should be blocked: %v", err)
	}
	if err := policy.CheckIP(netip.MustParseAddr("127.0.0.1"), "127.0.0.1", 8080); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("non-allowlisted loopback port 8080 should be blocked: %v", err)
	}
	if err := policy.CheckIP(netip.MustParseAddr("10.1.2.3"), "internal.svc", 443); err != nil {
		t.Fatalf("allowlisted CIDR 10.1.2.3 rejected: %v", err)
	}
	if err := policy.CheckIP(netip.MustParseAddr("172.16.0.1"), "ollama.internal", 11434); err != nil {
		t.Fatalf("allowlisted host ollama.internal:11434 rejected: %v", err)
	}
	// Hostname allowlist must never permit cloud metadata IP.
	for _, metaIP := range []string{"169.254.169.254", "fd00:ec2::254"} {
		if err := policy.CheckIP(
			netip.MustParseAddr(metaIP),
			"ollama.internal",
			11434,
		); !errors.Is(
			err,
			ErrBlockedAddress,
		) {
			t.Fatalf("hostname allowlist must not allow metadata IP %s: %v", metaIP, err)
		}
	}
	// Even with loopback CIDR allowlisted, blocked platform ports remain denied.
	loopbackCIDR, err := ParseAllowlist([]string{"127.0.0.1/32"})
	if err != nil {
		t.Fatal(err)
	}
	loopbackCIDR.BlockedPorts = map[int]struct{}{18428: {}}
	if err := loopbackCIDR.CheckIP(
		netip.MustParseAddr("127.0.0.1"),
		"127.0.0.1",
		18428,
	); !errors.Is(
		err,
		ErrBlockedAddress,
	) {
		t.Fatalf("blocked platform port must override loopback CIDR: %v", err)
	}
}

func TestLinkLocalMetadataAndBlockedHostPortsAlwaysDenied(t *testing.T) {
	metadataIPs := []string{
		"169.254.169.254",
		"169.254.1.2",
		"100.100.100.200",
		"fe80::1",
		"fd00:ec2::254",
		"::ffff:169.254.169.254",
		"::ffff:100.100.100.200",
	}
	broadAllowlist, err := ParseAllowlist([]string{
		"0.0.0.0/0",
		"::/0",
		"169.254.0.0/16",
		"fe80::/10",
		"169.254.169.254",
		"100.100.100.200",
		"fd00:ec2::254",
		"metadata-alias.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	policies := []struct {
		name   string
		policy Policy
	}{
		{name: "allow-private", policy: Policy{AllowPrivate: true}},
		{name: "broad-allowlist", policy: broadAllowlist},
	}
	for _, tc := range policies {
		for _, raw := range metadataIPs {
			ip := netip.MustParseAddr(raw)
			if err := tc.policy.CheckIP(ip, "metadata-alias.example", 80); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("%s CheckIP(%s) = %v, want ErrBlockedAddress", tc.name, raw, err)
			}
		}
		dialer := &SafeDialer{
			Policy: tc.policy,
			Resolver: &staticResolver{
				addrs: []netip.Addr{netip.MustParseAddr("169.254.169.254")},
			},
		}
		if _, err := dialer.DialContext(context.Background(), "tcp", "metadata-alias.example:80"); !errors.Is(
			err,
			ErrBlockedAddress,
		) {
			t.Errorf("%s SafeDialer metadata rebind err=%v want ErrBlockedAddress", tc.name, err)
		}
	}

	// BlockedHostPorts blocks platform endpoints even when AllowPrivate or CIDR allowlists match.
	hostPolicy, err := ParseAllowlist([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	hostPolicy.BlockedHostPorts = map[string]struct{}{
		NormalizeHostPort("VMInsert.Internal:443"): {},
		NormalizeHostPort("10.0.0.9:443"):          {},
	}
	if _, err := ValidateURL("https://vminsert.internal:443/api/v1/write", hostPolicy); !errors.Is(
		err,
		ErrBlockedAddress,
	) {
		t.Fatalf("ValidateURL blocked host:port err=%v want ErrBlockedAddress", err)
	}
	dialer := &SafeDialer{
		Policy: hostPolicy,
		Resolver: &staticResolver{
			addrs: []netip.Addr{netip.MustParseAddr("10.0.0.9")},
		},
	}
	if _, err := dialer.DialContext(context.Background(), "tcp", "alias.internal:443"); !errors.Is(
		err,
		ErrBlockedAddress,
	) {
		t.Fatalf("SafeDialer blocked resolved IP:port err=%v want ErrBlockedAddress", err)
	}
	if err := hostPolicy.CheckIP(netip.MustParseAddr("10.0.0.10"), "allowed.internal", 443); err != nil {
		t.Fatalf("non-blocked private IP rejected: %v", err)
	}
}

func TestZonedIPv6BlockedByPolicy(t *testing.T) {
	zonedBlocked := []string{
		"64:ff9b::a00:5%lo",
		"64:ff9b:1::1%eth0",
		"100::1%lo",
		"fe80::1%lo",
		"fd00:ec2::254%lo",
		"fd20:ce::254%lo",
	}
	var strict Policy
	for _, raw := range zonedBlocked {
		ip := netip.MustParseAddr(raw)
		if !IsBlockedIP(ip) {
			t.Errorf("IsBlockedIP(%s) = false, want true", raw)
		}
		if err := strict.CheckIP(ip, raw, 9100); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("strict.CheckIP(%s) = %v, want ErrBlockedAddress", raw, err)
		}
	}

	zonedMetadata := []string{
		"fe80::1%lo",
		"fd00:ec2::254%lo",
		"fd20:ce::254%lo",
	}
	broadAllowlist, err := ParseAllowlist([]string{"0.0.0.0/0", "::/0", "fc00::/7", "fe80::/10"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		policy Policy
	}{
		{name: "allow-private", policy: Policy{AllowPrivate: true}},
		{name: "broad-allowlist", policy: broadAllowlist},
	} {
		for _, raw := range zonedMetadata {
			ip := netip.MustParseAddr(raw)
			if err := tc.policy.CheckIP(ip, raw, 9100); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("%s CheckIP(%s) = %v, want ErrBlockedAddress", tc.name, raw, err)
			}
		}
	}

	for _, rawURL := range []string{
		"https://[64:ff9b::a00:5%25lo]:9100/metrics",
		"https://[64:ff9b::a00:5%252525lo]:9100/metrics",
		"https://[100::1%25lo]:9100/metrics",
		"https://[fe80::1%25eth0]:9100/metrics",
		"https://[fd00:ec2::254%25lo]:9100/metrics",
		"https://[fd20:ce::254%25lo]:9100/metrics",
	} {
		if _, err := ValidateURL(rawURL, strict); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("ValidateURL(%q, strict) = %v, want ErrBlockedAddress", rawURL, err)
		}
	}
}

func TestAdditionalDeniedAndMetadataRanges(t *testing.T) {
	alwaysDenied := []string{
		"168.63.129.16",
		"::ffff:168.63.129.16",
		"fd20:ce::254",
		"fd20:ce::254%lo",
	}
	broadAllowlist, err := ParseAllowlist([]string{
		"0.0.0.0/0",
		"::/0",
		"168.63.129.16/32",
		"fd20:ce::254/128",
		"fc00::/7",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range alwaysDenied {
		ip := netip.MustParseAddr(raw)
		if !IsBlockedIP(ip) {
			t.Errorf("IsBlockedIP(%s) = false, want true", raw)
		}
		for _, tc := range []struct {
			name   string
			policy Policy
		}{
			{"strict", Policy{}},
			{"allow-private", Policy{AllowPrivate: true}},
			{"broad-allowlist", broadAllowlist},
		} {
			if err := tc.policy.CheckIP(ip, raw, 80); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("%s CheckIP(%s) = %v, want ErrBlockedAddress", tc.name, raw, err)
			}
		}
	}

	nonPublicAllowlistable := []struct {
		ip   string
		cidr string
	}{
		{ip: "2002::1", cidr: "2002::/16"},
		{ip: "2002:0a00:0001::1", cidr: "2002::/16"},
		{ip: "2001::1", cidr: "2001::/32"},
		{ip: "fec0::1", cidr: "fec0::/10"},
	}
	var strict Policy
	for _, tc := range nonPublicAllowlistable {
		ip := netip.MustParseAddr(tc.ip)
		if !IsBlockedIP(ip) {
			t.Errorf("IsBlockedIP(%s) = false, want true", tc.ip)
		}
		if err := strict.CheckIP(ip, tc.ip, 9100); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("strict.CheckIP(%s) = %v, want ErrBlockedAddress", tc.ip, err)
		}
		allowPolicy, err := ParseAllowlist([]string{tc.cidr})
		if err != nil {
			t.Fatal(err)
		}
		if err := allowPolicy.CheckIP(ip, tc.ip, 9100); err != nil {
			t.Errorf("allowlist(%s) CheckIP(%s) = %v, want nil", tc.cidr, tc.ip, err)
		}
		if err := (Policy{AllowPrivate: true}).CheckIP(ip, tc.ip, 9100); err != nil {
			t.Errorf("AllowPrivate CheckIP(%s) = %v, want nil", tc.ip, err)
		}
	}

	// Public global IPv6 outside 2001::/32 (Teredo) remains permitted.
	publicIPv6 := netip.MustParseAddr("2001:4860:4860::8888")
	if IsBlockedIP(publicIPv6) {
		t.Errorf("IsBlockedIP(%s) = true, want false", publicIPv6)
	}
	if err := strict.CheckIP(publicIPv6, publicIPv6.String(), 443); err != nil {
		t.Errorf("strict.CheckIP(%s) = %v, want nil", publicIPv6, err)
	}
}

func TestNormalizePortAndValidateURL(t *testing.T) {
	badURLs := []string{
		"",
		"ftp://example.com/hook",
		"file:///etc/passwd",
		"http://example.com:080/hook",
		"http://example.com:00443/hook",
		"http://example.com:0/hook",
		"http://example.com:70000/hook",
		"http://example.com:/hook",
		"http://127.0.0.1:8080/hook",
		"http://localhost:8080/hook",
		"http://169.254.169.254/latest/meta-data/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://metadata/computeMetadata/v1",
		"http://metadata.google.internal./computeMetadata/v1",
		"https://METADATA.GOOG/hook",
		"http://instance-data/latest",
		"http://instance-data.ec2.internal/latest",
		"http://[::ffff:127.0.0.1]:8080/hook",
		"http://10.0.0.1/hook",
	}
	for _, raw := range badURLs {
		if _, err := ValidateURL(raw, Policy{}); err == nil {
			t.Errorf("ValidateURL(%q) succeeded, want error", raw)
		}
	}

	if _, err := ValidateURL("https://hooks.example.com:443/notify", Policy{}); err != nil {
		t.Fatalf("valid public URL rejected: %v", err)
	}

	// Cloud metadata hostnames must be rejected at config validation time without DNS,
	// even if allowlisted or with AllowPrivate set in Policy.
	for _, policy := range []Policy{
		{},
		{AllowPrivate: true},
		{AllowedHosts: []AllowedHost{{Host: "metadata.google.internal"}}},
	} {
		for _, host := range []string{
			"metadata",
			"metadata.google.internal",
			"metadata.google.internal.",
			"METADATA.GOOG",
			"instance-data",
			"instance-data.ec2.internal",
		} {
			if _, err := ValidateURL("http://"+host+"/latest", policy); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("ValidateURL(%q, %+v) err=%v want ErrBlockedAddress", host, policy, err)
			}
			if err := ValidateHostPort(host, 587, policy); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("ValidateHostPort(%q, %+v) err=%v want ErrBlockedAddress", host, policy, err)
			}
		}
	}
}

func TestSafeDialerBlocksDNSRebindingAndDualRecords(t *testing.T) {
	// Host resolves to both a public IP and loopback -> must be rejected.
	resolver := &staticResolver{
		addrs: []netip.Addr{
			netip.MustParseAddr("93.184.216.34"),
			netip.MustParseAddr("127.0.0.1"),
		},
	}
	dialer := &SafeDialer{Resolver: resolver}
	if _, err := dialer.DialContext(context.Background(), "tcp", "rebind.example:443"); !errors.Is(
		err,
		ErrBlockedAddress,
	) {
		t.Fatalf("dual-record DNS rebinding err=%v want ErrBlockedAddress", err)
	}
	if resolver.calls != 1 {
		t.Fatalf("resolver calls=%d want 1", resolver.calls)
	}

	// Leading-zero port must be rejected before resolution.
	resolver.calls = 0
	if _, err := dialer.DialContext(context.Background(), "tcp", "rebind.example:0443"); !errors.Is(
		err,
		ErrInvalidTarget,
	) {
		t.Fatalf("leading-zero port err=%v want ErrInvalidTarget", err)
	}
	if resolver.calls != 0 {
		t.Fatalf("resolver should not be called on invalid port, calls=%d", resolver.calls)
	}

	// Cloud metadata hostnames must be rejected during DialContext without invoking DNS.
	for _, target := range []string{
		"metadata:80",
		"metadata.google.internal:80",
		"metadata.google.internal.:443",
		"METADATA.GOOG:443",
		"instance-data:80",
		"instance-data.ec2.internal:80",
	} {
		resolver.calls = 0
		if _, err := dialer.DialContext(context.Background(), "tcp", target); !errors.Is(err, ErrBlockedAddress) {
			t.Fatalf("metadata DialContext(%q) err=%v want ErrBlockedAddress", target, err)
		}
		if resolver.calls != 0 {
			t.Fatalf("resolver should not be called for metadata host %q, calls=%d", target, resolver.calls)
		}
	}
}

func TestSafeHTTPClientBlocksRedirectsAndSecrets(t *testing.T) {
	var secondHit bool
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer second.Close()

	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL, http.StatusFound)
	}))
	defer first.Close()

	client := NewHTTPClient(2*time.Second, Policy{AllowPrivate: true})
	req, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodGet,
		first.URL+"?access_token=top-secret",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-api-key", "anthropic-secret")
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("redirect err=%v want ErrRedirectBlocked", err)
	}
	if secondHit {
		t.Fatal("redirect target was contacted")
	}
	sanitized := SanitizeError(err)
	if strings.Contains(sanitized, "top-secret") || strings.Contains(sanitized, first.URL) {
		t.Fatalf("sanitized error leaked URL/token: %q", sanitized)
	}
}

func TestSanitizeURLAndError(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		noLeaks []string
	}{
		{
			in:      "https://oapi.dingtalk.com/robot/send?access_token=ding-secret-123&sign=sig-xyz",
			want:    "https://oapi.dingtalk.com/robot/send?access_token=REDACTED&sign=REDACTED",
			noLeaks: []string{"ding-secret-123", "sig-xyz"},
		},
		{
			in:      "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=wecom-secret-456",
			want:    "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=REDACTED",
			noLeaks: []string{"wecom-secret-456"},
		},
		{
			in:      "https://open.feishu.cn/open-apis/bot/v2/hook/feishu-uuid-secret",
			want:    "https://open.feishu.cn/open-apis/bot/v2/hook/REDACTED",
			noLeaks: []string{"feishu-uuid-secret"},
		},
		{
			in:      "https://hooks.slack.com/services/T123/B456/slack-secret-789",
			want:    "https://hooks.slack.com/services/REDACTED",
			noLeaks: []string{"T123", "B456", "slack-secret-789"},
		},
		{
			in:      "https://user:pass@example.com/notify?token=abc#frag",
			want:    "https://example.com/notify?token=REDACTED",
			noLeaks: []string{"user", "pass", "abc", "frag"},
		},
		{
			in:   "http://127.0.0.1:12345",
			want: "http://127.0.0.1:12345",
		},
	}
	for _, tc := range cases {
		got := SanitizeURL(tc.in)
		if got != tc.want {
			t.Errorf("SanitizeURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
		for _, secret := range tc.noLeaks {
			if strings.Contains(got, secret) {
				t.Errorf("SanitizeURL(%q) leaked %q in %q", tc.in, secret, got)
			}
		}
	}

	urlErr := &url.Error{
		Op:  "Post",
		URL: "https://oapi.dingtalk.com/robot/send?access_token=ding-secret-999",
		Err: &net.OpError{
			Op:   "dial",
			Net:  "tcp",
			Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.5"), Port: 6379},
			Err:  errors.New("connect: connection refused"),
		},
	}
	gotErr := SanitizeError(urlErr)
	for _, forbidden := range []string{"ding-secret-999", "oapi.dingtalk.com", "10.0.0.5", "6379", "connection refused"} {
		if strings.Contains(gotErr, forbidden) {
			t.Errorf("SanitizeError leaked %q in %q", forbidden, gotErr)
		}
	}
}

func TestNAT64AndIPv4CompatibleMetadataAlwaysBlocked(t *testing.T) {
	metadataEmbedded := []string{
		"64:ff9b::a9fe:a9fe",       // NAT64 169.254.169.254
		"64:ff9b::169.254.169.254", // NAT64 169.254.169.254 (dotted form)
		"64:ff9b::169.254.1.2",     // NAT64 link-local
		"64:ff9b::168.63.129.16",   // NAT64 Azure WireServer
		"64:ff9b::100.100.100.200", // NAT64 Alibaba metadata
		"::a9fe:a9fe",              // IPv4-compatible 169.254.169.254
		"::169.254.169.254",        // IPv4-compatible 169.254.169.254 (dotted form)
		"::169.254.1.2",            // IPv4-compatible link-local
		"::168.63.129.16",          // IPv4-compatible Azure WireServer
		"::100.100.100.200",        // IPv4-compatible Alibaba metadata
	}
	allowlist, err := ParseAllowlist([]string{
		"64:ff9b::/96",
		"::/96",
		"::/0",
		"64:ff9b::a9fe:a9fe",
		"::a9fe:a9fe",
		"embedded-meta.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	policies := []struct {
		name   string
		policy Policy
	}{
		{name: "strict", policy: Policy{}},
		{name: "allowlist", policy: allowlist},
		{name: "allow-private", policy: Policy{AllowPrivate: true}},
	}
	for _, tc := range policies {
		for _, raw := range metadataEmbedded {
			ip := netip.MustParseAddr(raw)
			if !IsBlockedIP(ip) {
				t.Errorf("IsBlockedIP(%s) = false, want true", raw)
			}
			if err := tc.policy.CheckIP(ip, "embedded-meta.example", 80); !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("%s CheckIP(%s) = %v, want ErrBlockedAddress", tc.name, raw, err)
			}
		}
	}

	// Non-metadata NAT64 addresses stay blocked by default, but remain allowlistable.
	nat64Private := netip.MustParseAddr("64:ff9b::10.0.0.5")
	if err := (Policy{}).CheckIP(nat64Private, "64:ff9b::10.0.0.5", 9100); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("strict CheckIP(nat64 private) = %v, want ErrBlockedAddress", err)
	}
	if err := allowlist.CheckIP(nat64Private, "64:ff9b::10.0.0.5", 9100); err != nil {
		t.Fatalf("allowlist CheckIP(nat64 private) = %v, want nil", err)
	}
	if err := (Policy{AllowPrivate: true}).CheckIP(nat64Private, "64:ff9b::10.0.0.5", 9100); err != nil {
		t.Fatalf("AllowPrivate CheckIP(nat64 private) = %v, want nil", err)
	}
}

func TestDeprecatedIPv4CompatiblePrefixNonPublic(t *testing.T) {
	allowCompat, err := ParseAllowlist([]string{"::/96"})
	if err != nil {
		t.Fatal(err)
	}
	allowCompat.BlockedPorts = map[int]struct{}{3100: {}, 18428: {}}

	allowLoopback, err := ParseAllowlist([]string{"::1"})
	if err != nil {
		t.Fatal(err)
	}
	allowLoopback.BlockedPorts = map[int]struct{}{3100: {}}

	cases := []struct {
		name               string
		ip                 string
		port               int
		wantStrictBlocked  bool
		wantCompatAllowed  bool
		wantAllowPrivAllow bool
	}{
		{
			name:               "ipv4-compatible loopback",
			ip:                 "::127.0.0.1",
			port:               9100,
			wantStrictBlocked:  true,
			wantCompatAllowed:  true,
			wantAllowPrivAllow: true,
		},
		{
			name:               "ipv4-compatible loopback platform port stays blocked",
			ip:                 "::127.0.0.1",
			port:               3100,
			wantStrictBlocked:  true,
			wantCompatAllowed:  false,
			wantAllowPrivAllow: true, // AllowPrivate policy below has no BlockedPorts
		},
		{
			name:               "ipv4-compatible private",
			ip:                 "::10.0.0.5",
			port:               9100,
			wantStrictBlocked:  true,
			wantCompatAllowed:  true,
			wantAllowPrivAllow: true,
		},
		{
			name:               "ipv4-compatible public-looking",
			ip:                 "::1.1.1.1",
			port:               9100,
			wantStrictBlocked:  true,
			wantCompatAllowed:  true,
			wantAllowPrivAllow: true,
		},
		{
			name:               "unspecified :: always blocked",
			ip:                 "::",
			port:               9100,
			wantStrictBlocked:  true,
			wantCompatAllowed:  false,
			wantAllowPrivAllow: false,
		},
		{
			name:               "loopback ::1 keeps existing handling",
			ip:                 "::1",
			port:               9100,
			wantStrictBlocked:  true,
			wantCompatAllowed:  true,
			wantAllowPrivAllow: true,
		},
		{
			name:               "loopback ::1 platform port stays blocked",
			ip:                 "::1",
			port:               3100,
			wantStrictBlocked:  true,
			wantCompatAllowed:  false,
			wantAllowPrivAllow: true,
		},
	}

	var strict Policy
	allowPriv := Policy{AllowPrivate: true}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := netip.MustParseAddr(tc.ip)
			if IsBlockedIP(addr) != tc.wantStrictBlocked {
				t.Fatalf("IsBlockedIP(%s) = %v, want %v", tc.ip, !tc.wantStrictBlocked, tc.wantStrictBlocked)
			}
			if err := strict.CheckIP(addr, tc.ip, tc.port); (err != nil) != tc.wantStrictBlocked {
				t.Fatalf("strict.CheckIP(%s:%d) = %v, wantBlocked=%v", tc.ip, tc.port, err, tc.wantStrictBlocked)
			}
			if err := allowCompat.CheckIP(addr, tc.ip, tc.port); (err == nil) != tc.wantCompatAllowed {
				t.Fatalf("allowCompat.CheckIP(%s:%d) = %v, wantAllowed=%v", tc.ip, tc.port, err, tc.wantCompatAllowed)
			}
			if err := allowPriv.CheckIP(addr, tc.ip, tc.port); (err == nil) != tc.wantAllowPrivAllow {
				t.Fatalf("allowPriv.CheckIP(%s:%d) = %v, wantAllowed=%v", tc.ip, tc.port, err, tc.wantAllowPrivAllow)
			}
		})
	}

	// Verify URL validation rejects [::127.0.0.1] under default policy.
	if _, err := ValidateURL("http://[::127.0.0.1]:9100/metrics", strict); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("ValidateURL([::127.0.0.1]) = %v, want ErrBlockedAddress", err)
	}
	// Verify ::1 still works when explicitly allowlisted on non-platform ports and blocked on platform ports.
	if err := allowLoopback.CheckIP(netip.MustParseAddr("::1"), "::1", 9100); err != nil {
		t.Fatalf("allowLoopback CheckIP(::1:9100) = %v, want nil", err)
	}
	if err := allowLoopback.CheckIP(netip.MustParseAddr("::1"), "::1", 3100); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("allowLoopback CheckIP(::1:3100) = %v, want ErrBlockedAddress", err)
	}
}

func TestParseAllowlistRejectsZonedIPv6(t *testing.T) {
	zonedEntries := []string{
		"fe80::1%eth0",
		"fc00::1%lo",
		"::1%lo0",
		"[fc00::1%lo]:9100",
		"[::1%eth0]:11434",
		"fc00::1%25lo",
		"[fc00::1%25lo]:9100",
		"fe80::%eth0/64",
	}
	for _, entry := range zonedEntries {
		_, err := ParseAllowlist([]string{entry})
		if !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("ParseAllowlist(%q) err=%v, want ErrInvalidTarget", entry, err)
			continue
		}
		if !strings.Contains(err.Error(), entry) {
			t.Errorf("ParseAllowlist(%q) err=%q does not name offending entry", entry, err.Error())
		}
	}
}

type alternatingResolver struct {
	answers [][]netip.Addr
	calls   atomic.Int32
}

func (r *alternatingResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	idx := int(r.calls.Add(1) - 1)
	if idx >= len(r.answers) {
		idx = len(r.answers) - 1
	}
	return r.answers[idx], nil
}

func listenPairedLoopback(t *testing.T) (allowedLn, canaryLn net.Listener, port int) {
	t.Helper()
	for attempt := 0; attempt < 32; attempt++ {
		ln1, err := net.Listen("tcp", "127.0.0.2:0")
		if err != nil {
			t.Fatalf("listen 127.0.0.2:0: %v", err)
		}
		p := ln1.Addr().(*net.TCPAddr).Port
		ln2, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err != nil {
			_ = ln1.Close()
			continue
		}
		return ln1, ln2, p
	}
	t.Fatal("failed to bind paired 127.0.0.2 and 127.0.0.1 listeners on the same port")
	return nil, nil, 0
}

func TestSafeDialerConnectsToFirstResolvedIPWithoutRedialRebind(t *testing.T) {
	allowedLn, canaryLn, port := listenPairedLoopback(t)
	defer allowedLn.Close()
	defer canaryLn.Close()

	var allowedHits, canaryHits atomic.Int32
	allowedDone := make(chan struct{})
	go func() {
		defer close(allowedDone)
		c, err := allowedLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		allowedHits.Add(1)
		_, _ = c.Write([]byte("allowed\n"))
	}()
	canaryDone := make(chan struct{})
	go func() {
		defer close(canaryDone)
		for {
			c, err := canaryLn.Accept()
			if err != nil {
				return
			}
			canaryHits.Add(1)
			_, _ = c.Write([]byte("canary\n"))
			_ = c.Close()
		}
	}()

	policy, err := ParseAllowlist([]string{net.JoinHostPort("127.0.0.2", strconv.Itoa(port))})
	if err != nil {
		t.Fatal(err)
	}
	resolver := &alternatingResolver{
		answers: [][]netip.Addr{
			{netip.MustParseAddr("127.0.0.2")},
			{netip.MustParseAddr("127.0.0.1")},
		},
	}
	dialer := NewDialer(policy)
	dialer.Resolver = resolver

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// First dial: resolver returns allowed 127.0.0.2 on lookup 1 and blocked
	// 127.0.0.1 on lookup 2. SafeDialer must resolve once and dial 127.0.0.2.
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("rebind.example", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("first DialContext failed: %v", err)
	}
	buf := make([]byte, 32)
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	n, readErr := conn.Read(buf)
	_ = conn.Close()
	if readErr != nil {
		t.Fatalf("read from dialed conn: %v", readErr)
	}
	if got := string(buf[:n]); got != "allowed\n" {
		t.Fatalf("dialed server greeting = %q, want %q", got, "allowed\n")
	}
	<-allowedDone
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("resolver calls after first dial = %d, want 1", calls)
	}
	if hits := allowedHits.Load(); hits != 1 {
		t.Fatalf("allowed listener hits = %d, want 1", hits)
	}

	// Second dial: resolver now returns blocked 127.0.0.1; must be refused.
	conn2, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("rebind.example", strconv.Itoa(port)))
	if conn2 != nil {
		_ = conn2.Close()
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("second DialContext err = %v, want ErrBlockedAddress", err)
	}
	if calls := resolver.calls.Load(); calls != 2 {
		t.Fatalf("resolver calls after second dial = %d, want 2", calls)
	}

	_ = canaryLn.Close()
	<-canaryDone
	if hits := canaryHits.Load(); hits != 0 {
		t.Fatalf("canary listener received %d connections, want 0", hits)
	}
}
