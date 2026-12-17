package cachefs

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mholt/archives"
	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
	"github.com/wrouesnel/go-nix/nar"
)

const (
	testDigest    = "s66mzxpvicwk07gjbjfw9izjfa797vsw"
	testStorePath = "/nix/store/" + testDigest + "-hello"
	testHello     = "#!/bin/sh\necho hello\n"
	testDoc       = "documentation\n"
)

// testKey signs the fake caches' narinfo files; newTestFS trusts it.
var testPub, testKey = func() (*nix.PublicKey, *nix.PrivateKey) {
	pub, priv, err := nix.GenerateKey("test-cache-1", rand.Reader)
	if err != nil {
		panic(err)
	}
	return pub, priv
}()

// narEntry is an entry for buildNARFrom: a directory (mode fs.ModeDir), a
// symlink (fs.ModeSymlink, content is the target) or a file.
type narEntry struct {
	path    string
	mode    fs.FileMode
	content string
}

// buildNARFrom returns a NAR of entries, which must be in NAR order.
func buildNARFrom(t testing.TB, entries ...narEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	nw := nar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &nar.Header{Path: e.path, Mode: e.mode}
		switch {
		case e.mode&fs.ModeSymlink != 0:
			hdr.LinkTarget = e.content
		case !e.mode.IsDir():
			hdr.Size = int64(len(e.content))
		}
		if err := nw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Size > 0 {
			if _, err := io.WriteString(nw, e.content); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := nw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// buildNAR returns a NAR of:
//
//	bin/hello      (executable)
//	lib -> share   (symlink)
//	share/doc.txt
func buildNAR(t testing.TB) []byte {
	t.Helper()
	var buf bytes.Buffer
	nw := nar.NewWriter(&buf)
	write := func(hdr *nar.Header, content string) {
		t.Helper()
		if err := nw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if content != "" {
			if _, err := io.WriteString(nw, content); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(&nar.Header{Mode: fs.ModeDir}, "")
	write(&nar.Header{Path: "bin", Mode: fs.ModeDir}, "")
	write(&nar.Header{Path: "bin/hello", Mode: 0o555, Size: int64(len(testHello))}, testHello)
	write(&nar.Header{Path: "lib", Mode: fs.ModeSymlink, LinkTarget: "share"}, "")
	write(&nar.Header{Path: "share", Mode: fs.ModeDir}, "")
	write(&nar.Header{Path: "share/doc.txt", Mode: 0o444, Size: int64(len(testDoc))}, testDoc)
	if err := nw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func compress(t testing.TB, compression nix.CompressionType, data []byte) []byte {
	t.Helper()
	var comp archives.Compressor
	switch compression {
	case nix.NoCompression:
		return data
	case "", nix.Bzip2:
		comp = archives.Bz2{}
	case nix.Gzip:
		comp = archives.Gz{}
	case nix.XZ:
		comp = archives.Xz{}
	case nix.Zstandard:
		comp = archives.Zstd{}
	case nix.Lzip:
		comp = archives.Lzip{}
	case nix.LZ4:
		comp = archives.Lz4{}
	case nix.Brotli:
		comp = archives.Brotli{}
	default:
		return data
	}
	var buf bytes.Buffer
	w, err := comp.OpenWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hash(data []byte) nix.Hash {
	h := nix.NewHasher(nix.SHA256)
	_, _ = h.Write(data)
	return h.SumHash()
}

// fakeCache is an HTTP binary cache serving fixed responses.
type fakeCache struct {
	t      testing.TB
	server *httptest.Server
	prefix string

	mu        sync.Mutex
	responses map[string][]byte
	statuses  map[string]int
	hits      map[string]int
	auth      [2]string
	// block, if set, is called with each request's path before it is
	// answered, without the lock held, so a test can hold responses back.
	block func(p string)
}

func newFakeCache(t testing.TB, prefix string) *fakeCache {
	c := &fakeCache{
		t:         t,
		prefix:    prefix,
		responses: map[string][]byte{},
		statuses:  map[string]int{},
		hits:      map[string]int{},
	}
	c.responses["/nix-cache-info"] = []byte("StoreDir: /nix/store\nWantMassQuery: 1\nPriority: 40\n")
	c.server = httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.server.Close)
	return c
}

func (c *fakeCache) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.auth[0] != "" {
		user, pass, ok := r.BasicAuth()
		if !ok || user != c.auth[0] || pass != c.auth[1] {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	p, ok := strings.CutPrefix(r.URL.Path, c.prefix)
	if !ok {
		http.NotFound(w, r)
		return
	}
	c.hits[p]++
	if block := c.block; block != nil {
		c.mu.Unlock()
		block(p)
		c.mu.Lock()
	}
	if status, ok := c.statuses[p]; ok {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "error page\n")
		return
	}
	body, ok := c.responses[p]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write(body)
}

func (c *fakeCache) url() *url.URL {
	u, err := url.Parse(c.server.URL + c.prefix)
	if err != nil {
		c.t.Fatal(err)
	}
	return u
}

func (c *fakeCache) hitCount(p string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[p]
}

// addStorePath serves the test NAR, compressed as given. It returns the narinfo.
func (c *fakeCache) addStorePath(compression nix.CompressionType, extraNarinfo string) []byte {
	return c.addNAR(buildNAR(c.t), compression, extraNarinfo)
}

// addNAR serves narData as the test store path, compressed as given. It
// returns the narinfo.
func (c *fakeCache) addNAR(narData []byte, compression nix.CompressionType, extraNarinfo string) []byte {
	return c.addNARAt(testStorePath, narData, compression, extraNarinfo)
}

// addNARAt serves narData as the given store path, compressed as given. It
// returns the narinfo.
func (c *fakeCache) addNARAt(storePathName string, narData []byte, compression nix.CompressionType, extraNarinfo string) []byte {
	fileData := compress(c.t, compression, narData)
	storePath, err := nix.ParseStorePath(storePathName)
	if err != nil {
		c.t.Fatal(err)
	}
	info := &nix.NARInfo{
		StorePath:   storePath,
		URL:         "nar/" + sha256Hash(fileData).RawBase32() + ".nar",
		Compression: compression,
		FileHash:    sha256Hash(fileData),
		FileSize:    int64(len(fileData)),
		NARHash:     sha256Hash(narData),
		NARSize:     int64(len(narData)),
	}
	if _, err := info.Sign(testKey); err != nil {
		c.t.Fatal(err)
	}
	raw, err := info.MarshalText()
	if err != nil {
		c.t.Fatal(err)
	}
	if compression == "" {
		raw = bytes.ReplaceAll(raw, []byte("Compression: \n"), nil)
	}
	raw = append(raw, extraNarinfo...)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.responses["/"+storePath.Digest()+".narinfo"] = raw
	c.responses["/"+info.URL] = fileData
	return raw
}

func (c *fakeCache) narPath() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for p := range c.responses {
		if strings.HasPrefix(p, "/nar/") {
			return p
		}
	}
	c.t.Fatal("no NAR served")
	return ""
}

func newTestFS(t testing.TB, caches []*fakeCache, opts ...Option) *FS {
	t.Helper()
	urls := make([]*url.URL, len(caches))
	for i, c := range caches {
		urls[i] = c.url()
	}
	fsys, err := New(urls, append([]Option{WithTrustedPublicKeys(testPub.String()), WithStallTimeout(10 * time.Second)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return fsys
}

func readFile(t testing.TB, fsys afero.Fs, name string) string {
	t.Helper()
	data, err := afero.ReadFile(fsys, name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

func TestReadFileEachCompression(t *testing.T) {
	for _, compression := range []nix.CompressionType{
		"", nix.NoCompression, nix.Bzip2, nix.Gzip, nix.XZ, nix.Zstandard, nix.Lzip, nix.LZ4, nix.Brotli,
	} {
		t.Run(string(compression), func(t *testing.T) {
			cache := newFakeCache(t, "")
			cache.addStorePath(compression, "")
			fsys := newTestFS(t, []*fakeCache{cache})
			if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
				t.Errorf("bin/hello = %q, want %q", got, testHello)
			}
			if got := readFile(t, fsys, testStorePath+"/lib/doc.txt"); got != testDoc {
				t.Errorf("lib/doc.txt (via symlink) = %q, want %q", got, testDoc)
			}
		})
	}
}

func TestUnsupportedCompression(t *testing.T) {
	cache := newFakeCache(t, "")
	raw := cache.addStorePath(nix.XZ, "")
	cache.responses["/"+testDigest+".narinfo"] = bytes.Replace(raw, []byte("Compression: xz"), []byte("Compression: lzma-from-the-future"), 1)
	fsys := newTestFS(t, []*fakeCache{cache})
	_, err := fsys.Open(testStorePath)
	if err == nil || !strings.Contains(err.Error(), "compression") {
		t.Fatalf("Open error = %v, want a compression error", err)
	}
}

func TestReadDirAndStat(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})

	f, err := fsys.Open(testStorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Name() != testStorePath {
		t.Errorf("Name() = %q, want %q", f.Name(), testStorePath)
	}
	names, err := f.Readdirnames(-1)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"bin", "lib", "share"}; !slices.Equal(names, want) {
		t.Errorf("Readdirnames = %v, want %v", names, want)
	}

	info, err := fsys.Stat(testStorePath + "/bin/hello")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != int64(len(testHello)) || info.Mode()&0o111 == 0 || info.IsDir() {
		t.Errorf("Stat(bin/hello) = size %d mode %v, want executable file of %d bytes", info.Size(), info.Mode(), len(testHello))
	}
	info, err = fsys.Stat(testStorePath + "/share")
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Errorf("Stat(share) mode = %v, want a directory", info.Mode())
	}

	file, err := fsys.Open(testStorePath + "/share/doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Readdirnames(-1); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("Readdirnames on a file: error = %v, want ENOTDIR", err)
	}
	buf := make([]byte, 4)
	if _, err := file.ReadAt(buf, 4); err != nil || string(buf) != "ment" {
		t.Errorf("ReadAt = %q, %v; want \"ment\"", buf, err)
	}
}

func TestNARInfoServedVerbatim(t *testing.T) {
	cache := newFakeCache(t, "")
	raw := cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})
	if got := readFile(t, fsys, testStorePath+".narinfo"); got != string(raw) {
		t.Errorf("narinfo = %q, want %q", got, raw)
	}
	if n := cache.hitCount(cache.narPath()); n != 0 {
		t.Errorf("reading the narinfo downloaded the NAR %d times", n)
	}
}

func TestNotExist(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})
	for _, name := range []string{
		"/nix/store/0000000000000000000000000000000a-missing",
		"/nix/store/" + testDigest + "-wrong-name",
		testStorePath + "/no/such/file",
		"/not/the/store/" + testDigest + "-hello",
	} {
		_, err := fsys.Open(name)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Open(%q) error = %v, want fs.ErrNotExist", name, err)
		}
	}
}

func TestFallsBackToNextCache(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(*fakeCache)
	}{
		{"narinfo missing", func(c *fakeCache) {}},
		{"narinfo server error", func(c *fakeCache) {
			c.addStorePath(nix.XZ, "")
			c.statuses["/"+testDigest+".narinfo"] = http.StatusInternalServerError
		}},
		{"NAR missing", func(c *fakeCache) {
			c.addStorePath(nix.XZ, "")
			c.statuses[c.narPath()] = http.StatusNotFound
		}},
		{"NAR corrupt", func(c *fakeCache) {
			c.addStorePath(nix.NoCompression, "")
			p := c.narPath()
			corrupt := bytes.Clone(c.responses[p])
			corrupt[len(corrupt)-20] ^= 0xff
			c.responses[p] = corrupt
		}},
		{"NAR truncated", func(c *fakeCache) {
			c.addStorePath(nix.NoCompression, "")
			p := c.narPath()
			c.responses[p] = c.responses[p][:len(c.responses[p])/2]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := newFakeCache(t, "")
			tc.break_(bad)
			good := newFakeCache(t, "")
			good.addStorePath(nix.Zstandard, "")
			fsys := newTestFS(t, []*fakeCache{bad, good})
			if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
				t.Errorf("bin/hello = %q, want %q", got, testHello)
			}
		})
	}
}

func TestStopsAtFirstCache(t *testing.T) {
	first := newFakeCache(t, "")
	first.addStorePath(nix.XZ, "")
	second := newFakeCache(t, "")
	second.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{first, second})
	readFile(t, fsys, testStorePath+"/bin/hello")
	if n := second.hitCount("/" + testDigest + ".narinfo"); n != 0 {
		t.Errorf("second cache was asked for the narinfo %d times after the first served it", n)
	}
}

func TestCacheWithPathPrefix(t *testing.T) {
	cache := newFakeCache(t, "/some/prefix")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache}) // URL has no trailing slash
	if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q, want %q", got, testHello)
	}
}

func TestStoreDirectory(t *testing.T) {
	ctx := context.Background()
	cache := newFakeCache(t, "")
	cache.responses["/nix-cache-info"] = []byte("StoreDir: /custom/store\n")
	fsys := newTestFS(t, []*fakeCache{cache})
	dir, err := fsys.StoreDirectory(ctx)
	if err != nil || dir != "/custom/store" {
		t.Errorf("StoreDirectory() = %q, %v; want /custom/store", dir, err)
	}
	fixed := newTestFS(t, []*fakeCache{cache}, WithStoreDirectory("/other/store"))
	if dir, _ := fixed.StoreDirectory(ctx); dir != "/other/store" {
		t.Errorf("StoreDirectory() with WithStoreDirectory = %q, want /other/store", dir)
	}
	if n := cache.hitCount("/nix-cache-info"); n != 1 {
		t.Errorf("nix-cache-info fetched %d times, want 1", n)
	}
	// The cache is for another store, so it is skipped, not treated as empty.
	cache.addStorePath(nix.XZ, "")
	if _, err := fixed.Open("/other/store/" + testDigest + "-hello"); err == nil || errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "is for store /custom/store") {
		t.Errorf("Open from a cache for another store: error = %v, want a store mismatch", err)
	}

	// A cache with no nix-cache-info serves the default store.
	bare := newFakeCache(t, "")
	delete(bare.responses, "/nix-cache-info")
	if dir, err := newTestFS(t, []*fakeCache{bare}).StoreDirectory(ctx); err != nil || dir != "/nix/store" {
		t.Errorf("StoreDirectory() without nix-cache-info = %q, %v; want /nix/store", dir, err)
	}

	// A failure isn't remembered, and later caches are tried.
	broken := newFakeCache(t, "")
	broken.statuses["/nix-cache-info"] = http.StatusInternalServerError
	brokenFS := newTestFS(t, []*fakeCache{broken})
	if _, err := brokenFS.Open(testStorePath); err == nil {
		t.Error("Open succeeded with an unreadable nix-cache-info")
	}
	delete(broken.statuses, "/nix-cache-info")
	if _, err := brokenFS.StoreDirectory(ctx); err != nil {
		t.Errorf("StoreDirectory() after the cache recovered: %v", err)
	}
	broken.statuses["/nix-cache-info"] = http.StatusInternalServerError
	good := newFakeCache(t, "")
	good.addStorePath(nix.XZ, "")
	if got := readFile(t, newTestFS(t, []*fakeCache{broken, good}), testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello via the second cache = %q", got)
	}
}

func TestReadOnly(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})
	if _, err := fsys.Create(testStorePath + "/new"); !errors.Is(err, syscall.EROFS) {
		t.Errorf("Create error = %v, want EROFS", err)
	}
	if _, err := fsys.OpenFile(testStorePath+"/bin/hello", os.O_RDWR, 0); !errors.Is(err, syscall.EROFS) {
		t.Errorf("OpenFile(O_RDWR) error = %v, want EROFS", err)
	}
	if err := fsys.Remove(testStorePath); !errors.Is(err, syscall.EROFS) {
		t.Errorf("Remove error = %v, want EROFS", err)
	}
	f, err := fsys.Open(testStorePath + "/bin/hello")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write([]byte("x")); !errors.Is(err, syscall.EROFS) {
		t.Errorf("Write error = %v, want EROFS", err)
	}
}

func TestNetrc(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	cache.auth = [2]string{"user", "secret"}

	if _, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath); err == nil {
		t.Error("Open succeeded without credentials")
	}

	netrc := "machine " + cache.url().Hostname() + " login user password secret\n"
	fsys := newTestFS(t, []*fakeCache{cache}, WithNetrc(netrc))
	if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q, want %q", got, testHello)
	}

	netrcFile := filepath.Join(t.TempDir(), "netrc")
	if err := os.WriteFile(netrcFile, []byte(netrc), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys = newTestFS(t, []*fakeCache{cache}, WithNetrcFile(netrcFile))
	readFile(t, fsys, testStorePath+"/bin/hello")

	if _, err := New([]*url.URL{cache.url()}, WithNetrcFile(filepath.Join(t.TempDir(), "missing"))); err == nil {
		t.Error("New succeeded with a missing netrc file")
	}
}

func TestNewRejectsBadArguments(t *testing.T) {
	if _, err := New(nil); err == nil {
		t.Error("New(nil) succeeded")
	}
	if _, err := New([]*url.URL{nil}); err == nil {
		t.Error("New with a nil URL succeeded")
	}
	if _, err := New([]*url.URL{{Scheme: "http", Host: "x"}}, WithStoreDirectory("relative")); err == nil {
		t.Error("New with a relative store directory succeeded")
	}
}
