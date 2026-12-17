package cachefs

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/url"
	"os"
	"path"
	"testing"

	"github.com/wrouesnel/go-nix/derivation"
)

// These tests read from cache.nixos.org. They run only when
// CACHEFS_NETWORK_TESTS is set, so the default test run needs no network.

const (
	publicStorePath = "/nix/store/2kgif7n5hi16qhkrnjnv5swnq9aq3qhj-gcc-14-20241116-libgcc"
	publicDrvPath   = "/nix/store/ci1f3qvj2i3bgr2wibfxl52cfw0wfks6-gcc-14-20241116.drv"
)

func newNetworkFS(t *testing.T) *FS {
	t.Helper()
	if os.Getenv("CACHEFS_NETWORK_TESTS") == "" {
		t.Skip("set CACHEFS_NETWORK_TESTS=1 to run tests against cache.nixos.org")
	}
	cache, err := url.Parse("https://cache.nixos.org/")
	if err != nil {
		t.Fatal(err)
	}
	fsys, err := New([]*url.URL{cache})
	if err != nil {
		t.Fatal(err)
	}
	return fsys
}

func sha256File(t *testing.T, fsys *FS, name string) string {
	t.Helper()
	f, err := fsys.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestNetworkReadFile(t *testing.T) {
	fsys := newNetworkFS(t)
	const want = "75cd8476ad40708ee23b40866dd6c56f43d11475c8e2e659cb5ce88e588e43c7"
	if got := sha256File(t, fsys, path.Join(publicStorePath, "lib/libgcc_s.so.1")); got != want {
		t.Errorf("sha256 = %s, want %s", got, want)
	}
}

func TestNetworkReadDerivation(t *testing.T) {
	fsys := newNetworkFS(t)
	const want = "6d2e0fccc627c62797f094eba9831e1d61918a08c2a2929f1c5502553f21c59f"
	if got := sha256File(t, fsys, publicDrvPath); got != want {
		t.Errorf("sha256 = %s, want %s", got, want)
	}
	f, err := fsys.Open(publicDrvPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := derivation.ReadDerivation(f); err != nil {
		t.Errorf("parse derivation: %v", err)
	}
}

func TestNetworkReadNARInfo(t *testing.T) {
	fsys := newNetworkFS(t)
	f, err := fsys.Open(publicStorePath + ".narinfo")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.ReadAll(f); err != nil {
		t.Fatal(err)
	}
}
