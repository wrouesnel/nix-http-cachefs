package cachefs

import (
	"context"
	"errors"
	"io/fs"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	nix "github.com/wrouesnel/go-nix"
)

func testNAR(t *testing.T, name string, size int64) *openNAR {
	t.Helper()
	p, err := nix.ParseStorePath("/nix/store/" + testDigest + "-" + name)
	if err != nil {
		t.Fatal(err)
	}
	f, err := newTempFile(t.TempDir(), name)
	if err != nil {
		t.Fatal(err)
	}
	return &openNAR{storePath: p, file: f, size: size}
}

func isClosed(n *openNAR) bool {
	_, err := n.file.(*tempFile).Stat()
	return errors.Is(err, fs.ErrClosed)
}

func TestNARCacheSharesConcurrentFetches(t *testing.T) {
	c := newNARCache(0)
	n := testNAR(t, "a", 10)
	release := make(chan struct{})
	fetches := 0
	fetch := func(context.Context) (*openNAR, error) {
		fetches++
		<-release
		return n, nil
	}

	const openers = 8
	var wg sync.WaitGroup
	got := make([]*openNAR, openers)
	for i := range openers {
		wg.Go(func() {
			var err error
			got[i], err = c.acquire(context.Background(), n.storePath, fetch)
			if err != nil {
				t.Error(err)
			}
		})
	}
	// Wait until every opener is either fetching or waiting on the fetch.
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		f := c.inflight[n.storePath]
		return f != nil && f.waiters == openers
	})
	close(release)
	wg.Wait()

	if fetches != 1 {
		t.Errorf("%d fetches, want 1", fetches)
	}
	for i, g := range got {
		if g != n {
			t.Fatalf("opener %d got %v, want the shared NAR", i, g)
		}
	}
	if n.refs != openers {
		t.Errorf("refs = %d, want %d", n.refs, openers)
	}
	for _, g := range got {
		c.release(g)
	}
	if !isClosed(n) {
		t.Error("NAR not closed after the last release with a zero-size cache")
	}
}

func TestNARCacheFetchErrorReachesWaiters(t *testing.T) {
	c := newNARCache(DefaultNARCacheSize)
	p, _ := nix.ParseStorePath(testStorePath)
	release := make(chan struct{})
	failed := errors.New("fetch failed")
	fetch := func(context.Context) (*openNAR, error) {
		<-release
		return nil, failed
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := c.acquire(context.Background(), p, fetch); !errors.Is(err, failed) {
				t.Errorf("acquire error = %v, want the fetch error", err)
			}
		})
	}
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		f := c.inflight[p]
		return f != nil && f.waiters == 3
	})
	close(release)
	wg.Wait()
	if len(c.entries) != 0 || len(c.inflight) != 0 {
		t.Errorf("failed fetch left entries %v, inflight %v", c.entries, c.inflight)
	}
}

func TestNARCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := newNARCache(25)
	a, b, d := testNAR(t, "a", 10), testNAR(t, "b", 10), testNAR(t, "d", 10)
	get := func(n *openNAR) *openNAR {
		got, err := c.acquire(context.Background(), n.storePath, func(context.Context) (*openNAR, error) { return n, nil })
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	c.release(get(a))
	c.release(get(b))
	// a is reused from the cache, which makes it the most recently used.
	if got := get(a); got != a {
		t.Fatal("a was not reused")
	}
	c.release(a)
	c.release(get(d)) // 30 bytes idle: b, the least recently used, goes.
	if !isClosed(b) || isClosed(a) || isClosed(d) {
		t.Errorf("closed: a %v, b %v, d %v; want only b", isClosed(a), isClosed(b), isClosed(d))
	}
	if c.idleBytes != 20 {
		t.Errorf("idleBytes = %d, want 20", c.idleBytes)
	}

	// A NAR bigger than the whole cache is closed as soon as it's released.
	big := testNAR(t, "big", 100)
	c.release(get(big))
	if !isClosed(big) {
		t.Error("oversized NAR kept")
	}

	if err := c.closeIdle(); err != nil {
		t.Fatal(err)
	}
	if !isClosed(a) || !isClosed(d) || c.idleBytes != 0 || len(c.entries) != 0 {
		t.Error("closeIdle left NARs open")
	}

	// closeIdle reports a failure to close.
	e := testNAR(t, "e", 1)
	c.release(get(e))
	e.file.Close()
	if err := c.closeIdle(); err == nil {
		t.Error("closeIdle hid a close error")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFSSharesNARs(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})
	narPath := cache.narPath()

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
				t.Errorf("bin/hello = %q", got)
			}
			if _, err := fsys.Stat(testStorePath + "/share"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := cache.hitCount(narPath); n != 1 {
		t.Errorf("NAR downloaded %d times, want 1", n)
	}

	if err := fsys.Close(); err != nil {
		t.Fatal(err)
	}
	readFile(t, fsys, testStorePath+"/bin/hello")
	if n := cache.hitCount(narPath); n != 2 {
		t.Errorf("NAR downloaded %d times after Close, want 2", n)
	}

	f, err := fsys.Open(testStorePath + "/bin/hello")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("second Close error = %v, want fs.ErrClosed", err)
	}
	if n := fsys.nars.entries[mustStorePath(t)].refs; n != 0 {
		t.Errorf("refs = %d after closing twice, want 0", n)
	}
}

func mustStorePath(t *testing.T) nix.StorePath {
	p, err := nix.ParseStorePath(testStorePath)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWithNARCacheSizeRejectsNegative(t *testing.T) {
	_, err := New([]*url.URL{{Scheme: "http", Host: "x"}}, WithNARCacheSize(-1))
	if err == nil || !strings.Contains(err.Error(), "negative") {
		t.Errorf("New error = %v, want a negative size error", err)
	}
}
