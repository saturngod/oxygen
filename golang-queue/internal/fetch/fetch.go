// Package fetch downloads user-supplied source URLs without letting them reach
// private infrastructure. Every TCP connection (including each redirect hop) is
// checked against the resolved IP at dial time, so DNS rebinding and redirects
// to internal hosts are refused. The worker then transcodes the local copy;
// ffmpeg never opens the remote URL itself.
package fetch

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sync"
	"time"
)

var ErrBlockedAddress = errors.New("source url resolves to a non-public address")
var ErrTooLarge = errors.New("source exceeds maximum download size")
var ErrStalled = errors.New("source download stalled")
var ErrPlaylistSource = errors.New("source is a playlist, not a media file")

const maxRedirects = 5

// Downloader fetches http(s) sources into local files.
type Downloader struct {
	client       *http.Client
	maxBytes     int64
	stallTimeout time.Duration
}

type Options struct {
	MaxBytes            int64
	StallTimeout        time.Duration
	HeaderTimeout       time.Duration
	allowPrivateForTest bool
}

func NewDownloader(opts Options) *Downloader {
	if opts.StallTimeout <= 0 {
		opts.StallTimeout = 60 * time.Second
	}
	if opts.HeaderTimeout <= 0 {
		opts.HeaderTimeout = 30 * time.Second
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	allowPrivate := opts.allowPrivateForTest

	transport := &http.Transport{
		// Never route through an environment proxy: the proxy would resolve the
		// host itself and bypass the address check below.
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("no addresses for %q", host)
			}
			for _, addr := range addrs {
				if !allowPrivate && !IsPublicAddr(addr) {
					return nil, fmt.Errorf("%w: %s", ErrBlockedAddress, addr)
				}
			}
			// Dial the address we validated, not the hostname, so a second DNS
			// answer cannot swap in a private address.
			var lastErr error
			for _, addr := range addrs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: opts.HeaderTimeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	}

	return &Downloader{
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= maxRedirects {
					return errors.New("too many redirects")
				}
				if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
					return fmt.Errorf("redirect to unsupported scheme %q", req.URL.Scheme)
				}
				return nil
			},
		},
		maxBytes:     opts.MaxBytes,
		stallTimeout: opts.StallTimeout,
	}
}

// Download writes rawURL to destPath and returns the number of bytes written.
func (d *Downloader) Download(ctx context.Context, rawURL, destPath string) (int64, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return 0, fmt.Errorf("parse source url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return 0, fmt.Errorf("unsupported source url scheme %q", parsed.Scheme)
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return 0, err
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("fetch source: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return 0, fmt.Errorf("fetch source: unexpected status %d", resp.StatusCode)
	}
	if d.maxBytes > 0 && resp.ContentLength > d.maxBytes {
		return 0, ErrTooLarge
	}

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	watchdog := newStallWatchdog(d.stallTimeout, func() { cancel(ErrStalled) })
	defer watchdog.stop()

	var body io.Reader = &touchReader{r: resp.Body, touch: watchdog.touch}
	if d.maxBytes > 0 {
		body = io.LimitReader(body, d.maxBytes+1)
	}

	written, err := io.Copy(out, body)
	if err != nil {
		if cause := context.Cause(ctx); errors.Is(cause, ErrStalled) {
			return written, ErrStalled
		}
		return written, fmt.Errorf("download source: %w", err)
	}
	if d.maxBytes > 0 && written > d.maxBytes {
		return written, ErrTooLarge
	}

	return written, out.Close()
}

// IsPublicAddr reports whether addr is a globally routable unicast address.
func IsPublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() ||
		addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), // NAT64 can embed private IPv4
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), // 6to4 can embed private IPv4
}

// CheckMediaFile rejects text playlists. ffmpeg picks its demuxer from file
// content, so an HLS playlist disguised as .mp4 would make ffmpeg open every
// URL or path it lists.
func CheckMediaFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	head := make([]byte, 512)
	n, err := io.ReadFull(bufio.NewReader(f), head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return err
	}
	head = bytes.TrimPrefix(head[:n], []byte("\xef\xbb\xbf"))
	head = bytes.TrimLeft(head, " \t\r\n")
	if bytes.HasPrefix(head, []byte("#EXTM3U")) || bytes.HasPrefix(head, []byte("#EXT-X-")) {
		return ErrPlaylistSource
	}
	return nil
}

type touchReader struct {
	r     io.Reader
	touch func()
}

func (t *touchReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.touch()
	}
	return n, err
}

type stallWatchdog struct {
	mu    sync.Mutex
	timer *time.Timer
	limit time.Duration
}

func newStallWatchdog(limit time.Duration, onStall func()) *stallWatchdog {
	return &stallWatchdog{timer: time.AfterFunc(limit, onStall), limit: limit}
}

func (w *stallWatchdog) touch() {
	w.mu.Lock()
	w.timer.Reset(w.limit)
	w.mu.Unlock()
}

func (w *stallWatchdog) stop() {
	w.mu.Lock()
	w.timer.Stop()
	w.mu.Unlock()
}
