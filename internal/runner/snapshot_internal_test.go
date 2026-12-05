//go:build !windows

package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The signed upload URL's token is in its query: no error on the upload path
// repeats it, since snapshotBuild logs them.
func TestPutSnapshotErrorsCarryNoToken(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, u := range []string{
		closed.URL + "/upload/sign/a.png?token=secret-sig#secret-frag", // Do fails
		"http://x/upload/sign/a.png?token=secret-sig\n",                // the request cannot be built
	} {
		err := putSnapshot(context.Background(), u, []byte("png"))
		if err == nil {
			t.Fatalf("%q: no error", u)
		}
		if strings.Contains(err.Error(), "secret-") {
			t.Errorf("the error carries the token: %v", err)
		}
		if !strings.Contains(err.Error(), "/upload/sign/a.png") {
			t.Errorf("the error lost the URL's path: %v", err)
		}
	}
}

func TestSnapshotArgsHoldThePageToItsOrigin(t *testing.T) {
	for _, tc := range []struct{ page, host, hostPort string }{
		{"http://127.0.0.1:5173/", "127.0.0.1", "127.0.0.1:5173"},
		{"http://[::1]:5173/", "::1", "[::1]:5173"},
		{"http://localhost/", "localhost", "localhost:80"},
	} {
		args, err := snapshotArgs("chrome", tc.page, "/out.png", "/profile")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE " + tc.host,
			"--proxy-server=http://blocked.invalid:1",
			"--proxy-bypass-list=<-loopback>;" + tc.hostPort,
			"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
			"--dump-dom",
		} {
			if !slices.Contains(args, want) {
				t.Errorf("%s: argv lacks %q: %q", tc.page, want, args)
			}
		}
		if args[len(args)-1] != tc.page {
			t.Errorf("the page is not the last argument: %q", args)
		}
	}
	for _, page := range []string{"http://a,b/", "http://*/", "http://example.com/"} {
		if _, err := snapshotArgs("chrome", page, "/out.png", "/profile"); err == nil {
			t.Errorf("%s: a host other than loopback was taken", page)
		}
	}
}

// Chrome's DOM after the shot says whether it is still the Preview's page.
func TestPreviewLeft(t *testing.T) {
	cases := []struct {
		dom  string
		left bool
	}{
		{"<html><head></head><body><h1>preview</h1></body></html>", false},
		{"<html><head></head><body><div id=\"root\"></div></body></html>", false},
		{"<html><head></head><body><script>x='<body></body>'</script></body></html>", false},
		{"", true},
		{"<html><head></head><body></body></html>\n", true},
		{"<html><head></head><body class=\"x\">\n </body></html>", true},
		{`<html dir="ltr"><body class="neterror"><div id="main-frame-error">ERR_PROXY_CONNECTION_FAILED</div></body></html>`, true},
	}
	for _, c := range cases {
		if got := previewLeft(c.dom); got != c.left {
			t.Errorf("previewLeft(%q) = %v, want %v", c.dom, got, c.left)
		}
	}
}

// A Preview that redirects to another origin is no Preview: Rein does not
// follow it, and so takes no snapshot of it.
func TestGetContentTypeRefusesRedirectsOffThePreview(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
	}))
	defer other.Close()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL+"/", http.StatusFound)
		case "/here":
			http.Redirect(w, r, "/", http.StatusFound)
		default:
			w.Header().Set("Content-Type", "text/html")
		}
	}))
	defer page.Close()
	if _, err := getContentType(page.URL + "/away"); err == nil {
		t.Error("a redirect to another origin was followed")
	}
	if ct, err := getContentType(page.URL + "/here"); err != nil || ct != "text/html" {
		t.Errorf("a redirect within the Preview = %q, %v", ct, err)
	}
}
