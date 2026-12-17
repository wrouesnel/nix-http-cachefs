// Package cachefs is a read-only [afero.Fs] over one or more Nix HTTP binary
// caches. Store paths are read as if the caches were a local Nix store: opening
// /nix/store/<hash>-<name>/bin/foo downloads that store object's NAR and reads
// bin/foo from it.
package cachefs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
	"github.com/wrouesnel/go-nix/nar"
)

const (
	narinfoSuffix = ".narinfo"
	// maxSymlinks is how many symlinks one lookup follows, as Linux allows.
	maxSymlinks = 40
)

// FS is a read-only filesystem over Nix HTTP binary caches. Create one with [New].
// It is safe for concurrent use.
type FS struct {
	caches []*binaryCache
	opts   options
	client *http.Client
	logger *slog.Logger
	store  *persistentStore
	nars   *narCache

	storeDirMu sync.Mutex
	storeDir   nix.StoreDirectory // empty until known
}

var (
	_ afero.Fs         = (*FS)(nil)
	_ afero.Lstater    = (*FS)(nil)
	_ afero.LinkReader = (*FS)(nil)
)

// New returns a filesystem that reads store paths from the given caches, which
// must be http or https URLs. Each store object is looked up in the caches in
// order, and the first cache that serves it intact is used.
//
// Unless [WithStoreDirectory] is given, the store directory is that of the
// first cache whose nix-cache-info can be read. Caches for a different store
// directory are skipped.
func New(caches []*url.URL, opts ...Option) (*FS, error) {
	if len(caches) == 0 {
		return nil, errors.New("cachefs: at least one cache URL is required")
	}
	fsys := &FS{}
	fsys.opts = defaultOptions()
	for _, opt := range opts {
		if err := opt(&fsys.opts); err != nil {
			return nil, fmt.Errorf("cachefs: %w", err)
		}
	}
	if err := fsys.opts.parseTrustedKeys(); err != nil {
		return nil, fmt.Errorf("cachefs: %w", err)
	}
	for i, u := range caches {
		if u == nil {
			return nil, fmt.Errorf("cachefs: cache URL %d is nil", i)
		}
		c, err := newBinaryCache(u, fsys.opts.netrc)
		if err != nil {
			return nil, fmt.Errorf("cachefs: %w", err)
		}
		fsys.caches = append(fsys.caches, c)
	}

	fsys.storeDir = fsys.opts.storeDirectory
	fsys.nars = newNARCache(fsys.opts.narCacheSize)
	fsys.logger = fsys.opts.logger
	if fsys.logger == nil {
		fsys.logger = slog.New(slog.DiscardHandler)
	}
	if fsys.opts.persistentCache != nil {
		fsys.store = &persistentStore{fs: fsys.opts.persistentCache}
	}
	transport := fsys.opts.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	fsys.client = &http.Client{Transport: transport, CheckRedirect: checkRedirect}
	return fsys, nil
}

// StoreDirectory returns the store directory the filesystem serves, such as
// /nix/store: the one given by [WithStoreDirectory], or else that of the first
// cache whose nix-cache-info can be read. A failure is not remembered, so a
// later call tries again.
func (fsys *FS) StoreDirectory(ctx context.Context) (nix.StoreDirectory, error) {
	fsys.storeDirMu.Lock()
	defer fsys.storeDirMu.Unlock()
	if fsys.storeDir != "" {
		return fsys.storeDir, nil
	}
	var errs []error
	for _, c := range fsys.caches {
		info, err := fsys.cacheInfo(ctx, c)
		if err == nil {
			fsys.storeDir = info.StoreDirectory
			return fsys.storeDir, nil
		}
		errs = append(errs, err)
	}
	return "", fmt.Errorf("store directory: %w", errors.Join(errs...))
}

// target is what a name refers to.
type target struct {
	storeDir nix.StoreDirectory
	// narinfoDigest is set for <store>/<digest>.narinfo.
	narinfoDigest string
	// storePath and sub are set for a path in a store object.
	storePath nix.StorePath
	sub       string
}

// parseName works out what a name refers to. Names without a leading slash,
// as io/fs uses, are taken to be relative to the root.
func (fsys *FS) parseName(ctx context.Context, name string) (target, error) {
	storeDir, err := fsys.StoreDirectory(ctx)
	if err != nil {
		return target{}, err
	}
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	cleaned := path.Clean(name)
	if path.Dir(cleaned) == string(storeDir) {
		if digest, ok := isNARInfoDigestName(path.Base(cleaned)); ok {
			return target{storeDir: storeDir, narinfoDigest: digest}, nil
		}
	}
	storePath, sub, err := storeDir.ParsePath(cleaned)
	if err != nil {
		return target{}, errors.Join(fs.ErrNotExist, err)
	}
	return target{storeDir: storeDir, storePath: storePath, sub: sub}, nil
}

// resolved is a node in a store object's NAR, found by resolve.
type resolved struct {
	nar  *openNAR // holds a reference, which the caller must release
	node *nar.ListingNode
	path string // the node's path in the NAR, "." for the root
	name string // the base name of the name asked for
}

// resolve finds name, following symlinks along the way, and the final one too
// if follow is set. Symlinks can lead to other store objects, absolute or
// relative, as in a local store. A name ending in a slash must be a directory.
//
// A name that is a store path with ".narinfo" appended is the narinfo file
// when no store object has that name; resolve reports it with narinfo set.
func (fsys *FS) resolve(ctx context.Context, name string, follow bool) (r resolved, narinfo *narInfo, err error) {
	wantDir := strings.HasSuffix(name, "/")
	r.name = path.Base(path.Clean("/" + name))
	for hops := 0; ; hops++ {
		if hops > maxSymlinks {
			return resolved{}, nil, syscall.ELOOP
		}
		t, err := fsys.parseName(ctx, name)
		if err != nil {
			return resolved{}, nil, err
		}
		if t.narinfoDigest != "" {
			ni, _, err := fsys.lookup(ctx, t.storeDir, t.narinfoDigest, "", false)
			return r, ni, err
		}
		if t.sub == "" {
			if ni, ok := fsys.narinfoNamed(ctx, t.storePath); ok {
				return r, ni, nil
			}
		}

		n, err := fsys.nars.acquire(ctx, t.storePath, func(ctx context.Context) (*openNAR, error) {
			return fsys.fetchOpenNAR(ctx, t.storePath)
		})
		if err != nil {
			return resolved{}, nil, err
		}
		next, node, nodePath, err := walk(n, t, follow)
		if err != nil {
			fsys.nars.release(n)
			return resolved{}, nil, err
		}
		if next != "" {
			// A symlink: start again from its target.
			fsys.nars.release(n)
			name = next
			continue
		}
		if wantDir && !node.Mode.IsDir() {
			fsys.nars.release(n)
			return resolved{}, nil, syscall.ENOTDIR
		}
		r.nar, r.node, r.path = n, node, nodePath
		return r, nil, nil
	}
}

// narinfoNamed returns the narinfo file for a name that is a store path with
// ".narinfo" appended, unless a store object really has that name. Both have
// the same digest, so the narinfo says which it is.
func (fsys *FS) narinfoNamed(ctx context.Context, p nix.StorePath) (*narInfo, bool) {
	objectPath, ok := strings.CutSuffix(string(p), narinfoSuffix)
	if !ok {
		return nil, false
	}
	ni, _, err := fsys.lookup(ctx, p.Dir(), p.Digest(), "", false)
	if err != nil || string(ni.info.StorePath) != objectPath {
		return nil, false
	}
	return ni, true
}

// walk walks t.sub in the NAR. If it meets a symlink it must follow, it
// returns the name to look up instead.
func walk(n *openNAR, t target, follow bool) (next string, node *nar.ListingNode, nodePath string, err error) {
	node = &n.listing.Root
	var comps []string
	if t.sub != "" {
		comps = strings.Split(t.sub, "/")
	}
	// linkTarget returns the name a symlink at nodePath leads to, with the
	// rest of the path after it.
	linkTarget := func(link *nar.ListingNode, linkPath string, rest []string) string {
		target := link.LinkTarget
		if !path.IsAbs(target) {
			// Relative to the directory holding the link. For the store
			// object's root, that is the store directory.
			dir := path.Dir(path.Join(string(t.storePath), linkPath))
			target = path.Join(dir, target)
		}
		return path.Join(append([]string{target}, rest...)...)
	}
	if node.Mode.Type() == fs.ModeSymlink && (len(comps) > 0 || follow) {
		return linkTarget(node, "", comps), nil, "", nil
	}
	nodePath = "."
	for i, c := range comps {
		if !node.Mode.IsDir() {
			return "", nil, "", syscall.ENOTDIR
		}
		child := node.Entries[c]
		if child == nil {
			return "", nil, "", fs.ErrNotExist
		}
		childPath := path.Join(nodePath, c)
		last := i == len(comps)-1
		if child.Mode.Type() == fs.ModeSymlink && (!last || follow) {
			return linkTarget(child, childPath, comps[i+1:]), nil, "", nil
		}
		node, nodePath = child, childPath
	}
	return "", node, nodePath, nil
}

// Open opens a file or directory for reading.
func (fsys *FS) Open(name string) (afero.File, error) {
	return fsys.OpenContext(context.Background(), name)
}

// OpenFile opens a file or directory for reading. Any flag that would write
// fails with EROFS.
func (fsys *FS) OpenFile(name string, flag int, _ os.FileMode) (afero.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_TRUNC) != 0 {
		return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EROFS}
	}
	return fsys.Open(name)
}

// OpenContext opens a file or directory for reading. ctx bounds the lookup
// and download; it is not used once the file is open.
//
// Opening a path in a store object fetches that object's whole NAR, which is
// shared with other files open in it and kept for a while after they close
// (see [WithNARCacheSize]). A store path with ".narinfo" appended, or
// <store>/<hash>.narinfo as binary caches name them, opens the narinfo file the
// first cache that has it serves.
func (fsys *FS) OpenContext(ctx context.Context, name string) (afero.File, error) {
	f, err := fsys.open(ctx, name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return f, nil
}

func (fsys *FS) open(ctx context.Context, name string) (afero.File, error) {
	r, ni, err := fsys.resolve(ctx, name, true)
	if err != nil {
		return nil, err
	}
	if ni != nil {
		return &file{name: name, handle: newBytesFile(r.name, ni.raw)}, nil
	}
	var handle fs.File
	if r.node.Mode.IsDir() {
		handle = newNodeDir(r.node)
	} else {
		handle = newNodeFile(r.nar, r.node)
	}
	return &file{name: name, handle: handle, baseName: r.name, release: func() { fsys.nars.release(r.nar) }}, nil
}

// Stat returns a FileInfo for name, following symlinks. Like Open, it fetches
// the store object's NAR.
func (fsys *FS) Stat(name string) (os.FileInfo, error) {
	return fsys.StatContext(context.Background(), name)
}

// StatContext is Stat with a context, as for [FS.OpenContext].
func (fsys *FS) StatContext(ctx context.Context, name string) (os.FileInfo, error) {
	info, err := fsys.stat(ctx, name, true)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: err}
	}
	return info, nil
}

// LstatIfPossible returns a FileInfo for name without following a final
// symlink. It implements [afero.Lstater]; the bool is always true.
func (fsys *FS) LstatIfPossible(name string) (os.FileInfo, bool, error) {
	info, err := fsys.stat(context.Background(), name, false)
	if err != nil {
		return nil, true, &fs.PathError{Op: "lstat", Path: name, Err: err}
	}
	return info, true, nil
}

func (fsys *FS) stat(ctx context.Context, name string, follow bool) (os.FileInfo, error) {
	r, ni, err := fsys.resolve(ctx, name, follow)
	if err != nil {
		return nil, err
	}
	if ni != nil {
		return newBytesFile(r.name, ni.raw).info, nil
	}
	defer fsys.nars.release(r.nar)
	return namedInfo{FileInfo: r.node.FileInfo(), name: r.name}, nil
}

// ReadlinkIfPossible returns the target of the symlink name. It implements
// [afero.LinkReader].
func (fsys *FS) ReadlinkIfPossible(name string) (string, error) {
	r, ni, err := fsys.resolve(context.Background(), name, false)
	if err == nil && ni == nil {
		defer fsys.nars.release(r.nar)
		if r.node.Mode.Type() == fs.ModeSymlink {
			return r.node.LinkTarget, nil
		}
	}
	if err == nil {
		err = syscall.EINVAL
	}
	return "", &fs.PathError{Op: "readlink", Path: name, Err: err}
}

// Close closes the downloaded NARs that no open file is using. The filesystem
// remains usable; later opens fetch them again.
func (fsys *FS) Close() error {
	return fsys.nars.closeIdle()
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
