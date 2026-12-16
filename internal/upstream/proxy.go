package upstream

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultHosts are the names that depot_tools talks to and that
// cipd-meta-service stands in for on the build network.
var DefaultHosts = []string{
	"chrome-infra-packages.appspot.com",
	"storage.googleapis.com",
	"www.googleapis.com",
	"commondatastorage.googleapis.com",
}

// Proxy is an HTTPS CONNECT proxy for the mirror worker's own upstream
// traffic (the cipd client and the GCS source). It tunnels only to Allowed
// hosts on port 443, resolves them with Resolver instead of the system
// resolver, and refuses addresses that would lead back into the local
// machine or network. TLS is end to end: the tunnel is opaque, so the client
// still verifies Google's real certificate.
type Proxy struct {
	// Allowed are the host names that may be tunneled to.
	Allowed []string
	// Resolver finds the addresses; it must not use /etc/hosts.
	Resolver Resolver
	// AllowPrivate permits RFC 1918 / unique-local addresses. Loopback,
	// link-local, multicast and unspecified addresses are always refused.
	AllowPrivate bool
	// DialTimeout limits connecting to one address; 10s if zero.
	DialTimeout time.Duration
	// DialContext replaces the TCP dial, for tests.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)

	mu       sync.Mutex
	ln       net.Listener
	srv      *http.Server
	conns    map[net.Conn]struct{}
	allowSet map[string]bool
}

// Start listens on addr (for example "127.0.0.1:0") and returns the proxy URL.
func (p *Proxy) Start(addr string) (string, error) {
	if p.Resolver == nil {
		return "", fmt.Errorf("upstream proxy: no resolver")
	}
	p.allowSet = make(map[string]bool, len(p.Allowed))
	for _, h := range p.Allowed {
		p.allowSet[normalizeHost(h)] = true
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	p.ln = ln
	p.conns = make(map[net.Conn]struct{})
	p.srv = &http.Server{Handler: http.HandlerFunc(p.handle), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = p.srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), nil
}

// Close stops the proxy and closes open tunnels.
func (p *Proxy) Close() error {
	if p.srv == nil {
		return nil
	}
	err := p.srv.Close()
	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	return err
}

// Handles reports whether requests to host go through the proxy.
func (p *Proxy) Handles(host string) bool { return p.allowSet[normalizeHost(host)] }

// Client returns an HTTP client that sends requests for allowed hosts
// through the proxy at proxyURL and everything else directly.
func (p *Proxy) Client(proxyURL string) (*http.Client, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		if p.Handles(r.URL.Hostname()) {
			return u, nil
		}
		return nil, nil
	}
	return &http.Client{Transport: tr}, nil
}

// Env returns the environment entries that make a Go program such as the cipd
// client use the proxy at proxyURL. NO_PROXY is cleared so that an inherited
// one cannot send the Google names around the proxy.
func Env(proxyURL string) []string {
	return []string{
		"HTTPS_PROXY=" + proxyURL, "https_proxy=" + proxyURL,
		"NO_PROXY=", "no_proxy=",
	}
}

func normalizeHost(h string) string {
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

func (p *Proxy) deny(w http.ResponseWriter, code int, host, reason string) {
	slog.Warn("upstream_proxy_denied", "host", host, "reason", reason)
	http.Error(w, "upstream proxy: "+reason, code)
}

func (p *Proxy) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		p.deny(w, http.StatusMethodNotAllowed, r.Host, "only CONNECT is supported")
		return
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		p.deny(w, http.StatusBadRequest, r.Host, "bad CONNECT target")
		return
	}
	host = normalizeHost(host)
	if port != "443" {
		p.deny(w, http.StatusForbidden, host, "only port 443 is allowed")
		return
	}
	if !p.allowSet[host] {
		p.deny(w, http.StatusForbidden, host, "host is not in the allowlist")
		return
	}
	upstream, ip, err := p.dial(r.Context(), host)
	if err != nil {
		p.deny(w, http.StatusBadGateway, host, err.Error())
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		p.deny(w, http.StatusInternalServerError, host, "cannot hijack connection")
		return
	}
	client, brw, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	p.track(client, upstream, true)
	defer p.track(client, upstream, false)
	defer client.Close()
	defer upstream.Close()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	slog.Info("upstream_proxy_connect", "host", host, "ip", ip.String())
	if n := brw.Reader.Buffered(); n > 0 {
		buf := make([]byte, n)
		_, _ = io.ReadFull(brw, buf)
		_, _ = upstream.Write(buf)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go pipe(&wg, upstream, client)
	go pipe(&wg, client, upstream)
	wg.Wait()
}

func (p *Proxy) track(a, b net.Conn, add bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range []net.Conn{a, b} {
		if add {
			p.conns[c] = struct{}{}
		} else {
			delete(p.conns, c)
		}
	}
}

func pipe(wg *sync.WaitGroup, dst, src net.Conn) {
	defer wg.Done()
	_, _ = io.Copy(dst, src)
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	} else {
		_ = dst.Close()
	}
}

// dial resolves host and connects to the first usable address.
func (p *Proxy) dial(ctx context.Context, host string) (net.Conn, net.IP, error) {
	ips, err := p.Resolver.LookupIP(ctx, host)
	if err != nil {
		return nil, nil, err
	}
	var usable []net.IP
	var blocked []string
	for _, ip := range ips {
		if p.blockedIP(ip) {
			blocked = append(blocked, ip.String())
			continue
		}
		usable = append(usable, ip)
	}
	if len(usable) == 0 {
		return nil, nil, fmt.Errorf("%s resolves only to blocked addresses (%s); upstream DNS may be redirecting the Google names to this service",
			host, strings.Join(blocked, ", "))
	}
	timeout := p.DialTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dial := p.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second}).DialContext
	}
	var lastErr error
	for _, ip := range usable {
		dctx, cancel := context.WithTimeout(ctx, timeout)
		c, err := dial(dctx, "tcp", net.JoinHostPort(ip.String(), "443"))
		cancel()
		if err == nil {
			return c, ip, nil
		}
		lastErr = err
	}
	return nil, nil, fmt.Errorf("connect to %s: %w", host, lastErr)
}

func (p *Proxy) blockedIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	return !p.AllowPrivate && ip.IsPrivate()
}
