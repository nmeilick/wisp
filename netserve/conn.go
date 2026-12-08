package netserve

import (
	"log/slog"
	"net"
	"net/netip"
	"sync"
)

// clientKey is the unit that connection limits and the authentication backoff count against: an IPv4 address, or
// the /64 network of an IPv6 address, since one IPv6 client usually controls a whole /64.
func clientKey(a netip.Addr) netip.Addr {
	a = a.Unmap()
	if a.Is6() {
		if p, err := a.Prefix(64); err == nil {
			return p.Addr()
		}
	}
	return a
}

// addrOf returns the IP address of a network address, unmapped from IPv4-in-IPv6, or the zero Addr.
func addrOf(a net.Addr) netip.Addr {
	if ta, ok := a.(*net.TCPAddr); ok {
		ip, _ := netip.AddrFromSlice(ta.IP)
		return ip.Unmap()
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

// remoteAddr parses http.Request.RemoteAddr.
func remoteAddr(s string) netip.Addr {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		a, _ := netip.ParseAddr(s)
		return a.Unmap()
	}
	return ap.Addr().Unmap()
}

// allowed reports whether an address is inside the allow list; an empty list allows every address.
func allowed(list []netip.Prefix, a netip.Addr) bool {
	if len(list) == 0 {
		return true
	}
	a = a.Unmap()
	for _, p := range list {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// limitListener drops connections from addresses outside the allow list and connections beyond the overall and
// per-client limits, right after accepting them and before any TLS work.
type limitListener struct {
	net.Listener
	allow []netip.Prefix
	max   int
	perIP int
	log   *slog.Logger

	mu    sync.Mutex
	total int
	by    map[netip.Addr]int
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip := addrOf(c.RemoteAddr())
		if !ip.IsValid() || !allowed(l.allow, ip) {
			l.log.Debug("refused a connection from outside the allow list", "addr", c.RemoteAddr().String())
			_ = c.Close()
			continue
		}
		key := clientKey(ip)
		if !l.take(key) {
			l.log.Warn("refused a connection over the connection limit", "addr", c.RemoteAddr().String())
			_ = c.Close()
			continue
		}
		return &limitConn{Conn: c, release: sync.OnceFunc(func() { l.give(key) })}, nil
	}
}

func (l *limitListener) take(key netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= l.max || l.by[key] >= l.perIP {
		return false
	}
	if l.by == nil {
		l.by = map[netip.Addr]int{}
	}
	l.total++
	l.by[key]++
	return true
}

func (l *limitListener) give(key netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	if l.by[key]--; l.by[key] <= 0 {
		delete(l.by, key)
	}
}

// limitConn gives its slot back when it closes.
type limitConn struct {
	net.Conn
	release func()
}

func (c *limitConn) Close() error {
	c.release()
	return c.Conn.Close()
}
