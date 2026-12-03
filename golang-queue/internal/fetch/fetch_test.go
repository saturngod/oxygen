package fetch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsPublicAddr(t *testing.T) {
	cases := map[string]bool{
		"8.8.8.8":          true,
		"2606:4700::1111":  true,
		"127.0.0.1":        false,
		"10.1.2.3":         false,
		"172.16.0.1":       false,
		"192.168.1.1":      false,
		"169.254.169.254":  false,
		"100.64.0.1":       false,
		"0.0.0.0":          false,
		"::1":              false,
		"fe80::1":          false,
		"fd00::1":          false,
		"::ffff:127.0.0.1": false,
		"::ffff:10.0.0.1":  false,
		"64:ff9b::a00:1":   false,
		"2002:c0a8:101::1": false,
		"224.0.0.1":        false,
	}
	for raw, want := range cases {
		if got := IsPublicAddr(netip.MustParseAddr(raw)); got != want {
			t.Errorf("IsPublicAddr(%s) = %v, want %v", raw, got, want)
		}
	}
}

func TestDownloadRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	d := NewDownloader(Options{})
	_, err := d.Download(context.Background(), srv.URL+"/video.mp4", filepath.Join(t.TempDir(), "out"))
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected ErrBlockedAddress, got %v", err)
	}
}

func TestDownloadRefusesHostnameResolvingToLoopback(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("metadata"))
	}))
	defer internal.Close()

	// The check runs on resolved addresses at dial time (the same path every
	// redirect hop takes), so a hostname pointing at loopback is refused.
	target := strings.Replace(internal.URL, "127.0.0.1", "localhost", 1)
	d := NewDownloader(Options{})
	_, err := d.Download(context.Background(), target, filepath.Join(t.TempDir(), "out"))
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected ErrBlockedAddress, got %v", err)
	}
}

func TestDownloadRejectsNonHTTPScheme(t *testing.T) {
	d := NewDownloader(Options{})
	if _, err := d.Download(context.Background(), "file:///etc/passwd", filepath.Join(t.TempDir(), "out")); err == nil {
		t.Fatal("expected file:// to be rejected")
	}
}

func TestDownloadEnforcesMaxBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Transfer-Encoding", "chunked")
		_, _ = w.Write(make([]byte, 2048))
	}))
	defer srv.Close()

	d := NewDownloader(Options{MaxBytes: 1024, allowPrivateForTest: true})
	_, err := d.Download(context.Background(), srv.URL, filepath.Join(t.TempDir(), "out"))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}
}

func TestDownloadDetectsStall(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	d := NewDownloader(Options{StallTimeout: 200 * time.Millisecond, allowPrivateForTest: true})
	_, err := d.Download(context.Background(), srv.URL, filepath.Join(t.TempDir(), "out"))
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("expected ErrStalled, got %v", err)
	}
}

func TestDownloadWritesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("video-bytes"))
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "out")
	d := NewDownloader(Options{MaxBytes: 1024, allowPrivateForTest: true})
	n, err := d.Download(context.Background(), srv.URL, dest)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(dest)
	if n != 11 || string(data) != "video-bytes" {
		t.Fatalf("got %d bytes %q", n, data)
	}
}

func TestCheckMediaFileRejectsPlaylists(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]bool{
		"#EXTM3U\n#EXTINF:1,\nhttp://169.254.169.254/\n":   true,
		"\xef\xbb\xbf  \n#EXTM3U\nfile:///etc/passwd\n":    true,
		"\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom": false,
		"": false,
	}
	i := 0
	for content, wantReject := range cases {
		i++
		path := filepath.Join(dir, "f"+string(rune('a'+i)))
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		err := CheckMediaFile(path)
		if wantReject != errors.Is(err, ErrPlaylistSource) {
			t.Errorf("CheckMediaFile(%q) = %v, wantReject %v", content, err, wantReject)
		}
	}
}
