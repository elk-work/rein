package runner

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestPublicAddr(t *testing.T) {
	for addr, public := range map[string]bool{
		"93.184.215.14:80":       true,
		"[2606:2800:21f::1]:443": true,
		"127.0.0.1:5173":         false,
		"[::1]:80":               false,
		"10.1.2.3:80":            false,
		"172.16.0.1:80":          false,
		"192.168.1.1:80":         false,
		"[fd00::1]:80":           false,
		"169.254.169.254:80":     false,
		"[fe80::1]:80":           false,
		"100.64.0.1:80":          false,
		"0.0.0.0:80":             false,
		"0.1.2.3:80":             false,
		"[::]:80":                false,
		"224.0.0.1:80":           false,
		"[ff02::1]:80":           false,
		"[::ffff:10.0.0.1]:80":   false,
		"[::ffff:127.0.0.1]:80":  false,
		"198.18.0.1:80":          false,
		"240.0.0.1:80":           false,
		"[64:ff9b::a00:1]:80":    false, // NAT64 to 10.0.0.1
		"[64:ff9b::7f00:1]:80":   false, // NAT64 to 127.0.0.1
		"[64:ff9b::808:808]:80":  true,  // NAT64 to 8.8.8.8
	} {
		if got := publicAddr(netip.MustParseAddrPort(addr)); got != public {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, public)
		}
	}
}

// The snapshot proxy forwards to public destinations, by CONNECT and plain
// HTTP, and refuses this Mac and its network: by address, and by a name that
// resolves to one. The test servers are on loopback, so the one standing in
// for the internet is counted public.
func TestPublicProxy(t *testing.T) {
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "public page")
	}))
	defer public.Close()
	publicTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "public tls page")
	}))
	defer publicTLS.Close()
	var localHits atomic.Int32
	secret := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHits.Add(1)
		_, _ = io.WriteString(w, "secret")
	})
	local := httptest.NewServer(secret)
	defer local.Close()
	// A local service on TLS, which the client trusts: only the proxy's
	// refusal keeps a CONNECT to it from answering.
	localTLS := httptest.NewUnstartedServer(secret)
	localTLS.TLS = publicTLS.TLS
	localTLS.StartTLS()
	defer localTLS.Close()

	stand := map[netip.AddrPort]bool{}
	for _, s := range []*httptest.Server{public, publicTLS} {
		stand[netip.MustParseAddrPort(s.Listener.Addr().String())] = true
	}
	proxy := httptest.NewServer(publicProxy(publicDialer(func(ap netip.AddrPort) bool {
		return stand[ap] || publicAddr(ap)
	})))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	tr := publicTLS.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(proxyURL)
	client := &http.Client{Transport: tr}

	get := func(u string) (string, error) {
		resp, err := client.Get(u)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return "", &url.Error{Op: "Get", URL: u, Err: io.ErrUnexpectedEOF}
		}
		return string(b), nil
	}
	if body, err := get(public.URL); err != nil || body != "public page" {
		t.Errorf("plain HTTP to a public destination = %q, %v", body, err)
	}
	if body, err := get(publicTLS.URL); err != nil || body != "public tls page" {
		t.Errorf("CONNECT to a public destination = %q, %v", body, err)
	}
	_, localPort, _ := net.SplitHostPort(local.Listener.Addr().String())
	_, localTLSPort, _ := net.SplitHostPort(localTLS.Listener.Addr().String())
	for _, u := range []string{
		local.URL, // 127.0.0.1, another port
		"http://localhost:" + localPort,
		localTLS.URL,
		"https://localhost:" + localTLSPort,
		"http://10.1.2.3/",
		"https://10.1.2.3/",
		"http://169.254.169.254/latest/meta-data/",
	} {
		if body, err := get(u); err == nil {
			t.Errorf("%s was forwarded: %q", u, body)
		}
	}
	if n := localHits.Load(); n != 0 {
		t.Errorf("the local service was reached %d times", n)
	}
	// A refusal is an empty 502, which Chrome shows as its own error page and
	// the page check refuses; a body would be shot as if it were the page.
	resp, err := client.Get(local.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || len(body) != 0 {
		t.Errorf("a refusal = %d %q, want an empty 502", resp.StatusCode, body)
	}
}

func TestStartPublicProxyStopsWithItsShot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	addr, err := startPublicProxy(ctx, publicDialer(publicAddr))
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	cancel()
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			break
		}
		c.Close()
		if i > 1000 {
			t.Fatal("the proxy outlived its shot")
		}
	}
}

// The Mac's own addresses, public ones included, and its links are refused:
// they reach every service bound to all addresses.
func TestSnapshotAddrRefusesThisMac(t *testing.T) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	tried := 0
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.IsLoopback() {
			continue
		}
		ip, _ := netip.AddrFromSlice(n.IP)
		if !onThisNetwork(ip) || snapshotAddr(netip.AddrPortFrom(ip, 80)) {
			t.Errorf("this Mac's %s may be dialled", ip)
		}
		tried++
	}
	if tried == 0 {
		t.Skip("no address but loopback")
	}
}
