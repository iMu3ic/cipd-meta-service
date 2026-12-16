// Package upstream lets the mirror worker reach the real Google hosts even
// when the machine it runs on has those names redirected to cipd-meta-service
// (hosts file, private DNS). It provides a resolver that ignores /etc/hosts
// and a small CONNECT proxy that uses it.
package upstream

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// Resolver resolves a host name without consulting the system resolver.
type Resolver interface {
	LookupIP(ctx context.Context, host string) ([]net.IP, error)
}

// ErrNoSuchHost is returned when the DNS server says the name does not exist.
var ErrNoSuchHost = errors.New("no such host")

// DNSResolver sends DNS queries straight to the configured servers. Go's own
// resolver cannot be used for this: even with a custom Dial it reads
// /etc/hosts first, which is exactly what must be bypassed.
type DNSResolver struct {
	// Servers are "host:port" addresses, tried in order.
	Servers []string
	// Timeout is the limit for one attempt against one server; 3s if zero.
	Timeout time.Duration
}

const (
	typeA    = 1
	typeAAAA = 28
)

// LookupIP implements Resolver. Both A and AAAA are asked for; the call fails
// only if neither gives an address.
func (r *DNSResolver) LookupIP(ctx context.Context, host string) ([]net.IP, error) {
	host = strings.TrimSuffix(host, ".")
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	if len(r.Servers) == 0 {
		return nil, errors.New("upstream DNS: no servers configured")
	}
	var ips []net.IP
	var firstErr error
	for _, qtype := range []uint16{typeA, typeAAAA} {
		got, err := r.lookupType(ctx, host, qtype)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		ips = append(ips, got...)
	}
	if len(ips) == 0 {
		if firstErr == nil {
			firstErr = ErrNoSuchHost
		}
		return nil, fmt.Errorf("lookup %s: %w", host, firstErr)
	}
	return ips, nil
}

func (r *DNSResolver) lookupType(ctx context.Context, host string, qtype uint16) ([]net.IP, error) {
	var lastErr error
	for _, server := range r.Servers {
		ips, err := r.query(ctx, server, host, qtype)
		if err == nil {
			return ips, nil
		}
		if errors.Is(err, ErrNoSuchHost) {
			return nil, err
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

func (r *DNSResolver) query(ctx context.Context, server, host string, qtype uint16) ([]net.IP, error) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	msg, id, err := buildQuery(host, qtype)
	if err != nil {
		return nil, err
	}
	resp, err := exchange(ctx, "udp", server, msg)
	if err != nil {
		return nil, fmt.Errorf("dns %s: %w", server, err)
	}
	ips, truncated, err := parseResponse(resp, id, qtype)
	if truncated {
		if resp, err = exchange(ctx, "tcp", server, msg); err != nil {
			return nil, fmt.Errorf("dns %s (tcp): %w", server, err)
		}
		ips, _, err = parseResponse(resp, id, qtype)
	}
	if err != nil {
		return nil, fmt.Errorf("dns %s: %w", server, err)
	}
	return ips, nil
}

func exchange(ctx context.Context, network, server string, msg []byte) ([]byte, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if network == "tcp" {
		framed := make([]byte, 2+len(msg))
		binary.BigEndian.PutUint16(framed, uint16(len(msg)))
		copy(framed[2:], msg)
		if _, err := conn.Write(framed); err != nil {
			return nil, err
		}
		var l [2]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return nil, err
		}
		buf := make([]byte, binary.BigEndian.Uint16(l[:]))
		_, err := io.ReadFull(conn, buf)
		return buf, err
	}
	if _, err := conn.Write(msg); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	return buf[:n], err
}

func buildQuery(host string, qtype uint16) (msg []byte, id uint16, err error) {
	if len(host) == 0 || len(host) > 253 {
		return nil, 0, fmt.Errorf("invalid host name %q", host)
	}
	var idb [2]byte
	if _, err := rand.Read(idb[:]); err != nil {
		return nil, 0, err
	}
	id = binary.BigEndian.Uint16(idb[:])
	msg = make([]byte, 12, 12+len(host)+6)
	binary.BigEndian.PutUint16(msg[0:], id)
	binary.BigEndian.PutUint16(msg[2:], 0x0100) // recursion desired
	binary.BigEndian.PutUint16(msg[4:], 1)      // one question
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return nil, 0, fmt.Errorf("invalid host name %q", host)
		}
		msg = append(msg, byte(len(label)))
		msg = append(msg, label...)
	}
	msg = append(msg, 0)
	msg = binary.BigEndian.AppendUint16(msg, qtype)
	msg = binary.BigEndian.AppendUint16(msg, 1) // class IN
	return msg, id, nil
}

// parseResponse returns the addresses of type qtype in the answer section.
// truncated reports the TC flag, which means the answer must be asked for
// again over TCP.
func parseResponse(msg []byte, id, qtype uint16) (ips []net.IP, truncated bool, err error) {
	if len(msg) < 12 {
		return nil, false, errors.New("short DNS response")
	}
	if binary.BigEndian.Uint16(msg[0:]) != id {
		return nil, false, errors.New("DNS response ID mismatch")
	}
	flags := binary.BigEndian.Uint16(msg[2:])
	if flags&0x8000 == 0 {
		return nil, false, errors.New("DNS reply is not a response")
	}
	if flags&0x0200 != 0 {
		return nil, true, nil
	}
	switch rcode := flags & 0xF; rcode {
	case 0:
	case 3:
		return nil, false, ErrNoSuchHost
	default:
		return nil, false, fmt.Errorf("DNS error, rcode %d", rcode)
	}
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	an := int(binary.BigEndian.Uint16(msg[6:]))
	off := 12
	for i := 0; i < qd; i++ {
		if off, err = skipName(msg, off); err != nil {
			return nil, false, err
		}
		off += 4
	}
	for i := 0; i < an; i++ {
		if off, err = skipName(msg, off); err != nil {
			return nil, false, err
		}
		if off+10 > len(msg) {
			return nil, false, errors.New("truncated DNS record")
		}
		typ := binary.BigEndian.Uint16(msg[off:])
		class := binary.BigEndian.Uint16(msg[off+2:])
		rdlen := int(binary.BigEndian.Uint16(msg[off+8:]))
		off += 10
		if off+rdlen > len(msg) {
			return nil, false, errors.New("truncated DNS record data")
		}
		rdata := msg[off : off+rdlen]
		off += rdlen
		if class != 1 || typ != qtype {
			continue // for example the CNAME records of an alias chain
		}
		if (typ == typeA && rdlen == 4) || (typ == typeAAAA && rdlen == 16) {
			ips = append(ips, net.IP(append([]byte(nil), rdata...)))
		}
	}
	return ips, false, nil
}

func skipName(msg []byte, off int) (int, error) {
	for {
		if off >= len(msg) {
			return 0, errors.New("truncated DNS name")
		}
		b := msg[off]
		switch {
		case b == 0:
			return off + 1, nil
		case b&0xC0 == 0xC0:
			return off + 2, nil
		case b&0xC0 != 0:
			return 0, errors.New("bad DNS label")
		default:
			off += 1 + int(b)
		}
	}
}
