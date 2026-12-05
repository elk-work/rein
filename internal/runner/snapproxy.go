package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"syscall"
	"time"
)

// A snapshot's Chrome sends everything but the Preview itself through
// publicProxy, which Rein runs on loopback for the length of one shot: the
// page may load from the internet, as it does in the builder's own browser,
// but never from this Mac's other services or the network it sits on.

// notPublic are the ranges netip has no test for that a snapshot may not
// reach: CGNAT, "this network" (which reaches this host on some systems),
// IETF protocol assignments, benchmarking, reserved, and site-local.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("fec0::/10"),
}

// nat64 are the prefixes whose last four bytes are an IPv4 address a NAT64
// gateway reaches on the page's behalf.
var nat64 = []netip.Prefix{netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48")}

// publicAddr reports whether a snapshot may reach addr by its range: not
// loopback, private (RFC 1918, fc00::/7), link-local, CGNAT, unspecified,
// multicast or reserved, nor NAT64 to any of those.
func publicAddr(addr netip.AddrPort) bool {
	ip := addr.Addr().Unmap()
	for _, p := range nat64 {
		if p.Contains(ip) {
			b := ip.As16()
			ip = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		}
	}
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// onThisNetwork reports whether ip is this Mac's own or on one of its links:
// a public address of its own, or a peer's on a public IPv6 LAN, reaches the
// services bound to every address.
func onThisNetwork(ip netip.Addr) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true
	}
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if ok && n.Contains(ip.Unmap().AsSlice()) {
			return true
		}
	}
	return false
}

// snapshotAddr is what a snapshot's proxy may dial.
func snapshotAddr(addr netip.AddrPort) bool {
	return publicAddr(addr) && !onThisNetwork(addr.Addr())
}

// errNotPublic is a destination publicProxy refuses.
var errNotPublic = errors.New("not a public address")

// publicDialer dials only addresses allowed says are public. The check runs
// on the address actually dialled, after DNS, so a name that resolves (or
// rebinds) to a local address is refused too.
func publicDialer(allowed func(netip.AddrPort) bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !allowed(ap) {
			return fmt.Errorf("%s: %w", address, errNotPublic)
		}
		return nil
	}}
	return d.DialContext
}

// publicProxy is a forward proxy, CONNECT and plain HTTP, that reaches only
// what dial reaches.
func publicProxy(dial func(ctx context.Context, network, addr string) (net.Conn, error)) http.Handler {
	plain := &httputil.ReverseProxy{
		Rewrite: func(*httputil.ProxyRequest) {}, // the request already names its destination
		// No keep-alive: an idle upstream would outlive the shot.
		Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true},
		// An empty 502, unlogged: Chrome shows its own error page for it,
		// which the snapshot's page check refuses.
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			if !r.URL.IsAbs() {
				http.Error(w, "a proxy request names its destination", http.StatusBadRequest)
				return
			}
			plain.ServeHTTP(w, r)
			return
		}
		up, err := dial(r.Context(), "tcp", r.Host)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer up.Close()
		client, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		// The shot's end closes a tunnel still open.
		stop := context.AfterFunc(r.Context(), func() { client.Close(); up.Close() })
		defer stop()
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			return
		}
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(up, brw.Reader); done <- struct{}{} }()
		go func() { _, _ = io.Copy(client, up); done <- struct{}{} }()
		<-done
	})
}

// startPublicProxy serves publicProxy on loopback until ctx ends, and returns
// its address.
func startPublicProxy(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	srv := &http.Server{Handler: publicProxy(dial), BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	context.AfterFunc(ctx, func() { _ = srv.Close() })
	return ln.Addr().String(), nil
}
