package cachefs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
)

// persistentStore keeps verified narinfo files and NARs on an afero.Fs, so later
// filesystems (and processes) don't download them again.
//
// Layout:
//
//	narinfo/<escaped cache origin and path>/<digest>.narinfo
//	nar/<NarHash as sha256 nixbase32>.nar   (decompressed)
//
// Narinfo files are only stored once they have parsed and passed the same
// checks as a download, and are checked again when read. NARs are stored under
// their own hash, only after it has been verified, so one cache can't plant
// content for another. Entries are written to a temporary file, synced and
// renamed into place, so a crash never leaves a partial entry. Failures to
// store are logged and otherwise ignored: the store only saves downloads.
type persistentStore struct {
	fs afero.Fs

	cleanOnce sync.Once
}

const (
	storeTmpPattern = ".tmp-*"
	// storeTmpMaxAge is how old a temporary file must be before it is taken to
	// be left over from a crash, not one another process is still writing.
	storeTmpMaxAge = 24 * time.Hour
)

// narinfoKey is where the narinfo for digest from cache c is stored.
func narinfoKey(c *binaryCache, digest string) string {
	// The origin and path are escaped into one path element so different
	// caches can't collide or climb out of the narinfo directory.
	dir := url.PathEscape(c.origin + c.url.EscapedPath())
	return path.Join("/narinfo", dir, digest+narinfoSuffix)
}

// narKey is where a NAR with the given hash is stored.
func narKey(h nix.Hash) (string, bool) {
	if h.Type() != nix.SHA256 {
		return "", false
	}
	return path.Join("/nar", h.RawBase32()+".nar"), true
}

func (s *persistentStore) readNARInfo(c *binaryCache, digest string) ([]byte, error) {
	f, err := s.fs.Open(narinfoKey(c, digest))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxMetadataSize+1))
}

// openNAR opens a stored NAR, if there is one of the right size.
func (s *persistentStore) openNAR(info *nix.NARInfo) (afero.File, bool) {
	key, ok := narKey(info.NARHash)
	if !ok {
		return nil, false
	}
	f, err := s.fs.Open(key)
	if err != nil {
		return nil, false
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() != info.NARSize {
		f.Close()
		return nil, false
	}
	return f, true
}

// put stores data at key.
func (s *persistentStore) put(key string, write func(io.Writer) error) (err error) {
	s.cleanOnce.Do(s.removeStaleTemps)
	dir := path.Dir(key)
	if err := s.fs.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := afero.TempFile(s.fs, dir, storeTmpPattern)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = s.fs.Remove(tmp.Name())
		}
	}()
	if err := errors.Join(write(tmp), tmp.Sync()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return s.fs.Rename(tmp.Name(), key)
}

// removeStaleTemps deletes temporary files left by crashed writers.
func (s *persistentStore) removeStaleTemps() {
	cutoff := time.Now().Add(-storeTmpMaxAge)
	_ = afero.Walk(s.fs, "/", func(p string, info fs.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && strings.HasPrefix(path.Base(p), ".tmp-") && info.ModTime().Before(cutoff) {
			_ = s.fs.Remove(p)
		}
		return nil
	})
}

func (fsys *FS) storeNARInfo(ctx context.Context, c *binaryCache, digest string, raw []byte) {
	if fsys.store == nil {
		return
	}
	err := fsys.store.put(narinfoKey(c, digest), func(w io.Writer) error {
		_, err := w.Write(raw)
		return err
	})
	if err != nil {
		fsys.logger.WarnContext(ctx, "persistent cache: could not store narinfo", "digest", digest, "error", err)
	}
}

func (fsys *FS) storeNAR(ctx context.Context, info *nix.NARInfo, nar io.ReaderAt) {
	if fsys.store == nil {
		return
	}
	key, ok := narKey(info.NARHash)
	if !ok {
		return
	}
	err := fsys.store.put(key, func(w io.Writer) error {
		_, err := io.Copy(w, io.NewSectionReader(nar, 0, info.NARSize))
		return err
	})
	if err != nil {
		fsys.logger.WarnContext(ctx, "persistent cache: could not store NAR", "path", string(info.StorePath), "error", err)
	}
}
