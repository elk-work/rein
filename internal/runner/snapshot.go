package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/elk-work/rein/internal/browser"
	"github.com/elk-work/rein/internal/capture"
	"github.com/elk-work/rein/internal/elk"
)

// Snapshots of a build's Preview (scout 0930), for the builder's teammates,
// who cannot reach the Preview on this Mac. Rein takes them itself with the
// Mac's managed Chrome, outside the session, so any agent's build gets them
// alike, and only while the builder has them on for the build. A picture
// cannot be put through the secrets filter, which is why the builder's switch
// says each snapshot leaves the Mac.

// snapshotMaxBytes is the build-snapshots bucket's file size limit.
const snapshotMaxBytes = 5 << 20

// snapshotTimeout bounds one Chrome launch.
const snapshotTimeout = 20 * time.Second

// previewScan is how a build looks for its Preview; tests replace it.
var previewScan = scanPreview

// snapshotClient PUTs a snapshot to the URL Elk signed. It carries no
// credential of Rein's: the signature is the URL's own.
var snapshotClient = &http.Client{Timeout: time.Minute}

// takeSnapshot photographs the page at page into out with chrome, in a fresh
// profile removed afterwards, so the picture carries none of the person's
// cookies.
func takeSnapshot(ctx context.Context, chrome browser.Chrome, page, out string) error {
	profile, err := os.MkdirTemp("", "rein-snapshot-profile-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(profile)
	ctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()
	proxy, err := startPublicProxy(ctx, snapshotDial)
	if err != nil {
		return err
	}
	args, err := snapshotArgs(chrome.Path, page, out, profile, proxy)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, chrome.Path, args...)
	var dom, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &dom, &stderr
	cmd.WaitDelay = 5 * time.Second // a helper left holding the output pipe
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("chrome: %v: %s", err, clip(stderr.String(), 300))
	}
	if fi, err := os.Stat(out); err != nil || fi.Size() == 0 {
		return errors.New("chrome wrote no snapshot")
	}
	if previewLeft(dom.String()) {
		return errors.New("the page left the Preview or failed to load")
	}
	return nil
}

// snapshotDial is how a snapshot's proxy reaches the internet.
var snapshotDial = publicDialer(snapshotAddr)

// snapshotArgs is chrome's argv for one snapshot of the Preview at page. The
// page is an agent's and runs JavaScript, so everything but the Preview's own
// host and port goes through proxy, which reaches public addresses only:
// loopback included, so the page cannot read this Mac's other services.
// Checked by hand against Chrome 158, 2026-12-04.
func snapshotArgs(chrome, page, out, profile, proxy string) ([]string, error) {
	args, err := capture.PlanSite(chrome, page, out, profile)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(page) // PlanSite parsed it
	host, hostPort := u.Hostname(), u.Host
	if net.ParseIP(host) == nil && host != "localhost" {
		return nil, fmt.Errorf("a Preview host that cannot be held to: %q", host)
	}
	if u.Port() == "" {
		hostPort = net.JoinHostPort(host, map[string]string{"http": "80", "https": "443"}[u.Scheme])
	}
	// ponytail: one desktop size; a phone-width snapshot when teammates ask for one
	return slices.Insert(args, len(args)-1, "--hide-scrollbars", "--window-size=1280,800",
		"--proxy-server=http://"+proxy,
		// <-loopback> sends loopback through the proxy too, which refuses it.
		"--proxy-bypass-list=<-loopback>;"+hostPort,
		// UDP does not go through the proxy: WebRTC, and QUIC (WebTransport).
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp", "--disable-quic",
		"--dump-dom"), nil
}

// emptyBody is a document with nothing in its body: a navigation still on
// its way, which pictures as a blank page.
var emptyBody = regexp.MustCompile(`(?s)<body[^>]*>\s*</body>\s*</html>\s*$`)

// previewLeft reports whether chrome's dumped DOM is not the Preview's page:
// none, Chrome's error page (where a redirect the proxy refuses lands), or a
// blank one.
// ponytail: a page that redirects to a public site is shot as that site, and
// one that leaves between the DOM read and the shot is shot as Chrome's error
// page; neither shows this Mac's network. Reading the final URL over DevTools
// closes both if it matters.
func previewLeft(dom string) bool {
	return strings.TrimSpace(dom) == "" || strings.Contains(dom, `id="main-frame-error"`) || emptyBody.MatchString(dom)
}

// snapshotBuild takes one snapshot of the Preview at url and, when it differs
// from the last one sent (lastSHA), uploads it to a path Elk signs and records
// it on the build. It runs off the build's loop and touches none of its state:
// it returns the sha the loop keeps, lastSHA when nothing was recorded.
func (qr *queueRunner) snapshotBuild(ctx context.Context, runID, url, lastSHA string) string {
	dir, err := os.MkdirTemp("", "rein-snapshot-")
	if err != nil {
		qr.logf("build %s: snapshot: %v", runID, err)
		return lastSHA
	}
	defer os.RemoveAll(dir)
	// The URL may be stale (a turn end shoots before the new look returns, a
	// resume shoots the record's): a Preview that no longer answers would be
	// a picture of Chrome's error page.
	if _, err := getContentType(url); err != nil {
		qr.logf("build %s: no snapshot, the Preview at %s does not answer: %v", runID, url, err)
		return lastSHA
	}
	out := filepath.Join(dir, "snapshot.png")
	if err := takeSnapshot(ctx, qr.r.chrome, url, out); err != nil {
		qr.logf("build %s: snapshot of %s: %v", runID, url, err)
		return lastSHA
	}
	png, err := os.ReadFile(out)
	if err != nil {
		qr.logf("build %s: snapshot: %v", runID, err)
		return lastSHA
	}
	if len(png) > snapshotMaxBytes {
		qr.logf("build %s: snapshot is %d bytes, over the %d the bucket takes; not sent", runID, len(png), snapshotMaxBytes)
		return lastSHA
	}
	sum := sha256.Sum256(png)
	sha := hex.EncodeToString(sum[:])
	if sha == lastSHA {
		return lastSHA
	}
	path, uploadURL, err := qr.elk.CreateSnapshotUpload(ctx, runID, "")
	if err != nil {
		qr.logf("build %s: snapshot upload: %v", runID, err)
		return lastSHA
	}
	if err := putSnapshot(ctx, uploadURL, png); err != nil {
		qr.logf("build %s: snapshot upload: %v", runID, err)
		return lastSHA
	}
	if err := qr.elk.UpdateBuild(ctx, elk.BuildUpdate{RunID: runID, Snapshot: path}); err != nil {
		qr.logf("build %s: update_build snapshot: %v", runID, err)
		return lastSHA
	}
	return sha
}

func putSnapshot(ctx context.Context, uploadURL string, png []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(png))
	if err != nil {
		return withoutQuery(err)
	}
	req.Header.Set("Content-Type", "image/png")
	resp, err := snapshotClient.Do(req)
	if err != nil {
		return withoutQuery(err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the upload answered %s", resp.Status)
	}
	return nil
}

// withoutQuery is err with the query and fragment cut from the URL a
// *url.Error names: an upload URL's signature is its query, and these errors
// are logged.
func withoutQuery(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	u := ue.URL
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	return &url.Error{Op: ue.Op, URL: u, Err: ue.Err}
}
