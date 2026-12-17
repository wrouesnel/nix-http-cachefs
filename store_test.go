package cachefs

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
)

func TestPersistentCacheReuse(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	store := afero.NewMemMapFs()
	narinfoPath := "/" + testDigest + ".narinfo"

	// Two filesystems, as two processes would be, share the store.
	for i := range 2 {
		fsys := newTestFS(t, []*fakeCache{cache}, WithPersistentCache(store))
		if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
			t.Errorf("run %d: bin/hello = %q", i, got)
		}
	}
	for _, p := range []string{narinfoPath, cache.narPath()} {
		if n := cache.hitCount(p); n != 1 {
			t.Errorf("%s fetched %d times, want 1", p, n)
		}
	}
	assertNoTempFiles(t, store)

	// Paths no cache has are never stored.
	missing := "/nix/store/0000000000000000000000000000000a-missing"
	fsys := newTestFS(t, []*fakeCache{cache}, WithPersistentCache(store))
	for range 2 {
		if _, err := fsys.Open(missing); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Open(missing) error = %v", err)
		}
	}
	if n := cache.hitCount("/0000000000000000000000000000000a.narinfo"); n != 2 {
		t.Errorf("missing narinfo fetched %d times, want 2", n)
	}
}

func TestPersistentCacheStoresOnlyVerifiedData(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.NoCompression, "")
	good := bytes.Clone(cache.responses[cache.narPath()])
	corrupt := bytes.Clone(good)
	corrupt[len(corrupt)-20] ^= 0xff
	cache.responses[cache.narPath()] = corrupt
	store := afero.NewMemMapFs()

	if _, err := newTestFS(t, []*fakeCache{cache}, WithPersistentCache(store)).Open(testStorePath); err == nil {
		t.Fatal("Open of a corrupt NAR succeeded")
	}
	if entries, _ := afero.ReadDir(store, "/nar"); len(entries) != 0 {
		t.Errorf("a corrupt NAR was stored: %v", entries)
	}
	// Once the cache is fixed, a new filesystem on the same store works.
	cache.responses[cache.narPath()] = good
	if got := readFile(t, newTestFS(t, []*fakeCache{cache}, WithPersistentCache(store)), testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q", got)
	}
}

func TestPersistentCacheIgnoresBadEntries(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	store := afero.NewMemMapFs()
	readFile(t, newTestFS(t, []*fakeCache{cache}, WithPersistentCache(store)), testStorePath+"/bin/hello")

	var narinfoKeyPath, narKeyPath string
	_ = afero.Walk(store, "/", func(p string, info fs.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			if strings.HasSuffix(p, ".narinfo") {
				narinfoKeyPath = p
			} else {
				narKeyPath = p
			}
		}
		return nil
	})
	// A truncated NAR and a narinfo whose signature no longer verifies (its
	// NarSize changed) are both ignored and fetched again.
	if err := afero.WriteFile(store, narKeyPath, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, _ := afero.ReadFile(store, narinfoKeyPath)
	if err := afero.WriteFile(store, narinfoKeyPath, replaceField(raw, "NarSize", "5"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, newTestFS(t, []*fakeCache{cache}, WithPersistentCache(store)), testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q", got)
	}
	if n := cache.hitCount(cache.narPath()); n != 2 {
		t.Errorf("NAR fetched %d times, want 2", n)
	}
	if n := cache.hitCount("/" + testDigest + ".narinfo"); n != 2 {
		t.Errorf("narinfo fetched %d times, want 2", n)
	}
}

func TestPersistentCacheKeysByOrigin(t *testing.T) {
	a, b := newFakeCache(t, ""), newFakeCache(t, "")
	a.addStorePath(nix.XZ, "")
	b.addStorePath(nix.XZ, "")
	store := afero.NewMemMapFs()
	readFile(t, newTestFS(t, []*fakeCache{a}, WithPersistentCache(store)), testStorePath+"/bin/hello")
	readFile(t, newTestFS(t, []*fakeCache{b}, WithPersistentCache(store)), testStorePath+"/bin/hello")
	// Each cache's narinfo is fetched from it; the NAR, verified against
	// the narinfo's hash, is shared.
	if a.hitCount("/"+testDigest+".narinfo") != 1 || b.hitCount("/"+testDigest+".narinfo") != 1 {
		t.Error("a narinfo stored for one cache was used for another")
	}
	if b.hitCount(b.narPath()) != 0 {
		t.Error("the stored NAR wasn't shared")
	}
	dirs, _ := afero.ReadDir(store, "/narinfo")
	if len(dirs) != 2 {
		t.Errorf("narinfo directories %v, want one per cache", dirs)
	}
}

func TestPersistentCacheFailuresAreNotFatal(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	h := &recordingHandler{}
	fsys := newTestFS(t, []*fakeCache{cache},
		WithPersistentCache(afero.NewReadOnlyFs(afero.NewMemMapFs())), WithLogger(slog.New(h)))
	if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
		t.Errorf("bin/hello = %q", got)
	}
	if h.count(slog.LevelWarn, "persistent cache: could not store narinfo") != 1 ||
		h.count(slog.LevelWarn, "persistent cache: could not store NAR") != 1 {
		t.Error("store failures weren't logged")
	}

	for name, store := range map[string]*failingFs{
		"temp file": {Fs: afero.NewMemMapFs(), failOpenFile: true},
		"rename":    {Fs: afero.NewMemMapFs(), failRename: true},
		"write":     {Fs: afero.NewMemMapFs(), failWrite: true},
	} {
		fsys := newTestFS(t, []*fakeCache{cache}, WithPersistentCache(store))
		if got := readFile(t, fsys, testStorePath+"/bin/hello"); got != testHello {
			t.Errorf("%s failing: bin/hello = %q", name, got)
		}
		store.failOpenFile, store.failRename, store.failWrite = false, false, false
		assertNoTempFiles(t, store)
	}
}

func TestPersistentCacheRemovesStaleTemps(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	store := afero.NewMemMapFs()
	stale, fresh := "/nar/.tmp-stale", "/nar/.tmp-fresh"
	for _, p := range []string{stale, fresh} {
		if err := afero.WriteFile(store, p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := store.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	readFile(t, newTestFS(t, []*fakeCache{cache}, WithPersistentCache(store)), testStorePath+"/bin/hello")
	if ok, _ := afero.Exists(store, stale); ok {
		t.Error("stale temporary file kept")
	}
	if ok, _ := afero.Exists(store, fresh); !ok {
		t.Error("recent temporary file removed: another process may be writing it")
	}
}

func TestNARKeyNeedsSHA256(t *testing.T) {
	if _, ok := narKey(nix.NewHash(nix.SHA1, make([]byte, 20))); ok {
		t.Error("narKey accepted a SHA-1 hash")
	}
	s := &persistentStore{fs: afero.NewMemMapFs()}
	if _, ok := s.openNAR(&nix.NARInfo{NARHash: nix.NewHash(nix.SHA1, make([]byte, 20))}); ok {
		t.Error("openNAR accepted a SHA-1 hash")
	}
	fsys := &FS{store: s}
	fsys.storeNAR(t.Context(), &nix.NARInfo{NARHash: nix.NewHash(nix.SHA1, make([]byte, 20))}, nil)
	if entries, _ := afero.ReadDir(s.fs, "/"); len(entries) != 0 {
		t.Errorf("stored a NAR without a SHA-256 key: %v", entries)
	}
}

// failingFs is an afero.Fs whose OpenFile, writes or Rename can be made to fail.
type failingFs struct {
	afero.Fs
	failOpenFile, failRename, failWrite bool
}

func (f *failingFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if f.failOpenFile {
		return nil, errors.New("open failed")
	}
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err == nil && f.failWrite {
		return failingWriteFile{file}, nil
	}
	return file, err
}

func (f *failingFs) Rename(oldname, newname string) error {
	if f.failRename {
		return errors.New("rename failed")
	}
	return f.Fs.Rename(oldname, newname)
}

type failingWriteFile struct{ afero.File }

func (failingWriteFile) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func assertNoTempFiles(t *testing.T, store afero.Fs) {
	t.Helper()
	_ = afero.Walk(store, "/", func(p string, info fs.FileInfo, err error) error {
		if err == nil && strings.HasPrefix(path.Base(p), ".tmp-") {
			t.Errorf("temporary file left in cache: %s", p)
		}
		return nil
	})
}
