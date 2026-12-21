package tlsclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/imroc/req/v3"
)

var (
	ErrBlockedURL = errors.New("blocked external URL")
)

type Options struct {
	ProxyURL      string
	SkipSSLVerify bool
	Timeout       time.Duration
	UserAgent     string
	Impersonate   bool
	SSRFProtect   bool
}

// NewReqClient creates a req/v3 client with optional Chrome TLS fingerprinting,
// proxy routing, and SSL verification settings.
func NewReqClient(opts Options) *req.Client {
	c := req.C()
	if opts.Impersonate {
		c.ImpersonateChrome()
	}
	if opts.Timeout > 0 {
		c.SetTimeout(opts.Timeout)
	} else {
		c.SetTimeout(60 * time.Second)
	}
	if strings.TrimSpace(opts.UserAgent) != "" {
		c.SetUserAgent(strings.TrimSpace(opts.UserAgent))
	}
	if strings.TrimSpace(opts.ProxyURL) != "" {
		c.SetProxyURL(strings.TrimSpace(opts.ProxyURL))
	}
	if opts.SkipSSLVerify {
		c.SetTLSClientConfig(&tls.Config{InsecureSkipVerify: true})
	}
	return c
}

// ValidatePublicURL enforces scheme (http/https) and blocks localhost/private/link-local targets.
func ValidatePublicURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: parse error", ErrBlockedURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrBlockedURL, u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return nil, fmt.Errorf("%w: forbidden host %q", ErrBlockedURL, host)
	}
	if ip := net.ParseIP(host); ip != nil && isRestrictedIP(ip) {
		return nil, fmt.Errorf("%w: forbidden IP %s", ErrBlockedURL, ip.String())
	}
	return u, nil
}

// nonPublicIPPrefixes are IANA special-purpose ranges that Go's
// IsPrivate/IsGlobalUnicast do not fully cover (ported from
// basketikun/chatgpt2api a01bb3e).
var nonPublicIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:20::/28"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("::ffff:0:0:0/96"),
}

func isRestrictedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() {
		return true
	}
	for _, prefix := range nonPublicIPPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// SafeHTTPClient returns an *http.Client that enforces SSRF IP validation on the
// actual dialed connection address, limits redirects, and supports optional proxy.
func SafeHTTPClient(timeout time.Duration, proxyURL string, skipSSLVerify bool, maxRedirects int) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if maxRedirects <= 0 {
		maxRedirects = 5
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: skipSSLVerify},
	}
	// With a proxy, the proxy resolves and dials the target; the SSRF dial
	// guard would only see (and reject) the proxy's own address, so it only
	// applies to direct connections. Target URL validation still runs.
	if strings.TrimSpace(proxyURL) == "" {
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ipAddr := range ips {
				if isRestrictedIP(ipAddr.IP) {
					return nil, fmt.Errorf("%w: resolved to restricted IP %s", ErrBlockedURL, ipAddr.IP.String())
				}
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("%w: no DNS records for %s", ErrBlockedURL, host)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		}
	}
	if strings.TrimSpace(proxyURL) != "" {
		if pu, err := url.Parse(strings.TrimSpace(proxyURL)); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			if _, err := ValidatePublicURL(r.URL.String()); err != nil {
				return err
			}
			return nil
		},
	}
}

// FetchBounded downloads a public HTTP(S) resource with SSRF validation and byte limit.
func FetchBounded(ctx context.Context, rawURL string, maxBytes int64, timeout time.Duration, proxyURL string, skipSSLVerify bool) ([]byte, string, error) {
	if _, err := ValidatePublicURL(rawURL); err != nil {
		return nil, "", err
	}
	client := SafeHTTPClient(timeout, proxyURL, skipSSLVerify, 5)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	limited := io.LimitReader(resp.Body, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxBytes {
		return nil, "", fmt.Errorf("response exceeds limit of %d bytes", maxBytes)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// FetchBrowserImage downloads an image the way a browser would: full browser
// request headers (UA, Accept, Sec-Fetch-*, Referer) over the SSRF-validated
// client, so CDNs that gate on browser-like requests still serve the file.
func FetchBrowserImage(ctx context.Context, rawURL, referer string, maxBytes int64, timeout time.Duration, proxyURL string) ([]byte, string, error) {
	if _, err := ValidatePublicURL(rawURL); err != nil {
		return nil, "", err
	}
	client := SafeHTTPClient(timeout, proxyURL, false, 5)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Sec-Fetch-Dest", "image")
	req.Header.Set("Sec-Fetch-Mode", "no-cors")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("sec-ch-ua", `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`)
	req.Header.Set("sec-ch-ua-mobile", "?0")
	req.Header.Set("sec-ch-ua-platform", `"macOS"`)
	if strings.TrimSpace(referer) != "" {
		req.Header.Set("Referer", referer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxBytes {
		return nil, "", fmt.Errorf("response exceeds limit of %d bytes", maxBytes)
	}
	return data, resp.Header.Get("Content-Type"), nil
}
