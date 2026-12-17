package cachefs

import (
	"io"
	"io/fs"
	"slices"
	"syscall"

	"github.com/wrouesnel/go-nix/nar"
)

// nodeFile is a regular file in a NAR.
type nodeFile struct {
	*io.SectionReader
	node *nar.ListingNode
}

func newNodeFile(n *openNAR, node *nar.ListingNode) *nodeFile {
	return &nodeFile{SectionReader: io.NewSectionReader(n.file, node.ContentOffset, node.Size), node: node}
}

func (f *nodeFile) Stat() (fs.FileInfo, error) { return f.node.FileInfo(), nil }
func (f *nodeFile) Close() error               { return nil }

// nodeDir is a directory in a NAR, read in name order.
type nodeDir struct {
	node  *nar.ListingNode
	names []string
	pos   int
}

func newNodeDir(node *nar.ListingNode) *nodeDir {
	names := make([]string, 0, len(node.Entries))
	for name := range node.Entries {
		names = append(names, name)
	}
	slices.Sort(names)
	return &nodeDir{node: node, names: names}
}

func (d *nodeDir) Stat() (fs.FileInfo, error) { return d.node.FileInfo(), nil }
func (d *nodeDir) Close() error               { return nil }

// Read fails: it is a directory.
func (d *nodeDir) Read([]byte) (int, error) { return 0, syscall.EISDIR }

// ReadDir follows fs.ReadDirFile: with n > 0 it returns at most n entries and
// io.EOF at the end; otherwise all that remain.
func (d *nodeDir) ReadDir(n int) ([]fs.DirEntry, error) {
	rest := d.names[d.pos:]
	if n > 0 {
		if len(rest) == 0 {
			return nil, io.EOF
		}
		rest = rest[:min(n, len(rest))]
	}
	entries := make([]fs.DirEntry, len(rest))
	for i, name := range rest {
		entries[i] = nodeEntry{name: name, node: d.node.Entries[name]}
	}
	d.pos += len(rest)
	return entries, nil
}

// nodeEntry is a directory entry in a NAR.
type nodeEntry struct {
	name string
	node *nar.ListingNode
}

func (e nodeEntry) Name() string      { return e.name }
func (e nodeEntry) IsDir() bool       { return e.node.Mode.IsDir() }
func (e nodeEntry) Type() fs.FileMode { return e.node.Mode.Type() }
func (e nodeEntry) Info() (fs.FileInfo, error) {
	return namedInfo{FileInfo: e.node.FileInfo(), name: e.name}, nil
}
