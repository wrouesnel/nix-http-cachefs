package cachefs

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"testing"

	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
	"github.com/wrouesnel/go-nix/nar"
)

// benchNAR returns a NAR with one large file (lib/big, size bytes of partly
// compressible data) and many small files (share/f0000 ... ).
func benchNAR(b *testing.B, size, small int) []byte {
	b.Helper()
	rng := rand.New(rand.NewPCG(1, 2))
	big := make([]byte, size)
	for i := range big {
		big[i] = byte(rng.IntN(16)) // compressible, not trivially
	}
	var buf bytes.Buffer
	nw := nar.NewWriter(&buf)
	must := func(err error) {
		if err != nil {
			b.Fatal(err)
		}
	}
	must(nw.WriteHeader(&nar.Header{Mode: fs.ModeDir}))
	must(nw.WriteHeader(&nar.Header{Path: "lib", Mode: fs.ModeDir}))
	must(nw.WriteHeader(&nar.Header{Path: "lib/big", Mode: 0o444, Size: int64(len(big))}))
	_, err := nw.Write(big)
	must(err)
	must(nw.WriteHeader(&nar.Header{Path: "share", Mode: fs.ModeDir}))
	for i := range small {
		content := fmt.Sprintf("file %d\n", i)
		must(nw.WriteHeader(&nar.Header{Path: fmt.Sprintf("share/f%04d", i), Mode: 0o444, Size: int64(len(content))}))
		_, err := io.WriteString(nw, content)
		must(err)
	}
	must(nw.Close())
	return buf.Bytes()
}

// benchFS serves a NAR with a 4 MiB file and 2000 small files, compressed
// as given.
func benchFS(b *testing.B, compression nix.CompressionType, opts ...Option) *FS {
	b.Helper()
	cache := newFakeCache(b, "")
	cache.addNAR(benchNARData(b), compression, "")
	return newTestFS(b, []*fakeCache{cache}, opts...)
}

var benchNARCache []byte

func benchNARData(b *testing.B) []byte {
	if benchNARCache == nil {
		benchNARCache = benchNAR(b, 4<<20, 2000)
	}
	return benchNARCache
}

// warmFS is benchFS with the NAR already downloaded.
func warmFS(b *testing.B) *FS {
	fsys := benchFS(b, nix.Zstandard)
	if _, err := fsys.Stat(testStorePath); err != nil {
		b.Fatal(err)
	}
	return fsys
}

// BenchmarkFetch opens a file with no NAR cache, so each iteration downloads,
// decompresses, hashes and lists the whole NAR.
func BenchmarkFetch(b *testing.B) {
	for _, compression := range []nix.CompressionType{nix.NoCompression, nix.XZ, nix.Zstandard, nix.Bzip2, nix.Gzip} {
		b.Run(string(compression), func(b *testing.B) {
			fsys := benchFS(b, compression, WithNARCacheSize(0))
			b.SetBytes(int64(len(benchNARData(b))))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := afero.ReadFile(fsys, testStorePath+"/share/f0001"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkWarmOpenSmallFile opens and reads a small file from a NAR already held.
func BenchmarkWarmOpenSmallFile(b *testing.B) {
	fsys := warmFS(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := afero.ReadFile(fsys, testStorePath+"/share/f0001"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkWarmReadBigFile reads the 4 MiB file from a NAR already held.
func BenchmarkWarmReadBigFile(b *testing.B) {
	fsys := warmFS(b)
	b.SetBytes(4 << 20)
	b.ReportAllocs()
	for b.Loop() {
		f, err := fsys.Open(testStorePath + "/lib/big")
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, f); err != nil {
			b.Fatal(err)
		}
		f.Close()
	}
}

// BenchmarkWarmWalk visits all 2004 entries of a NAR already held.
func BenchmarkWarmWalk(b *testing.B) {
	fsys := warmFS(b)
	b.ReportAllocs()
	for b.Loop() {
		n := 0
		err := afero.Walk(fsys, testStorePath, func(string, fs.FileInfo, error) error {
			n++
			return nil
		})
		if err != nil || n != 2004 {
			b.Fatalf("walked %d, %v", n, err)
		}
	}
}

// BenchmarkReadNARInfo reads a narinfo file.
func BenchmarkReadNARInfo(b *testing.B) {
	fsys := benchFS(b, nix.Zstandard)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := afero.ReadFile(fsys, testStorePath+".narinfo"); err != nil {
			b.Fatal(err)
		}
	}
}
