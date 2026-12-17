package cachefs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/afero"
)

// file is a read-only afero.File over an fs.File. release, if set, is called
// once, when the file is first closed, to give up the NAR it reads from.
type file struct {
	name     string // as passed to Open
	baseName string // for Stat; the handle's own name is the node's
	handle   fs.File
	release  func()
	closed   atomic.Bool
}

var _ afero.File = (*file)(nil)

func (f *file) pathError(op string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return &fs.PathError{Op: op, Path: f.name, Err: err}
}

// check fails once the file is closed.
func (f *file) check(op string) error {
	if f.closed.Load() {
		return f.pathError(op, fs.ErrClosed)
	}
	return nil
}

func (f *file) Close() error {
	if f.closed.Swap(true) {
		return f.pathError("close", fs.ErrClosed)
	}
	// The handles here (NAR files and directories, in-memory files) have
	// nothing to close.
	_ = f.handle.Close()
	if f.release != nil {
		f.release()
	}
	return nil
}

func (f *file) Read(p []byte) (int, error) {
	if err := f.check("read"); err != nil {
		return 0, err
	}
	n, err := f.handle.Read(p)
	if err != nil && err != io.EOF {
		err = f.pathError("read", err)
	}
	return n, err
}

func (f *file) ReadAt(p []byte, off int64) (int, error) {
	if err := f.check("read"); err != nil {
		return 0, err
	}
	readerAt, ok := f.handle.(io.ReaderAt)
	if !ok {
		return 0, f.pathError("read", syscall.EISDIR)
	}
	n, err := readerAt.ReadAt(p, off)
	if err != nil && err != io.EOF {
		err = f.pathError("read", err)
	}
	return n, err
}

func (f *file) Seek(offset int64, whence int) (int64, error) {
	if err := f.check("seek"); err != nil {
		return 0, err
	}
	seeker, ok := f.handle.(io.Seeker)
	if !ok {
		return 0, f.pathError("seek", syscall.EISDIR)
	}
	pos, err := seeker.Seek(offset, whence)
	if err != nil {
		err = f.pathError("seek", err)
	}
	return pos, err
}

func (f *file) Write([]byte) (int, error) {
	return 0, f.pathError("write", syscall.EROFS)
}

func (f *file) WriteAt([]byte, int64) (int, error) {
	return 0, f.pathError("write", syscall.EROFS)
}

func (f *file) WriteString(string) (int, error) {
	return 0, f.pathError("write", syscall.EROFS)
}

func (f *file) Truncate(int64) error {
	return f.pathError("truncate", syscall.EROFS)
}

func (f *file) Sync() error {
	return f.check("sync")
}

func (f *file) Name() string {
	return f.name
}

func (f *file) Stat() (os.FileInfo, error) {
	if err := f.check("stat"); err != nil {
		return nil, err
	}
	info, err := f.handle.Stat()
	if err != nil || f.baseName == "" {
		return info, err
	}
	return namedInfo{FileInfo: info, name: f.baseName}, nil
}

func (f *file) readDir(count int) ([]fs.DirEntry, error) {
	if err := f.check("readdir"); err != nil {
		return nil, err
	}
	dir, ok := f.handle.(fs.ReadDirFile)
	if !ok {
		return nil, f.pathError("readdir", syscall.ENOTDIR)
	}
	return dir.ReadDir(count)
}

func (f *file) Readdir(count int) ([]os.FileInfo, error) {
	entries, err := f.readDir(count)
	infos := make([]os.FileInfo, 0, len(entries))
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infos, infoErr
		}
		infos = append(infos, info)
	}
	return infos, err
}

func (f *file) Readdirnames(count int) ([]string, error) {
	entries, err := f.readDir(count)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, err
}

// namedInfo is a FileInfo under the name it was looked up by, as os.Stat
// gives: the NAR's own name for a store object's root is empty, and a symlink
// followed has its target's name.
type namedInfo struct {
	fs.FileInfo
	name string
}

func (i namedInfo) Name() string { return i.name }

// bytesFile is an in-memory regular fs.File.
type bytesFile struct {
	*bytes.Reader
	info bytesFileInfo
}

func newBytesFile(name string, data []byte) *bytesFile {
	return &bytesFile{
		Reader: bytes.NewReader(data),
		info:   bytesFileInfo{name: name, size: int64(len(data))},
	}
}

func (f *bytesFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *bytesFile) Close() error               { return nil }

type bytesFileInfo struct {
	name string
	size int64
}

func (fi bytesFileInfo) Name() string       { return fi.name }
func (fi bytesFileInfo) Size() int64        { return fi.size }
func (fi bytesFileInfo) Mode() fs.FileMode  { return 0o444 }
func (fi bytesFileInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (fi bytesFileInfo) IsDir() bool        { return false }
func (fi bytesFileInfo) Sys() any           { return nil }
