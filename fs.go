// Package cachefs is a read-only [afero.Fs] over one or more Nix HTTP binary
// caches. Store paths are read as if the cache were a local Nix store: opening
// /nix/store/<hash>-<name>/bin/foo downloads that store object's NAR and reads
// bin/foo from it.
package cachefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mholt/archives"
	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
	"github.com/wrouesnel/go-nix/nar"
)

const narinfoSuffix = ".narinfo"

// FS is a read-only filesystem over Nix HTTP binary caches. Create one with [New].
// It is safe for concurrent use.
type FS struct {
	caches []*url.URL
	opts   options
	client *http.Client
	logger *slog.Logger

	storeDirOnce sync.Once
	storeDir     nix.StoreDirectory
	storeDirErr  error

	nars *narCache
}

var _ afero.Fs = (*FS)(nil)

// New returns a filesystem that reads store paths from the given caches. Each
// store object is looked up in the caches in order, and the first cache that
// serves it intact is used.
//
// Unless [WithStoreDirectory] is given, the store directory is read from the
// first cache's nix-cache-info file when it is first needed.
func New(caches []*url.URL, opts ...Option) (*FS, error) {
	if len(caches) == 0 {
		return nil, errors.New("cachefs: at least one cache URL is required")
	}
	cacheURLs := make([]*url.URL, len(caches))
	for i, cache := range caches {
		if cache == nil {
			return nil, fmt.Errorf("cachefs: cache URL %d is nil", i)
		}
		// NAR URLs in a narinfo are relative to the cache root, so the root
		// must end in a slash for url.ResolveReference to keep its path.
		withSlash := *cache
		if !strings.HasSuffix(withSlash.Path, "/") {
			withSlash.Path += "/"
			if withSlash.RawPath != "" {
				withSlash.RawPath += "/"
			}
		}
		cacheURLs[i] = &withSlash
	}

	fsys := &FS{caches: cacheURLs}
	fsys.opts.narCacheSize = DefaultNARCacheSize
	for _, opt := range opts {
		if err := opt(&fsys.opts); err != nil {
			return nil, fmt.Errorf("cachefs: %w", err)
		}
	}

	fsys.nars = newNARCache(fsys.opts.narCacheSize)
	fsys.logger = fsys.opts.logger
	if fsys.logger == nil {
		fsys.logger = slog.New(slog.DiscardHandler)
	}

	transport := fsys.opts.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if fsys.opts.cache != nil {
		transport = &CachingRoundTripper{Cache: fsys.opts.cache, Next: transport}
	}
	fsys.client = &http.Client{Transport: transport}

	if fsys.opts.storeDirectory != "" {
		fsys.storeDirOnce.Do(func() { fsys.storeDir = fsys.opts.storeDirectory })
	}
	return fsys, nil
}

// statusError is returned for an HTTP response other than 200.
type statusError struct {
	url    string
	status string
	code   int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("GET %s: %s", e.url, e.status)
}

// Is makes a 404 or 410 match fs.ErrNotExist.
func (e *statusError) Is(target error) bool {
	return target == fs.ErrNotExist && (e.code == http.StatusNotFound || e.code == http.StatusGone)
}

// get fetches a URL and returns its body if the response is 200.
func (fsys *FS) get(ctx context.Context, u *url.URL) (io.ReadCloser, error) {
	fsys.logger.DebugContext(ctx, "HTTP request", "method", http.MethodGet, "url", u.Redacted())
	req := (&http.Request{
		Method: http.MethodGet,
		URL:    u,
		Header: make(http.Header),
		Host:   u.Host,
	}).WithContext(ctx)
	if fsys.opts.netrc != nil {
		if creds, ok := fsys.opts.netrc.lookup(u.Hostname()); ok {
			req.SetBasicAuth(creds.login, creds.password)
		}
	}
	resp, err := fsys.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &statusError{url: u.Redacted(), status: resp.Status, code: resp.StatusCode}
	}
	return resp.Body, nil
}

// StoreDirectory returns the store directory the filesystem serves, such as
// /nix/store. Unless [WithStoreDirectory] was given, the first call reads it
// from the first cache's nix-cache-info file; an error is remembered.
func (fsys *FS) StoreDirectory() (nix.StoreDirectory, error) {
	fsys.storeDirOnce.Do(func() {
		fsys.storeDir, fsys.storeDirErr = fsys.fetchStoreDir(context.Background())
	})
	return fsys.storeDir, fsys.storeDirErr
}

func (fsys *FS) fetchStoreDir(ctx context.Context) (nix.StoreDirectory, error) {
	body, err := fsys.get(ctx, fsys.caches[0].JoinPath(nix.CacheInfoName))
	if err != nil {
		return "", fmt.Errorf("read store directory: %w", err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		return "", fmt.Errorf("read store directory: %w", err)
	}
	var info nix.CacheInfo
	if err := info.UnmarshalText(data); err != nil {
		return "", fmt.Errorf("read store directory: %w", err)
	}
	return info.StoreDirectory, nil
}

// narInfo is a narinfo file and the cache that served it.
type narInfo struct {
	cache *url.URL
	info  *nix.NARInfo
	// raw is the narinfo file exactly as the cache served it.
	raw []byte
}

// fetchNARInfo fetches and checks the narinfo for storePath from one cache.
func (fsys *FS) fetchNARInfo(ctx context.Context, cache *url.URL, storePath nix.StorePath) (*narInfo, error) {
	body, err := fsys.get(ctx, cache.JoinPath(storePath.Digest()+narinfoSuffix))
	if err != nil {
		return nil, err
	}
	defer body.Close()
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	info := new(nix.NARInfo)
	if err := info.UnmarshalText(raw); err != nil {
		return nil, err
	}
	if info.StorePath != storePath {
		// Same digest, different name: the path asked for doesn't exist.
		return nil, fmt.Errorf("narinfo is for %s: %w", info.StorePath, fs.ErrNotExist)
	}
	return &narInfo{cache: cache, info: info, raw: raw}, nil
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

// fetchNAR downloads and decompresses the NAR a narinfo describes into a
// temporary file, checking it against the narinfo's NarHash and NarSize.
func (fsys *FS) fetchNAR(ctx context.Context, ni *narInfo) (_ *tempFile, err error) {
	narURL, err := url.Parse(ni.info.URL)
	if err != nil {
		return nil, fmt.Errorf("narinfo URL: %w", err)
	}
	dec, err := decompressor(ni.info.Compression)
	if err != nil {
		return nil, err
	}

	body, err := fsys.get(ctx, ni.cache.ResolveReference(narURL))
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

	tmp, err := newTempFile(fsys.opts.tempDir, ni.info.StorePath.Base())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			tmp.Close()
		}
	}()

	hasher := nix.NewHasher(ni.info.NARHash.Type())
	size, err := io.Copy(io.MultiWriter(tmp, hasher), narReader)
	if err != nil {
		return nil, fmt.Errorf("download NAR: %w", err)
	}
	if size != ni.info.NARSize {
		return nil, fmt.Errorf("NAR is %d bytes, narinfo says %d", size, ni.info.NARSize)
	}
	if got := hasher.SumHash(); !got.Equal(ni.info.NARHash) {
		return nil, fmt.Errorf("NAR hash is %v, narinfo says %v", got, ni.info.NARHash)
	}
	return tmp, nil
}

// lookup finds storePath in the caches in order. If withNAR is true it also
// downloads the NAR, moving on to the next cache if the download fails.
func (fsys *FS) lookup(ctx context.Context, storePath nix.StorePath, withNAR bool) (*narInfo, *tempFile, error) {
	var errs []error
	for _, cache := range fsys.caches {
		ni, err := fsys.fetchNARInfo(ctx, cache, storePath)
		if err == nil && withNAR {
			var narFile *tempFile
			if narFile, err = fsys.fetchNAR(ctx, ni); err == nil {
				return ni, narFile, nil
			}
			err = fmt.Errorf("%s: %w", cache.Redacted(), err)
		}
		if err == nil {
			return ni, nil, nil
		}
		// A cache that doesn't have the path is routine; any other failure
		// (a server error, a corrupt NAR) is worth a warning.
		level := slog.LevelWarn
		if errors.Is(err, fs.ErrNotExist) {
			level = slog.LevelDebug
		}
		fsys.logger.Log(ctx, level, "cache lookup failed", "cache", cache.Redacted(), "path", string(storePath), "error", err)
		errs = append(errs, err)
	}
	return nil, nil, errors.Join(errs...)
}

// parseName splits a filesystem path into the store path and the path within it.
// isNARInfo reports whether name is a store path with ".narinfo" appended.
func (fsys *FS) parseName(name string) (storePath nix.StorePath, sub string, isNARInfo bool, err error) {
	storeDir, err := fsys.StoreDirectory()
	if err != nil {
		return "", "", false, err
	}
	storePath, sub, err = storeDir.ParsePath(name)
	if err != nil {
		return "", "", false, errors.Join(fs.ErrNotExist, err)
	}
	if sub == "" {
		if trimmed, ok := strings.CutSuffix(string(storePath), narinfoSuffix); ok {
			if p, err := nix.ParseStorePath(trimmed); err == nil {
				return p, "", true, nil
			}
		}
	}
	return storePath, sub, false, nil
}

// Open opens a file or directory for reading.
func (fsys *FS) Open(name string) (afero.File, error) {
	return fsys.OpenFile(name, os.O_RDONLY, 0)
}

// OpenFile opens a file or directory for reading. Any flag that would write
// fails with EROFS.
//
// Opening a path in a store object downloads that object's whole NAR, which the
// returned file keeps in a temporary file until it is closed. A store path with
// ".narinfo" appended opens the narinfo file the cache serves for it.
func (fsys *FS) OpenFile(name string, flag int, _ os.FileMode) (afero.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_TRUNC) != 0 {
		return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EROFS}
	}
	f, err := fsys.open(context.Background(), name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return f, nil
}

func (fsys *FS) open(ctx context.Context, name string) (afero.File, error) {
	storePath, sub, isNARInfo, err := fsys.parseName(name)
	if err != nil {
		return nil, err
	}

	if isNARInfo {
		ni, _, err := fsys.lookup(ctx, storePath, false)
		if err != nil {
			return nil, err
		}
		return &file{name: name, handle: newBytesFile(storePath.Base()+narinfoSuffix, ni.raw)}, nil
	}

	n, err := fsys.nars.acquire(ctx, storePath, func(ctx context.Context) (*openNAR, error) {
		return fsys.fetchOpenNAR(ctx, storePath)
	})
	if err != nil {
		return nil, err
	}
	if sub == "" {
		sub = "."
	}
	f, err := n.fs.Open(sub)
	if err != nil {
		fsys.nars.release(n)
		if pathErr, ok := err.(*fs.PathError); ok {
			// The caller wraps the error with the full path.
			err = pathErr.Err
		}
		return nil, err
	}
	return &file{name: name, handle: f, release: func() { fsys.nars.release(n) }}, nil
}

// newNARFS is nar.NewFS. It can only fail on a listing that doesn't match its
// NAR, which fetchOpenNAR never passes, so tests replace it to check the handling.
var newNARFS = nar.NewFS

// fetchOpenNAR downloads the NAR for storePath and lists it.
func (fsys *FS) fetchOpenNAR(ctx context.Context, storePath nix.StorePath) (_ *openNAR, err error) {
	ni, narFile, err := fsys.lookup(ctx, storePath, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			narFile.Close()
		}
	}()
	// fetchNAR checked that the NAR is NARSize bytes.
	size := ni.info.NARSize
	listing, err := nar.List(io.NewSectionReader(narFile, 0, size))
	if err != nil {
		return nil, fmt.Errorf("list NAR: %w", err)
	}
	narFS, err := newNARFS(io.NewSectionReader(narFile, 0, size), listing)
	if err != nil {
		return nil, fmt.Errorf("read NAR: %w", err)
	}
	return &openNAR{storePath: storePath, file: narFile, fs: narFS, size: size}, nil
}

// Close closes the downloaded NARs that no open file is using. The filesystem
// remains usable; later opens download again.
func (fsys *FS) Close() error {
	return fsys.nars.closeIdle()
}

// Stat returns a FileInfo for name. Like Open, it downloads the store object's NAR.
func (fsys *FS) Stat(name string) (os.FileInfo, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// Name returns the name of the filesystem.
func (fsys *FS) Name() string {
	return "nix-http-cachefs"
}

func readOnly(op, name string) error {
	return &fs.PathError{Op: op, Path: name, Err: syscall.EROFS}
}

// Create fails: the filesystem is read-only.
func (fsys *FS) Create(name string) (afero.File, error) { return nil, readOnly("open", name) }

// Mkdir fails: the filesystem is read-only.
func (fsys *FS) Mkdir(name string, _ os.FileMode) error { return readOnly("mkdir", name) }

// MkdirAll fails: the filesystem is read-only.
func (fsys *FS) MkdirAll(name string, _ os.FileMode) error { return readOnly("mkdir", name) }

// Remove fails: the filesystem is read-only.
func (fsys *FS) Remove(name string) error { return readOnly("remove", name) }

// RemoveAll fails: the filesystem is read-only.
func (fsys *FS) RemoveAll(name string) error { return readOnly("remove", name) }

// Rename fails: the filesystem is read-only.
func (fsys *FS) Rename(oldname, _ string) error { return readOnly("rename", oldname) }

// Chmod fails: the filesystem is read-only.
func (fsys *FS) Chmod(name string, _ os.FileMode) error { return readOnly("chmod", name) }

// Chown fails: the filesystem is read-only.
func (fsys *FS) Chown(name string, _, _ int) error { return readOnly("chown", name) }

// Chtimes fails: the filesystem is read-only.
func (fsys *FS) Chtimes(name string, _, _ time.Time) error { return readOnly("chtimes", name) }
