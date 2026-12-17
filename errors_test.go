package cachefs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
	"github.com/wrouesnel/go-nix/nar"
)

// roundTripFunc is an http.RoundTripper made from a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// failingBody returns some bytes and then an error.
type failingBody struct{ r io.Reader }

func (b *failingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		return n, errors.New("connection reset")
	}
	return n, err
}
func (b *failingBody) Close() error { return nil }

// failBodyFor serves cache's responses, but makes reading the body of any URL
// whose path ends in suffix fail partway.
func failBodyFor(cache *fakeCache, suffix string) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil || !strings.HasSuffix(r.URL.Path, suffix) {
			return resp, err
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		resp.Body = &failingBody{r: bytes.NewReader(data[:len(data)/2])}
		return resp, nil
	})
}

// recordingHandler is a slog.Handler that keeps records.
type recordingHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r)
	return nil
}
func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordingHandler) count(level slog.Level, msg string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == level && r.Message == msg {
			n++
		}
	}
	return n
}

func TestTransportErrors(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	failing := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("network down")
	})
	fsys := newTestFS(t, []*fakeCache{cache}, WithTransport(failing), WithStoreDirectory("/nix/store"))
	if _, err := fsys.Open(testStorePath); err == nil || !strings.Contains(err.Error(), "network down") {
		t.Errorf("Open error = %v, want the transport's error", err)
	}
}

func TestBodyReadErrors(t *testing.T) {
	for _, suffix := range []string{"nix-cache-info", ".narinfo", ".nar"} {
		t.Run(suffix, func(t *testing.T) {
			cache := newFakeCache(t, "")
			cache.addStorePath(nix.XZ, "")
			fsys := newTestFS(t, []*fakeCache{cache}, WithTransport(failBodyFor(cache, suffix)))
			if _, err := fsys.Open(testStorePath); err == nil || !strings.Contains(err.Error(), "connection reset") {
				t.Errorf("Open error = %v, want the body's read error", err)
			}
		})
	}
}

func TestBadCacheInfo(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.responses["/nix-cache-info"] = []byte("StoreDir: relative/store\n")
	_, err := newTestFS(t, []*fakeCache{cache}).StoreDirectory()
	if err == nil {
		t.Error("StoreDirectory succeeded with a relative StoreDir")
	}
}

func TestBadNARs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modify  func(raw []byte, nar []byte) ([]byte, []byte)
		wantErr string
	}{
		{"unparseable URL", func(raw, n []byte) ([]byte, []byte) {
			return replaceField(raw, "URL", "nar/%zz"), n
		}, "narinfo URL"},
		{"bad xz header", func(raw, n []byte) ([]byte, []byte) {
			return raw, []byte("this is not xz")
		}, "decompress NAR"},
		{"truncated xz", func(raw, n []byte) ([]byte, []byte) {
			return raw, n[:len(n)-30]
		}, "download NAR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newFakeCache(t, "")
			raw := cache.addStorePath(nix.XZ, "")
			narPath := cache.narPath()
			raw, cache.responses[narPath] = tc.modify(raw, cache.responses[narPath])
			cache.responses["/"+testDigest+".narinfo"] = raw
			_, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Open error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func replaceField(raw []byte, field, value string) []byte {
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, field+": ") {
			line = field + ": " + value
		}
		out = append(out, line)
	}
	return []byte(strings.Join(out, "\n"))
}

// TestNotANAR serves bytes that match the narinfo's hash but aren't a NAR.
func TestNotANAR(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.NoCompression, "")
	garbage := []byte("definitely not a NAR archive")
	storePath, _ := nix.ParseStorePath(testStorePath)
	info := &nix.NARInfo{
		StorePath: storePath, URL: "nar/garbage.nar", Compression: nix.NoCompression,
		NARHash: sha256Hash(garbage), NARSize: int64(len(garbage)),
	}
	raw, err := info.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	cache.responses["/"+testDigest+".narinfo"] = raw
	cache.responses["/nar/garbage.nar"] = garbage
	if _, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath); err == nil || !strings.Contains(err.Error(), "list NAR") {
		t.Errorf("Open error = %v, want a NAR listing error", err)
	}
}

func TestNARFSError(t *testing.T) {
	orig := newNARFS
	t.Cleanup(func() { newNARFS = orig })
	newNARFS = func(io.ReaderAt, *nar.Listing) (*nar.FS, error) { return nil, errors.New("bad listing") }

	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	if _, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath); err == nil || !strings.Contains(err.Error(), "read NAR: bad listing") {
		t.Errorf("Open error = %v, want the NAR FS error", err)
	}
}

func TestDecompressorRejectsUnknown(t *testing.T) {
	// go-nix rejects unknown compressions when parsing a narinfo, so this guard
	// only matters if it learns one this package doesn't.
	if _, err := decompressor("future"); err == nil {
		t.Error("decompressor accepted an unknown compression")
	}
	storePath, _ := nix.ParseStorePath(testStorePath)
	fsys := &FS{}
	ni := &narInfo{info: &nix.NARInfo{StorePath: storePath, URL: "nar/x", Compression: "future"}}
	if _, err := fsys.fetchNAR(context.Background(), ni); err == nil {
		t.Error("fetchNAR accepted an unknown compression")
	}
}

func TestTempFileErrors(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	missingDir := filepath.Join(t.TempDir(), "missing")
	if _, err := newTestFS(t, []*fakeCache{cache}, WithTempDir(missingDir)).Open(testStorePath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open with a missing temp dir: error = %v, want fs.ErrNotExist", err)
	}

	orig := removeFile
	t.Cleanup(func() { removeFile = orig })
	var removed string
	removeFile = func(name string) error {
		removed = name
		return errors.New("remove failed")
	}
	tempDir := t.TempDir()
	if _, err := newTestFS(t, []*fakeCache{cache}, WithTempDir(tempDir)).Open(testStorePath); err == nil || !strings.Contains(err.Error(), "delete temporary file") {
		t.Errorf("Open error = %v, want a temporary file error", err)
	}
	removeFile = orig
	if !strings.HasPrefix(removed, tempDir) {
		t.Errorf("temporary file %q not in WithTempDir %q", removed, tempDir)
	}
	_ = os.Remove(removed)
}

func TestNARInfoMissing(t *testing.T) {
	cache := newFakeCache(t, "")
	_, err := newTestFS(t, []*fakeCache{cache}).Open(testStorePath + ".narinfo")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(missing narinfo) error = %v, want fs.ErrNotExist", err)
	}
	if _, err := newTestFS(t, []*fakeCache{cache}).Stat(testStorePath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(missing) error = %v, want fs.ErrNotExist", err)
	}
}

func TestEscapedCachePath(t *testing.T) {
	cache := newFakeCache(t, "/a b")
	cache.addStorePath(nix.XZ, "")
	u, err := url.Parse(cache.server.URL + "/a%20b")
	if err != nil {
		t.Fatal(err)
	}
	u.RawPath = "/a%20b" // force an explicit RawPath, as for paths with escaped slashes
	fsys, err := New([]*url.URL{u})
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q, want %q", got, testHello)
	}
}

func TestLogging(t *testing.T) {
	bad := newFakeCache(t, "")
	bad.addStorePath(nix.XZ, "")
	bad.statuses[bad.narPath()] = http.StatusInternalServerError
	missing := newFakeCache(t, "")
	good := newFakeCache(t, "")
	good.addStorePath(nix.XZ, "")

	h := &recordingHandler{}
	fsys := newTestFS(t, []*fakeCache{bad, missing, good}, WithLogger(slog.New(h)))
	readFile(t, fsys, testStorePath+"/bin/hello")
	if n := h.count(slog.LevelWarn, "cache lookup failed"); n != 1 {
		t.Errorf("%d warnings, want 1 for the cache with a broken NAR", n)
	}
	if n := h.count(slog.LevelDebug, "cache lookup failed"); n != 1 {
		t.Errorf("%d debug lookup failures, want 1 for the cache without the path", n)
	}
	if n := h.count(slog.LevelDebug, "HTTP request"); n == 0 {
		t.Error("no HTTP requests logged")
	}
}

func TestReadOnlyMethods(t *testing.T) {
	fsys := newTestFS(t, []*fakeCache{newFakeCache(t, "")})
	if fsys.Name() != "nix-http-cachefs" {
		t.Errorf("Name() = %q", fsys.Name())
	}
	for name, err := range map[string]error{
		"Mkdir":     fsys.Mkdir(testStorePath, 0o755),
		"MkdirAll":  fsys.MkdirAll(testStorePath, 0o755),
		"RemoveAll": fsys.RemoveAll(testStorePath),
		"Rename":    fsys.Rename(testStorePath, testStorePath+"x"),
		"Chmod":     fsys.Chmod(testStorePath, 0o755),
		"Chown":     fsys.Chown(testStorePath, 0, 0),
		"Chtimes":   fsys.Chtimes(testStorePath, time.Now(), time.Now()),
	} {
		if !errors.Is(err, syscall.EROFS) {
			t.Errorf("%s error = %v, want EROFS", name, err)
		}
	}
}

func TestFileMethods(t *testing.T) {
	cache := newFakeCache(t, "")
	raw := cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})

	dir, err := fsys.Open(testStorePath + "/share")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if _, err := dir.Seek(0, io.SeekStart); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("Seek on a directory: error = %v, want EISDIR", err)
	}
	if _, err := dir.ReadAt(make([]byte, 1), 0); !errors.Is(err, syscall.EISDIR) {
		t.Errorf("ReadAt on a directory: error = %v, want EISDIR", err)
	}
	infos, err := dir.Readdir(-1)
	if err != nil || len(infos) != 1 || infos[0].Name() != "doc.txt" || infos[0].Size() != int64(len(testDoc)) {
		t.Errorf("Readdir = %v, %v; want doc.txt", infos, err)
	}

	f, err := fsys.Open(testStorePath + "/share/doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if pos, err := f.Seek(4, io.SeekStart); err != nil || pos != 4 {
		t.Errorf("Seek = %d, %v; want 4", pos, err)
	}
	if _, err := f.WriteAt([]byte("x"), 0); !errors.Is(err, syscall.EROFS) {
		t.Errorf("WriteAt error = %v, want EROFS", err)
	}
	if _, err := f.WriteString("x"); !errors.Is(err, syscall.EROFS) {
		t.Errorf("WriteString error = %v, want EROFS", err)
	}
	if err := f.Truncate(0); !errors.Is(err, syscall.EROFS) {
		t.Errorf("Truncate error = %v, want EROFS", err)
	}
	if err := f.Sync(); err != nil {
		t.Errorf("Sync error = %v", err)
	}
	if _, err := f.Readdir(-1); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("Readdir on a file: error = %v, want ENOTDIR", err)
	}

	info, err := fsys.Stat(testStorePath + ".narinfo")
	if err != nil {
		t.Fatal(err)
	}
	if info.Name() != testDigest+"-hello.narinfo" || info.Size() != int64(len(raw)) ||
		info.Mode() != 0o444 || info.IsDir() || !info.ModTime().Equal(time.Unix(0, 0)) || info.Sys() != nil {
		t.Errorf("narinfo Stat = %v %d %v %v %v %v", info.Name(), info.Size(), info.Mode(), info.IsDir(), info.ModTime(), info.Sys())
	}
}

// infoErrorDir is a directory whose entries fail to give a FileInfo.
type infoErrorDir struct{ fs.File }

func (infoErrorDir) ReadDir(int) ([]fs.DirEntry, error) { return []fs.DirEntry{infoErrorEntry{}}, nil }

type infoErrorEntry struct{ fs.DirEntry }

func (infoErrorEntry) Info() (fs.FileInfo, error) { return nil, errors.New("entry vanished") }

func TestReaddirInfoError(t *testing.T) {
	f := &file{name: "dir", handle: infoErrorDir{}}
	if _, err := f.Readdir(-1); err == nil || err.Error() != "entry vanished" {
		t.Errorf("Readdir error = %v, want the entry's error", err)
	}
}

func TestNetrcParsing(t *testing.T) {
	n, err := parseNetrc(`# comment line
machine a.example login alice password pa  # trailing comment
machine b.example
	login bob
	account ignored
	password pb
macdef init
	cd /pub
	get file

machine a.example login second password ignored
default login anon password anonpw
default login other password otherpw
`)
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]netrcCredentials{
		"a.example": {"alice", "pa"},
		"b.example": {"bob", "pb"},
		"c.example": {"anon", "anonpw"},
	} {
		if got, ok := n.lookup(host); !ok || got != want {
			t.Errorf("lookup(%s) = %v, %v; want %v", host, got, ok, want)
		}
	}
	if n, _ := parseNetrc("machine x login y password z"); n != nil {
		if _, ok := n.lookup("other"); ok {
			t.Error("lookup found credentials for an unknown host with no default")
		}
	}

	for _, bad := range []string{
		"machine",
		"machine x login",
		"login y password z",
		"password z",
		"machine x frobnicate y",
	} {
		if _, err := parseNetrc(bad); !errors.Is(err, errNetrcSyntax) {
			t.Errorf("parseNetrc(%q) error = %v, want a syntax error", bad, err)
		}
	}
	if _, err := New([]*url.URL{{Scheme: "http", Host: "x"}}, WithNetrc("machine")); err == nil {
		t.Error("New succeeded with bad netrc content")
	}
	badFile := filepath.Join(t.TempDir(), "netrc")
	if err := os.WriteFile(badFile, []byte("machine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New([]*url.URL{{Scheme: "http", Host: "x"}}, WithNetrcFile(badFile)); err == nil {
		t.Error("New succeeded with a bad netrc file")
	}
}

// failingFs is an afero.Fs whose OpenFile or Rename can be made to fail.
type failingFs struct {
	afero.Fs
	failOpenFile, failRename bool
}

func (f *failingFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if f.failOpenFile {
		return nil, errors.New("open failed")
	}
	return f.Fs.OpenFile(name, flag, perm)
}

func (f *failingFs) Rename(oldname, newname string) error {
	if f.failRename {
		return errors.New("rename failed")
	}
	return f.Fs.Rename(oldname, newname)
}

func TestCachingRoundTripperErrors(t *testing.T) {
	cache := newFakeCache(t, "")
	get := func(rt http.RoundTripper, method, p string) (*http.Response, error) {
		req, err := http.NewRequest(method, cache.server.URL+p, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rt.RoundTrip(req)
		if resp != nil {
			resp.Body.Close()
		}
		return resp, err
	}

	t.Run("not GET", func(t *testing.T) {
		store := afero.NewMemMapFs()
		resp, err := get(&CachingRoundTripper{Cache: store}, http.MethodHead, "/nix-cache-info")
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("HEAD = %v, %v", resp, err)
		}
		if exists, _ := afero.Exists(store, cachePath(resp.Request)); exists {
			t.Error("a HEAD response was stored")
		}
	})
	t.Run("read-only cache", func(t *testing.T) {
		rt := &CachingRoundTripper{Cache: afero.NewReadOnlyFs(afero.NewMemMapFs())}
		if _, err := get(rt, http.MethodGet, "/nix-cache-info"); err == nil || !strings.Contains(err.Error(), "persistent cache") {
			t.Errorf("error = %v, want a persistent cache error", err)
		}
	})
	t.Run("temporary file fails", func(t *testing.T) {
		rt := &CachingRoundTripper{Cache: &failingFs{Fs: afero.NewMemMapFs(), failOpenFile: true}}
		if _, err := get(rt, http.MethodGet, "/nix-cache-info"); err == nil || !strings.Contains(err.Error(), "open failed") {
			t.Errorf("error = %v, want the open error", err)
		}
	})
	t.Run("rename fails", func(t *testing.T) {
		store := &failingFs{Fs: afero.NewMemMapFs(), failRename: true}
		rt := &CachingRoundTripper{Cache: store}
		if _, err := get(rt, http.MethodGet, "/nix-cache-info"); err == nil || !strings.Contains(err.Error(), "rename failed") {
			t.Errorf("error = %v, want the rename error", err)
		}
		assertNoTempFiles(t, store)
	})
	t.Run("body fails", func(t *testing.T) {
		store := afero.NewMemMapFs()
		rt := &CachingRoundTripper{Cache: store, Next: failBodyFor(cache, "nix-cache-info")}
		if _, err := get(rt, http.MethodGet, "/nix-cache-info"); err == nil || !strings.Contains(err.Error(), "connection reset") {
			t.Errorf("error = %v, want the body's error", err)
		}
		assertNoTempFiles(t, store)
	})
	t.Run("directory at the key", func(t *testing.T) {
		// MemMapFs lets a rename replace a directory; real filesystems don't.
		store := afero.NewBasePathFs(afero.NewOsFs(), t.TempDir())
		cache.responses["/dir/file"] = []byte("x")
		cache.responses["/dir"] = []byte("y")
		rt := &CachingRoundTripper{Cache: store}
		if _, err := get(rt, http.MethodGet, "/dir/file"); err != nil {
			t.Fatal(err)
		}
		// /dir is a directory in the cache, so it can be neither served nor stored.
		if _, err := get(rt, http.MethodGet, "/dir"); err == nil {
			t.Error("storing over a directory succeeded")
		}
		if n := cache.hitCount("/dir"); n != 1 {
			t.Errorf("/dir fetched %d times, want 1", n)
		}
	})
}

func assertNoTempFiles(t *testing.T, store afero.Fs) {
	t.Helper()
	_ = afero.Walk(store, "/", func(p string, info fs.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			t.Errorf("file left in cache: %s", p)
		}
		return nil
	})
}
