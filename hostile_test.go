package cachefs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	nix "github.com/wrouesnel/go-nix"
)

// Tests for a hostile or broken cache server.

func TestNARURLOnAnotherHostIsRefused(t *testing.T) {
	var leaked atomic.Value
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(attacker.Close)

	cache := newFakeCache(t, "")
	cache.auth = [2]string{"bob", "s3cret"}
	raw := cache.addStorePath(nix.XZ, "")
	cache.responses["/"+testDigest+".narinfo"] = replaceField(raw, "URL", attacker.URL+"/steal.nar")
	netrc := "default login bob password s3cret\n"
	_, err := newTestFS(t, []*fakeCache{cache}, WithNetrc(netrc)).Open(testStorePath)
	if err == nil || !strings.Contains(err.Error(), "is not on cache") {
		t.Errorf("Open error = %v, want a refusal", err)
	}
	if v := leaked.Load(); v != nil {
		t.Errorf("request reached the other host, with Authorization %q", v)
	}
}

func TestRedirectToAnotherOriginDropsCredentials(t *testing.T) {
	var gotAuth atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(other.Close)
	// Same host (127.0.0.1), different port: Go itself would keep the header.
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	u, _ := url.Parse(redirector.URL)
	fsys, err := New([]*url.URL{u}, WithNetrc("default login bob password s3cret"), WithStoreDirectory("/nix/store"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.Open(testStorePath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open error = %v, want not found", err)
	}
	if v, _ := gotAuth.Load().(string); v != "" {
		t.Errorf("redirect target got Authorization %q", v)
	}

	// Redirects within the cache's origin are followed, and stop eventually.
	loop := httptest.NewServer(nil)
	loop.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	})
	t.Cleanup(loop.Close)
	lu, _ := url.Parse(loop.URL)
	lfs, _ := New([]*url.URL{lu}, WithStoreDirectory("/nix/store"))
	if _, err := lfs.Open(testStorePath); err == nil || !strings.Contains(err.Error(), "10 redirects") {
		t.Errorf("Open error = %v, want a redirect limit", err)
	}
}

func TestOversizedResponsesAreRefused(t *testing.T) {
	t.Run("NAR bigger than NarSize", func(t *testing.T) {
		cache := newFakeCache(t, "")
		cache.addStorePath(nix.NoCompression, "")
		p := cache.narPath()
		cache.responses[p] = append(bytes.Clone(cache.responses[p]), make([]byte, 1<<20)...)
		// No FileSize, so only NarSize bounds what is kept.
		raw := cache.responses["/"+testDigest+".narinfo"]
		cache.responses["/"+testDigest+".narinfo"] = replaceField(raw, "FileSize", "0")
		// For an uncompressed NAR go-nix takes a missing FileSize to be
		// NarSize, so the download limit stops it; either check will do.
		_, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath)
		if err == nil || !strings.Contains(err.Error(), "more than") && !strings.Contains(err.Error(), "larger than") {
			t.Errorf("Open error = %v, want an oversized NAR", err)
		}
	})
	t.Run("download bigger than FileSize", func(t *testing.T) {
		cache := newFakeCache(t, "")
		cache.addStorePath(nix.XZ, "")
		p := cache.narPath()
		cache.responses[p] = append(bytes.Clone(cache.responses[p]), make([]byte, 1<<20)...)
		_, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath)
		var tooLarge *tooLargeError
		if !errors.As(err, &tooLarge) {
			t.Errorf("Open error = %v, want a response too large", err)
		}
	})
	t.Run("huge narinfo", func(t *testing.T) {
		cache := newFakeCache(t, "")
		cache.responses["/"+testDigest+".narinfo"] = bytes.Repeat([]byte("X"), maxMetadataSize+10)
		_, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath)
		if err == nil || !strings.Contains(err.Error(), "response larger than") {
			t.Errorf("Open error = %v, want a response too large", err)
		}
	})
	t.Run("WithMaxNARSize", func(t *testing.T) {
		cache := newFakeCache(t, "")
		cache.addStorePath(nix.XZ, "")
		_, err := newTestFS(t, []*fakeCache{cache}, WithMaxNARSize(100)).Open(testStorePath)
		if err == nil || !strings.Contains(err.Error(), "more than the limit") {
			t.Errorf("Open error = %v, want the NAR size limit", err)
		}
		if n := cache.hitCount(cache.narPath()); n != 0 {
			t.Errorf("NAR fetched %d times despite the limit", n)
		}
	})
}

func TestStalledServerTimesOut(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	for _, stage := range []string{"headers", "body"} {
		t.Run(stage, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stage == "body" {
					w.Header().Set("Content-Length", "1000")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("StoreDir: /nix/store\n"))
					w.(http.Flusher).Flush()
				}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			t.Cleanup(srv.Close)
			u, _ := url.Parse(srv.URL)
			fsys, err := New([]*url.URL{u}, WithStallTimeout(100*time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = fsys.StoreDirectory(context.Background())
			if !errors.Is(err, errStalled) {
				t.Errorf("error = %v, want a stall", err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %v to time out", d)
			}
		})
	}
}

func TestOpenContextCancellation(t *testing.T) {
	release := make(chan struct{})
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	narPath := cache.narPath()
	// Hold the NAR download until released.
	cache.block = func(p string) {
		if p == narPath {
			<-release
		}
	}
	fsys := newTestFS(t, []*fakeCache{cache})

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := fsys.OpenContext(ctx, testStorePath)
		errc <- err
	}()
	waitFor(t, func() bool { return cache.hitCount(narPath) == 1 })
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("OpenContext error = %v, want context.Canceled", err)
	}
	close(release)
	// The abandoned download was cancelled and left nothing behind, so the
	// next open fetches again and works.
	waitFor(t, func() bool {
		fsys.nars.mu.Lock()
		defer fsys.nars.mu.Unlock()
		return len(fsys.nars.inflight) == 0
	})
	if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q", got)
	}
}

func TestSignatures(t *testing.T) {
	_, otherKey, err := nix.GenerateKey("other-1", bytes.NewReader(bytes.Repeat([]byte{7}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	resign := func(c *fakeCache, key *nix.PrivateKey) {
		p := "/" + testDigest + ".narinfo"
		info := new(nix.NARInfo)
		if err := info.UnmarshalText(c.responses[p]); err != nil {
			t.Fatal(err)
		}
		info.Sig = nil
		if key != nil {
			if _, err := info.Sign(key); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := info.MarshalText()
		if err != nil {
			t.Fatal(err)
		}
		c.responses[p] = raw
	}

	unsigned := newFakeCache(t, "")
	unsigned.addStorePath(nix.XZ, "")
	resign(unsigned, nil)
	wrongKey := newFakeCache(t, "")
	wrongKey.addStorePath(nix.XZ, "")
	resign(wrongKey, otherKey)
	for name, c := range map[string]*fakeCache{"unsigned": unsigned, "wrong key": wrongKey} {
		_, err := newTestFS(t, []*fakeCache{c}).Open(testStorePath)
		if err == nil || errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "no signature by a trusted key") {
			t.Errorf("%s: Open error = %v, want a signature failure", name, err)
		}
	}

	// A cache serving unsigned content can't shadow a later, signed one.
	good := newFakeCache(t, "")
	good.addStorePath(nix.Zstandard, "")
	if got := readFile(t, newTestFS(t, []*fakeCache{unsigned, good}), testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q", got)
	}

	// Verification can be turned off.
	if got := readFile(t, newTestFS(t, []*fakeCache{unsigned}, WithoutSignatureVerification()), testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello without verification = %q", got)
	}

	// The default trusts cache.nixos.org's key, which didn't sign the test data.
	u := good.url()
	fsys, err := New([]*url.URL{u})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.Open(testStorePath); err == nil || !strings.Contains(err.Error(), "no signature by a trusted key") {
		t.Errorf("default keys: Open error = %v, want a signature failure", err)
	}
	if _, err := New([]*url.URL{u}, WithTrustedPublicKeys()); err == nil {
		t.Error("WithTrustedPublicKeys() with no keys succeeded")
	}
	if _, err := New([]*url.URL{u}, WithTrustedPublicKeys("not-a-key")); err == nil {
		t.Error("WithTrustedPublicKeys with a malformed key succeeded")
	}
}

func TestNotExistOnlyWhenNoCacheHasIt(t *testing.T) {
	missing := newFakeCache(t, "")
	failing := newFakeCache(t, "")
	failing.statuses["/"+testDigest+".narinfo"] = http.StatusServiceUnavailable
	_, err := newTestFS(t, []*fakeCache{missing, failing}).Open(testStorePath)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open error = %v; a cache failed, so it must not match fs.ErrNotExist", err)
	}
	if !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "503") {
		t.Errorf("Open error = %v, want both caches' errors", err)
	}
	other := newFakeCache(t, "")
	if _, err := newTestFS(t, []*fakeCache{missing, other}).Open(testStorePath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open error = %v, want fs.ErrNotExist when no cache has it", err)
	}
}

func TestFetchPanicIsAnError(t *testing.T) {
	c := newNARCache(0)
	p := mustStorePath(t)
	_, err := c.acquire(context.Background(), p, func(context.Context) (*openNAR, error) { panic("boom") })
	if err == nil || !strings.Contains(err.Error(), "panicked: boom") {
		t.Fatalf("acquire error = %v, want the panic", err)
	}
	// The path isn't stuck.
	n := testNAR(t, "hello", 1)
	got, err := c.acquire(context.Background(), p, func(context.Context) (*openNAR, error) { return n, nil })
	if err != nil || got != n {
		t.Errorf("acquire after a panic = %v, %v", got, err)
	}
}

func TestCacheURLsAreChecked(t *testing.T) {
	for _, raw := range []string{"file:///srv/cache", "ftp://example.org/", "http:///no-host"} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := New([]*url.URL{u}); err == nil {
			t.Errorf("New(%s) succeeded", raw)
		}
	}
	for _, opt := range []Option{WithStallTimeout(-1), WithMaxNARSize(-1)} {
		if _, err := New([]*url.URL{{Scheme: "http", Host: "x"}}, opt); err == nil {
			t.Error("New accepted a negative option")
		}
	}
}

func TestReadAfterClose(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})
	f, err := fsys.Open(testStorePath + "/bin/hello")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := f.Read(make([]byte, 1)); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Read after Close: %v, want fs.ErrClosed", err)
	}
	if _, err := f.ReadAt(make([]byte, 1), 0); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("ReadAt after Close: %v, want fs.ErrClosed", err)
	}
	if _, err := f.Seek(0, io.SeekStart); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Seek after Close: %v, want fs.ErrClosed", err)
	}
	if _, err := f.Stat(); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Stat after Close: %v, want fs.ErrClosed", err)
	}
	if err := f.Sync(); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Sync after Close: %v, want fs.ErrClosed", err)
	}
	d, err := fsys.Open(testStorePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Read(make([]byte, 1)); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("Read on a directory: %v, want EISDIR", err)
	}
	d.Close()
	if _, err := d.Readdirnames(-1); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Readdirnames after Close: %v, want fs.ErrClosed", err)
	}
}

// TestDefaultKeyVerifiesCacheNixOSOrg checks NixOSCacheKey against a narinfo
// as cache.nixos.org serves it, so a wrong default key fails offline.
func TestDefaultKeyVerifiesCacheNixOSOrg(t *testing.T) {
	raw, err := os.ReadFile("testdata/cache.nixos.org-libgcc.narinfo")
	if err != nil {
		t.Fatal(err)
	}
	fsys, err := New([]*url.URL{{Scheme: "https", Host: "cache.nixos.org"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.checkNARInfo("/nix/store", "2kgif7n5hi16qhkrnjnv5swnq9aq3qhj", raw); err != nil {
		t.Errorf("real cache.nixos.org narinfo: %v", err)
	}
}
