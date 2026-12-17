package cachefs

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
)

const (
	libDigest    = "0c0ma1zj0rmf5z3n0v6cbzyk9ws81mfv"
	libStorePath = "/nix/store/" + libDigest + "-lib"
	envDigest    = "1a1jq8nhcl7b5xg4j1j3xa4fqhbbs6wp"
	envStorePath = "/nix/store/" + envDigest + "-env"
)

// linkedCache serves three store objects:
//
//	lib: lib/libfoo.so ("foo library")
//	env: a symlink farm, as buildEnv makes:
//	  lib/libfoo.so -> /nix/store/...-lib/lib/libfoo.so  (absolute, another object)
//	  lib/rel.so    -> ../../<lib object>/lib/libfoo.so  (relative, leaving the object)
//	  lib/dir       -> /nix/store/...-lib/lib            (a directory)
//	  loop          -> loop
//	  outside       -> /etc/passwd
//	  dangling      -> /nix/store/...-lib/missing
//	link-root: a store object that is itself a symlink to lib.
func linkedCache(t *testing.T) *fakeCache {
	cache := newFakeCache(t, "")
	cache.addNARAt(libStorePath, buildNARFrom(t,
		narEntry{"", fs.ModeDir, ""},
		narEntry{"lib", fs.ModeDir, ""},
		narEntry{"lib/libfoo.so", 0o444, "foo library"},
	), nix.XZ, "")
	cache.addNARAt(envStorePath, buildNARFrom(t,
		narEntry{"", fs.ModeDir, ""},
		narEntry{"dangling", fs.ModeSymlink, libStorePath + "/missing"},
		narEntry{"lib", fs.ModeDir, ""},
		narEntry{"lib/dir", fs.ModeSymlink, libStorePath + "/lib"},
		narEntry{"lib/libfoo.so", fs.ModeSymlink, libStorePath + "/lib/libfoo.so"},
		narEntry{"lib/rel.so", fs.ModeSymlink, "../../" + libDigest + "-lib/lib/libfoo.so"},
		narEntry{"loop", fs.ModeSymlink, "loop"},
		narEntry{"outside", fs.ModeSymlink, "/etc/passwd"},
	), nix.XZ, "")
	cache.addNARAt("/nix/store/2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b-link-root",
		buildNARFrom(t, narEntry{"", fs.ModeSymlink, libDigest + "-lib"}), nix.XZ, "")
	return cache
}

func TestSymlinksAcrossStoreObjects(t *testing.T) {
	fsys := newTestFS(t, []*fakeCache{linkedCache(t)})
	for _, name := range []string{
		envStorePath + "/lib/libfoo.so",
		envStorePath + "/lib/rel.so",
		envStorePath + "/lib/dir/libfoo.so",
		"/nix/store/2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b-link-root/lib/libfoo.so",
	} {
		if got := readFile(t, fsys, name); got != "foo library" {
			t.Errorf("%s = %q", name, got)
		}
	}
	info, err := fsys.Stat(envStorePath + "/lib/libfoo.so")
	if err != nil || info.Name() != "libfoo.so" || info.Mode().Type() != 0 {
		t.Errorf("Stat through a symlink = %v, %v", info, err)
	}

	for name, want := range map[string]error{
		envStorePath + "/loop":     syscall.ELOOP,
		envStorePath + "/outside":  fs.ErrNotExist,
		envStorePath + "/dangling": fs.ErrNotExist,
	} {
		if _, err := fsys.Open(name); !errors.Is(err, want) {
			t.Errorf("Open(%s) error = %v, want %v", name, err, want)
		}
	}

	// Walking the symlink farm doesn't follow or trip over its links.
	var walked []string
	err = afero.Walk(fsys, envStorePath, func(p string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		walked = append(walked, p[len(envStorePath):])
		return nil
	})
	want := []string{"", "/dangling", "/lib", "/lib/dir", "/lib/libfoo.so", "/lib/rel.so", "/loop", "/outside"}
	if err != nil || !slices.Equal(walked, want) {
		t.Errorf("Walk = %v, %v; want %v", walked, err, want)
	}
}

func TestLstatAndReadlink(t *testing.T) {
	fsys := newTestFS(t, []*fakeCache{linkedCache(t)})
	info, ok, err := fsys.LstatIfPossible(envStorePath + "/lib/libfoo.so")
	if !ok || err != nil || info.Mode().Type() != fs.ModeSymlink || info.Name() != "libfoo.so" {
		t.Errorf("Lstat = %v, %v, %v; want a symlink named libfoo.so", info, ok, err)
	}
	// Lstat follows symlinks before the last element.
	info, _, err = fsys.LstatIfPossible(envStorePath + "/lib/dir/libfoo.so")
	if err != nil || info.Mode().Type() != 0 {
		t.Errorf("Lstat through a directory link = %v, %v", info, err)
	}
	if _, _, err := fsys.LstatIfPossible(envStorePath + "/nothing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Lstat(missing) error = %v", err)
	}

	target, err := fsys.ReadlinkIfPossible(envStorePath + "/lib/rel.so")
	if err != nil || target != "../../"+libDigest+"-lib/lib/libfoo.so" {
		t.Errorf("Readlink = %q, %v", target, err)
	}
	if _, err := fsys.ReadlinkIfPossible(libStorePath + "/lib/libfoo.so"); !errors.Is(err, syscall.EINVAL) {
		t.Errorf("Readlink of a file: error = %v, want EINVAL", err)
	}
	if _, err := fsys.ReadlinkIfPossible(envStorePath + "/nothing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Readlink(missing) error = %v", err)
	}
	if _, err := fsys.ReadlinkIfPossible(libStorePath + ".narinfo"); !errors.Is(err, syscall.EINVAL) {
		t.Errorf("Readlink of a narinfo: error = %v, want EINVAL", err)
	}
	if fsys.nars.idle.Len() != len(fsys.nars.entries) {
		t.Error("a NAR is still referenced after Lstat and Readlink")
	}
}

func TestStatNames(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})
	info, err := fsys.Stat(testStorePath)
	if err != nil || info.Name() != testDigest+"-hello" || !info.IsDir() {
		t.Errorf("Stat(store object) = %v, %v", info, err)
	}
	f, err := fsys.Open(testStorePath + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || info.Name() != testDigest+"-hello" {
		t.Errorf("File.Stat of a store object = %v, %v", info, err)
	}
	if _, err := fsys.Open(testStorePath + "/bin/hello/"); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("Open(file/) error = %v, want ENOTDIR", err)
	}
	if _, err := fsys.Open(testStorePath + "/bin/hello/x"); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("Open(file/x) error = %v, want ENOTDIR", err)
	}
}

func TestNARInfoNames(t *testing.T) {
	cache := newFakeCache(t, "")
	raw := cache.addStorePath(nix.XZ, "")
	// A store object whose name really ends in .narinfo.
	odd := "/nix/store/3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c-odd.narinfo"
	cache.addNARAt(odd, buildNARFrom(t, narEntry{"", 0o444, "not a narinfo"}), nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})

	for _, name := range []string{"/nix/store/" + testDigest + ".narinfo", testStorePath + ".narinfo"} {
		if got := readFile(t, fsys, name); got != string(raw) {
			t.Errorf("%s = %q", name, got)
		}
		info, err := fsys.Stat(name)
		if err != nil || info.Size() != int64(len(raw)) {
			t.Errorf("Stat(%s) = %v, %v", name, info, err)
		}
	}
	if got := readFile(t, fsys, odd); got != "not a narinfo" {
		t.Errorf("store object named .narinfo = %q", got)
	}
	if _, err := fsys.Open("/nix/store/0000000000000000000000000000000a.narinfo"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(missing narinfo) error = %v", err)
	}
	// <digest>-wrong.narinfo is neither the object nor its narinfo.
	if _, err := fsys.Open("/nix/store/" + testDigest + "-wrong.narinfo"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(wrong-name narinfo) error = %v", err)
	}
	for _, base := range []string{"x.narinfo", "0000000000000000000000000000000e.narinfo", testDigest + ".nar"} {
		if _, ok := isNARInfoDigestName(base); ok {
			t.Errorf("isNARInfoDigestName(%q) accepted it", base)
		}
	}
}

func TestIOFSAndHTTP(t *testing.T) {
	cache := newFakeCache(t, "")
	cache.addStorePath(nix.XZ, "")
	fsys := newTestFS(t, []*fakeCache{cache})
	iofs := afero.NewIOFS(fsys)
	rel := testStorePath[1:]
	data, err := fs.ReadFile(iofs, rel+"/bin/hello")
	if err != nil || string(data) != testHello {
		t.Errorf("fs.ReadFile = %q, %v", data, err)
	}
	sub, err := fs.Sub(iofs, rel)
	if err != nil {
		t.Fatal(err)
	}
	if err := fstest.TestFS(sub, "bin/hello", "share/doc.txt", "lib"); err != nil {
		t.Error(err)
	}

	srv := httptest.NewServer(http.FileServer(afero.NewHttpFs(fsys)))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + testStorePath + "/lib/doc.txt")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET through a symlink: %s", resp.Status)
	}
}
