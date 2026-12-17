package cachefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"strings"

	"github.com/mholt/archives"
	nix "github.com/wrouesnel/go-nix"
	"github.com/wrouesnel/go-nix/nar"
)

// narInfo is a checked narinfo file and the cache that served it.
type narInfo struct {
	cache *binaryCache
	info  *nix.NARInfo
	// raw is the narinfo file exactly as the cache served it.
	raw []byte
}

// lookupError is the failure of a lookup across all caches. It matches
// fs.ErrNotExist only if every cache said the path doesn't exist: a cache that
// failed for any other reason might have had it.
type lookupError struct {
	errs     []error
	failures []error // the errors that aren't fs.ErrNotExist
}

func (e *lookupError) Error() string { return errors.Join(e.errs...).Error() }

func (e *lookupError) Unwrap() []error {
	if len(e.failures) > 0 {
		return e.failures
	}
	return e.errs
}

// checkNARInfo parses a narinfo for digest from cache c and checks it is for a
// path with that digest in the filesystem's store, signed by a trusted key
// unless verification is off.
func (fsys *FS) checkNARInfo(storeDir nix.StoreDirectory, digest string, raw []byte) (*nix.NARInfo, error) {
	info := new(nix.NARInfo)
	if err := info.UnmarshalText(raw); err != nil {
		return nil, err
	}
	if info.StorePath.Digest() != digest || info.StorePath.Dir() != storeDir {
		return nil, fmt.Errorf("narinfo for %s is for %s", storeDir.Join(digest), info.StorePath)
	}
	if fsys.opts.verifySignatures {
		sigs, err := info.VerifiedSignatures(fsys.opts.trustedKeys)
		if err != nil {
			return nil, err
		}
		if len(sigs) == 0 {
			return nil, fmt.Errorf("narinfo for %s has no signature by a trusted key", info.StorePath)
		}
	}
	return info, nil
}

// fetchNARInfo gets the narinfo for digest from cache c: from the persistent
// store if it has it, or else from the cache.
func (fsys *FS) fetchNARInfo(ctx context.Context, c *binaryCache, storeDir nix.StoreDirectory, digest string) (*narInfo, error) {
	info, err := fsys.cacheInfo(ctx, c)
	if err != nil {
		return nil, err
	}
	if info.StoreDirectory != storeDir {
		return nil, fmt.Errorf("cache %s is for store %s, not %s", c.url.Redacted(), info.StoreDirectory, storeDir)
	}

	if fsys.store != nil {
		if raw, err := fsys.store.readNARInfo(c, digest); err == nil {
			if info, err := fsys.checkNARInfo(storeDir, digest, raw); err == nil {
				return &narInfo{cache: c, info: info, raw: raw}, nil
			}
		}
	}

	raw, err := fsys.readSmall(ctx, c, c.url.JoinPath(digest+narinfoSuffix))
	if err != nil {
		return nil, err
	}
	ni, err := fsys.checkNARInfo(storeDir, digest, raw)
	if err != nil {
		return nil, err
	}
	fsys.storeNARInfo(ctx, c, digest, raw)
	return &narInfo{cache: c, info: ni, raw: raw}, nil
}

func decompressor(compression nix.CompressionType) (archives.Decompressor, error) {
	switch compression {
	case nix.NoCompression:
		return nil, nil
	case "", nix.Bzip2: // Nix treats a missing Compression as bzip2.
		return archives.Bz2{}, nil
	case nix.Gzip:
		return archives.Gz{}, nil
	case nix.XZ:
		return archives.Xz{}, nil
	case nix.Zstandard:
		return archives.Zstd{}, nil
	case nix.Lzip:
		return archives.Lzip{}, nil
	case nix.LZ4:
		return archives.Lz4{}, nil
	case nix.Brotli:
		return archives.Brotli{}, nil
	default:
		return nil, fmt.Errorf("unsupported NAR compression %q", compression)
	}
}

// fetchNAR returns the NAR a narinfo describes: from the persistent store if
// it has it, or else downloaded and decompressed into a temporary file and
// checked against the narinfo's NarHash and NarSize.
func (fsys *FS) fetchNAR(ctx context.Context, ni *narInfo) (_ narFile, err error) {
	info := ni.info
	if max := fsys.opts.maxNARSize; max > 0 && info.NARSize > max {
		return nil, fmt.Errorf("NAR is %d bytes, more than the limit of %d", info.NARSize, max)
	}
	if fsys.store != nil {
		if f, ok := fsys.store.openNAR(info); ok {
			return f, nil
		}
	}

	narURL, err := url.Parse(info.URL)
	if err != nil {
		return nil, fmt.Errorf("narinfo URL: %w", err)
	}
	dec, err := decompressor(info.Compression)
	if err != nil {
		return nil, err
	}
	// Bound the download: by FileSize when the narinfo gives it, and otherwise
	// generously by NarSize, since compression barely ever expands data.
	limit := info.FileSize
	if limit <= 0 {
		limit = 2*info.NARSize + 1<<20
	}
	body, err := fsys.get(ctx, ni.cache, ni.cache.url.ResolveReference(narURL), limit)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	var narReader io.Reader = body
	if dec != nil {
		rc, err := dec.OpenReader(body)
		if err != nil {
			return nil, fmt.Errorf("decompress NAR: %w", err)
		}
		defer rc.Close()
		narReader = rc
	}

	tmp, err := newTempFile(fsys.opts.tempDir, info.StorePath.Base())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			tmp.Close()
		}
	}()

	// Copy one byte more than NarSize, to notice a NAR that is too big without
	// writing more of it than that.
	hasher := nix.NewHasher(info.NARHash.Type())
	size, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(narReader, info.NARSize+1))
	if err != nil {
		return nil, fmt.Errorf("download NAR: %w", err)
	}
	if size != info.NARSize {
		return nil, fmt.Errorf("NAR is %s bytes, narinfo says %d", sizeDescription(size, info.NARSize), info.NARSize)
	}
	if got := hasher.SumHash(); !got.Equal(info.NARHash) {
		return nil, fmt.Errorf("NAR hash is %v, narinfo says %v", got, info.NARHash)
	}
	fsys.storeNAR(ctx, info, tmp)
	return tmp, nil
}

func sizeDescription(got, want int64) string {
	if got > want {
		return fmt.Sprintf("more than %d", want)
	}
	return fmt.Sprint(got)
}

// lookup finds the narinfo for digest in storeDir in the caches, in order. If want is set,
// the narinfo must be for that path. If withNAR is true it also fetches the
// NAR, moving on to the next cache if that fails.
func (fsys *FS) lookup(ctx context.Context, storeDir nix.StoreDirectory, digest string, want nix.StorePath, withNAR bool) (*narInfo, narFile, error) {
	lerr := &lookupError{}
	for _, c := range fsys.caches {
		ni, err := fsys.fetchNARInfo(ctx, c, storeDir, digest)
		if err == nil && want != "" && ni.info.StorePath != want {
			// Same digest, different name: the path asked for doesn't exist.
			err = fmt.Errorf("narinfo is for %s: %w", ni.info.StorePath, fs.ErrNotExist)
		}
		var f narFile
		if err == nil && withNAR {
			f, err = fsys.fetchNAR(ctx, ni)
		}
		if err == nil {
			return ni, f, nil
		}
		err = fmt.Errorf("%s: %w", c.url.Redacted(), err)
		// A cache that doesn't have the path is routine; any other failure
		// (a server error, a bad signature, a corrupt NAR) is worth a warning.
		level := slog.LevelDebug
		if !errors.Is(err, fs.ErrNotExist) {
			level = slog.LevelWarn
			lerr.failures = append(lerr.failures, err)
		}
		fsys.logger.Log(ctx, level, "cache lookup failed", "cache", c.url.Redacted(), "digest", digest, "error", err)
		lerr.errs = append(lerr.errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	return nil, nil, lerr
}

// fetchOpenNAR fetches the NAR for storePath and lists it.
func (fsys *FS) fetchOpenNAR(ctx context.Context, storePath nix.StorePath) (_ *openNAR, err error) {
	ni, f, err := fsys.lookup(ctx, storePath.Dir(), storePath.Digest(), storePath, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			f.Close()
		}
	}()
	// fetchNAR checked that the NAR is NARSize bytes.
	size := ni.info.NARSize
	listing, err := nar.List(io.NewSectionReader(f, 0, size))
	if err != nil {
		return nil, fmt.Errorf("list NAR: %w", err)
	}
	return &openNAR{storePath: storePath, file: f, listing: listing, size: size}, nil
}

// isNARInfoDigestName reports whether base is <digest>.narinfo.
func isNARInfoDigestName(base string) (string, bool) {
	digest, ok := strings.CutSuffix(base, narinfoSuffix)
	if !ok || len(digest) != 32 {
		return "", false
	}
	for _, r := range digest {
		if !strings.ContainsRune("0123456789abcdfghijklmnpqrsvwxyz", r) {
			return "", false
		}
	}
	return digest, true
}
