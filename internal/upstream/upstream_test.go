package upstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// dnsAnswer builds a response to query: an alias (compressed name pointer)
// followed by one address record of the asked type.
func dnsAnswer(query []byte, rcode uint16, truncated bool, ip net.IP) []byte {
	qEnd := 12
	for query[qEnd] != 0 {
		qEnd += 1 + int(query[qEnd])
	}
	qEnd += 5 // root label + type + class
	resp := append([]byte(nil), query[:qEnd]...)
	flags := uint16(0x8180) | rcode
	if truncated {
		flags |= 0x0200
	}
	binary.BigEndian.PutUint16(resp[2:], flags)
	if rcode != 0 || truncated || ip == nil {
		return resp
	}
	qtype := binary.BigEndian.Uint16(query[qEnd-4:])
	binary.BigEndian.PutUint16(resp[6:], 2)
	// CNAME record with a compression pointer to the question name.
	resp = append(resp, 0xC0, 12, 0, 5, 0, 1, 0, 0, 0, 60, 0, 2, 0xC0, 12)
	rdata := ip.To4()
	if qtype == typeAAAA {
		rdata = ip.To16()
	}
	resp = append(resp, 0xC0, 12)
	resp = binary.BigEndian.AppendUint16(resp, qtype)
	resp = append(resp, 0, 1, 0, 0, 0, 60)
	resp = binary.BigEndian.AppendUint16(resp, uint16(len(rdata)))
	return append(resp, rdata...)
}

func fakeDNS(t *testing.T, handler func(query []byte, tcp bool) []byte) string {
	t.Helper()
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := tcpLn.Addr().String()
	udp, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tcpLn.Close(); udp.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			if resp := handler(append([]byte(nil), buf[:n]...), false); resp != nil {
				_, _ = udp.WriteTo(resp, from)
			}
		}
	}()
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var l [2]byte
				if _, err := io.ReadFull(c, l[:]); err != nil {
					return
				}
				q := make([]byte, binary.BigEndian.Uint16(l[:]))
				if _, err := io.ReadFull(c, q); err != nil {
					return
				}
				resp := handler(q, true)
				_ = binary.Write(c, binary.BigEndian, uint16(len(resp)))
				_, _ = c.Write(resp)
			}()
		}
	}()
	return addr
}

func TestDNSResolverIgnoresHostsAndFollowsAliases(t *testing.T) {
	addr := fakeDNS(t, func(q []byte, _ bool) []byte {
		return dnsAnswer(q, 0, false, net.ParseIP("198.51.100.7"))
	})
	r := &DNSResolver{Servers: []string{addr}}
	// "localhost" is in every hosts file; the answer must come from DNS only.
	ips, err := r.LookupIP(context.Background(), "localhost")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ip := range ips {
		got = append(got, ip.String())
	}
	if len(got) != 2 || got[0] != "198.51.100.7" {
		t.Fatalf("ips = %v, want the A and AAAA answers of the fake server", got)
	}
}

func TestDNSResolverRetriesTruncatedOverTCP(t *testing.T) {
	addr := fakeDNS(t, func(q []byte, tcp bool) []byte {
		return dnsAnswer(q, 0, !tcp, net.ParseIP("198.51.100.8"))
	})
	r := &DNSResolver{Servers: []string{addr}}
	ips, err := r.LookupIP(context.Background(), "storage.googleapis.com")
	if err != nil || len(ips) == 0 || ips[0].String() != "198.51.100.8" {
		t.Fatalf("ips = %v, err = %v", ips, err)
	}
}

func TestDNSResolverNXDomainAndFailover(t *testing.T) {
	nx := fakeDNS(t, func(q []byte, _ bool) []byte { return dnsAnswer(q, 3, false, nil) })
	_, err := (&DNSResolver{Servers: []string{nx}}).LookupIP(context.Background(), "nope.example")
	if !errors.Is(err, ErrNoSuchHost) {
		t.Fatalf("err = %v, want ErrNoSuchHost", err)
	}
	broken := fakeDNS(t, func([]byte, bool) []byte { return nil }) // never answers
	ok := fakeDNS(t, func(q []byte, _ bool) []byte { return dnsAnswer(q, 0, false, net.ParseIP("198.51.100.9")) })
	r := &DNSResolver{Servers: []string{broken, ok}, Timeout: 200 * time.Millisecond}
	ips, err := r.LookupIP(context.Background(), "www.googleapis.com")
	if err != nil || len(ips) == 0 {
		t.Fatalf("ips = %v, err = %v; want failover to the second server", ips, err)
	}
}

type fakeResolver map[string][]net.IP

func (f fakeResolver) LookupIP(_ context.Context, host string) ([]net.IP, error) {
	if ips, ok := f[host]; ok {
		return ips, nil
	}
	return nil, ErrNoSuchHost
}

// startProxy returns a client that talks through a proxy whose "internet" is
// the given TLS server, plus the proxy itself.
func startProxy(t *testing.T, res Resolver, target *httptest.Server) (*Proxy, *http.Client) {
	t.Helper()
	p := &Proxy{
		Allowed:  []string{"example.com"},
		Resolver: res,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, target.Listener.Addr().String())
		},
	}
	u, err := p.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	c, err := p.Client(u)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(target.Certificate())
	c.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool}
	return p, c
}

func newTarget(t *testing.T) *httptest.Server {
	t.Helper()
	// httptest's certificate is valid for example.com.
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "real upstream")
	}))
	t.Cleanup(s.Close)
	return s
}

func TestProxyTunnelsToAllowedHostWithEndToEndTLS(t *testing.T) {
	target := newTarget(t)
	_, c := startProxy(t, fakeResolver{"example.com": {net.ParseIP("203.0.113.10")}}, target)
	resp, err := c.Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "real upstream" {
		t.Fatalf("body = %q", body)
	}
}

func TestProxyRefusesLoopbackAnswer(t *testing.T) {
	target := newTarget(t)
	// The DNS answer points back at this machine: the recursion case.
	_, c := startProxy(t, fakeResolver{"example.com": {net.ParseIP("127.0.0.1")}}, target)
	_, err := c.Get("https://example.com/")
	if err == nil || !strings.Contains(err.Error(), "Bad Gateway") {
		t.Fatalf("err = %v, want the proxy to answer 502", err)
	}
}

func TestProxyPrivateAddressesNeedOptIn(t *testing.T) {
	target := newTarget(t)
	res := fakeResolver{"example.com": {net.ParseIP("10.1.2.3")}}
	p, c := startProxy(t, res, target)
	if _, err := c.Get("https://example.com/"); err == nil {
		t.Fatal("private address was tunneled without AllowPrivate")
	}
	p.AllowPrivate = true
	resp, err := c.Get("https://example.com/")
	if err != nil {
		t.Fatalf("with AllowPrivate: %v", err)
	}
	resp.Body.Close()
}

func TestProxyRefusesOtherHostsAndPorts(t *testing.T) {
	target := newTarget(t)
	res := fakeResolver{"example.com": {net.ParseIP("203.0.113.10")}, "evil.test": {net.ParseIP("203.0.113.11")}}
	p, _ := startProxy(t, res, target)
	for _, tc := range []struct{ target, want string }{
		{"evil.test:443", "403"},
		{"example.com:8443", "403"},
		{"nonsense", "400"},
	} {
		conn, err := net.Dial("tcp", p.ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, "CONNECT "+tc.target+" HTTP/1.1\r\nHost: "+tc.target+"\r\n\r\n")
		buf := make([]byte, 64)
		n, _ := conn.Read(buf)
		conn.Close()
		if !strings.Contains(string(buf[:n]), tc.want) {
			t.Errorf("CONNECT %s: got %q, want status %s", tc.target, buf[:n], tc.want)
		}
	}
}

func TestClientBypassesProxyForOtherHosts(t *testing.T) {
	p := &Proxy{Allowed: []string{"Example.COM."}, Resolver: fakeResolver{}}
	if _, err := p.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if !p.Handles("example.com") || p.Handles("internal.corp") {
		t.Fatal("Handles does not match the allowlist")
	}
}

func TestEnvClearsNoProxy(t *testing.T) {
	env := strings.Join(Env("http://127.0.0.1:1"), " ")
	for _, want := range []string{"HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=", "no_proxy="} {
		if !strings.Contains(env, want) {
			t.Errorf("env %q lacks %q", env, want)
		}
	}
}
