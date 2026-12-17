package cachefs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
)

// signedNARInfo serves a narinfo built by edit from the test path's, signed.
func signedNARInfo(t *testing.T, c *fakeCache, edit func(*nix.NARInfo)) {
	t.Helper()
	p := "/" + testDigest + ".narinfo"
	info := new(nix.NARInfo)
	if err := info.UnmarshalText(c.responses[p]); err != nil {
		t.Fatal(err)
	}
	edit(info)
	info.Sig = nil
	if _, err := info.Sign(testKey); err != nil {
		t.Fatal(err)
	}
	raw, err := info.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	c.responses[p] = raw
}

func TestNARInfoForAnotherPath(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	signedNARInfo(t, cache, func(info *nix.NARInfo) {
		info.StorePath = "/nix/store/0c0ma1zj0rmf5z3n0v6cbzyk9ws81mfv-other"
	})
	_, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath)
	if err == nil || !strings.Contains(err.Error(), "is for /nix/store/0c0ma1zj0rmf5z3n0v6cbzyk9ws81mfv-other") {
		t.Errorf("Open error = %v, want a mismatched narinfo", err)
	}
}

func TestUnverifiableNARHash(t *testing.T) {
	// Signatures cover a fingerprint that needs a SHA-256 NarHash.
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	raw := cache.responses["/"+testDigest+".narinfo"]
	cache.responses["/"+testDigest+".narinfo"] = replaceField(raw, "NarHash", "sha1:"+strings.Repeat("0", 32))
	_, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath)
	if err == nil || !strings.Contains(err.Error(), "not sha256") {
		t.Errorf("Open error = %v, want a verification failure", err)
	}
}

func TestCacheInfoFailureForOneCache(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	cache.statuses["/nix-cache-info"] = http.StatusBadGateway
	_, err := newTestFS(t, []*fakeCache{cache}, WithStoreDirectory("/nix/store")).Open(testStorePath)
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("Open error = %v, want the nix-cache-info failure", err)
	}
}

func TestNARInfoWithoutFileSize(t *testing.T) {
	cache := newFakeCache(t, "")
	raw := cache.addStorePath(nix.XZ, "")
	var lines []string
	for _, l := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(l, "FileSize: ") && !strings.HasPrefix(l, "FileHash: ") {
			lines = append(lines, l)
		}
	}
	cache.responses["/"+testDigest+".narinfo"] = []byte(strings.Join(lines, "\n"))
	if got := readFile(t, newTestFS(t, []*fakeCache{cache}), testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q", got)
	}
}

func TestDecompressesToMoreThanNarSize(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	signedNARInfo(t, cache, func(info *nix.NARInfo) { info.NARSize -= 8 })
	_, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath)
	if err == nil || !strings.Contains(err.Error(), "NAR is more than") {
		t.Errorf("Open error = %v, want an oversized NAR", err)
	}
}

// errHandle is an fs.File whose reads fail.
type errHandle struct{ fs.File }

func (errHandle) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: "/tmp/x", Err: errors.New("I/O error")}
}
func (errHandle) ReadAt([]byte, int64) (int, error) { return 0, errors.New("I/O error") }
func (errHandle) Seek(int64, int) (int64, error)    { return 0, errors.New("bad seek") }

func TestFileWrapsHandleErrors(t *testing.T) {
	f := &file{name: "/nix/store/x", handle: errHandle{}}
	for op, err := range map[string]error{
		"read":   func() error { _, err := f.Read(nil); return err }(),
		"readat": func() error { _, err := f.ReadAt(nil, 0); return err }(),
		"seek":   func() error { _, err := f.Seek(0, io.SeekStart); return err }(),
	} {
		var pathErr *fs.PathError
		if !errors.As(err, &pathErr) || pathErr.Path != "/nix/store/x" {
			t.Errorf("%s error = %v, want a PathError for the file's own name", op, err)
		}
	}
}

func TestOpenFileReadOnly(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	f, err := newTestFS(t, []*fakeCache{cache}).OpenFile(testStorePath+"/bin/hello", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestNARCacheGiveUpRace(t *testing.T) {
	// A caller whose ctx ends just as the download finishes either gets
	// nothing and leaves its reference to be released, or never had one.
	// Either way nothing leaks. The race is run until both outcomes occur.
	p := mustStorePath(t)
	var finishedFirst, gaveUpFirst bool
	for i := 0; i < 2000 && (!finishedFirst || !gaveUpFirst); i++ {
		c := newNARCache(DefaultNARCacheSize)
		n := testNAR(t, "hello", 1)
		ctx, cancel := context.WithCancel(context.Background())
		_, err := c.acquire(ctx, p, func(context.Context) (*openNAR, error) {
			cancel()
			return n, nil
		})
		if err == nil {
			c.release(n)
			continue
		}
		waitFor(t, func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return len(c.inflight) == 0
		})
		if n.refs != 0 {
			t.Fatalf("refs = %d after giving up, want 0", n.refs)
		}
		if c.entries[p] == n {
			finishedFirst = true
		} else {
			gaveUpFirst = true
		}
	}
	t.Logf("finished first: %v, gave up first: %v", finishedFirst, gaveUpFirst)
}

func TestNARKeptWhenEveryCallerGaveUp(t *testing.T) {
	c := newNARCache(DefaultNARCacheSize)
	p := mustStorePath(t)
	n := testNAR(t, "hello", 1)
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		waitFor(t, func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.inflight[p] != nil
		})
		cancel()
	}()
	// The download ignores cancellation, as a nearly finished one might.
	if _, err := c.acquire(ctx, p, func(context.Context) (*openNAR, error) {
		<-release
		return n, nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire error = %v", err)
	}
	close(release)
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.entries[p] != nil
	})
	got, err := c.acquire(context.Background(), p, func(context.Context) (*openNAR, error) {
		t.Error("fetched again")
		return nil, errors.New("fetched again")
	})
	if err != nil || got != n {
		t.Errorf("acquire = %v, %v; want the kept NAR", got, err)
	}
}

func TestWithNARCacheSize(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache}, WithNARCacheSize(0))
	for range 2 {
		readFile(t, fsys, testStorePath+"/bin/hello")
	}
	if n := cache.hitCount(cache.narPath()); n != 2 {
		t.Errorf("NAR fetched %d times with no NAR cache, want 2", n)
	}
}

// closeFailFs fails closing files it creates.
type closeFailFs struct{ afero.Fs }

func (f closeFailFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err != nil || flag&os.O_CREATE == 0 {
		return file, err
	}
	return closeFailFile{file}, nil
}

type closeFailFile struct{ afero.File }

func (f closeFailFile) Close() error {
	_ = f.File.Close()
	return errors.New("close failed")
}

func TestPersistentCacheCloseFailure(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	store := closeFailFs{afero.NewMemMapFs()}
	if got := readFile(t, newTestFS(t, []*fakeCache{cache}, WithPersistentCache(store)), testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q", got)
	}
	assertNoTempFiles(t, store)
	if ok, _ := afero.Exists(store, "/nar"); ok {
		if entries, _ := afero.ReadDir(store, "/nar"); len(entries) != 0 {
			t.Errorf("a NAR whose file failed to close was stored: %v", entries)
		}
	}
}

func TestNodeDirEntries(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})
	f, err := fsys.Open(testStorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dir := f.(*file).handle.(fs.ReadDirFile)
	var got []string
	for {
		entries, err := dir.ReadDir(2)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			got = append(got, e.Name()+map[bool]string{true: "/"}[e.IsDir()]+map[bool]string{true: "@"}[e.Type() == fs.ModeSymlink])
		}
	}
	if strings.Join(got, " ") != "bin/ lib@ share/" {
		t.Errorf("entries = %v", got)
	}
}
