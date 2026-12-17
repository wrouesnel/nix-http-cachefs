package cachefs

import (
	"container/list"
	"context"
	"sync"

	nix "github.com/wrouesnel/go-nix"
	"github.com/wrouesnel/go-nix/nar"
)

// DefaultNARCacheSize is the default for [WithNARCacheSize]: 256 MiB.
const DefaultNARCacheSize = 256 << 20

// openNAR is a downloaded NAR and its listing, shared by every file open in it.
type openNAR struct {
	storePath nix.StorePath
	file      *tempFile
	fs        *nar.FS
	size      int64

	refs int           // files open in it
	idle *list.Element // its place in narCache.idle while refs is 0
}

// narCache shares downloaded NARs between the files open in them, and keeps
// NARs no file has open, most recently used first, up to maxIdle bytes.
// Concurrent opens of the same store path download it once.
type narCache struct {
	maxIdle int64

	mu        sync.Mutex
	entries   map[nix.StorePath]*openNAR
	inflight  map[nix.StorePath]*narFetch
	idle      list.List // of *openNAR, front most recent
	idleBytes int64
}

// narFetch is a download in progress, which other opens of the same store
// path wait for.
type narFetch struct {
	done    chan struct{}
	waiters int // opens waiting for this download; guarded by narCache.mu
	nar     *openNAR
	err     error
}

func newNARCache(maxIdle int64) *narCache {
	return &narCache{
		maxIdle:  maxIdle,
		entries:  map[nix.StorePath]*openNAR{},
		inflight: map[nix.StorePath]*narFetch{},
	}
}

// acquire returns the NAR for storePath, calling fetch to download it if it
// isn't already held. Every successful acquire must be paired with a release.
func (c *narCache) acquire(ctx context.Context, storePath nix.StorePath, fetch func(context.Context) (*openNAR, error)) (*openNAR, error) {
	c.mu.Lock()
	if n, ok := c.entries[storePath]; ok {
		c.ref(n)
		c.mu.Unlock()
		return n, nil
	}
	if f, ok := c.inflight[storePath]; ok {
		// The fetcher takes this waiter's reference along with its own, so the
		// NAR can't be evicted before the waiter gets it.
		f.waiters++
		c.mu.Unlock()
		<-f.done
		return f.nar, f.err
	}
	f := &narFetch{done: make(chan struct{})}
	c.inflight[storePath] = f
	c.mu.Unlock()

	f.nar, f.err = fetch(ctx)

	c.mu.Lock()
	delete(c.inflight, storePath)
	if f.err == nil {
		f.nar.refs = 1 + f.waiters
		c.entries[storePath] = f.nar
	}
	close(f.done)
	c.mu.Unlock()
	return f.nar, f.err
}

// ref takes a reference to n. c.mu must be held.
func (c *narCache) ref(n *openNAR) {
	if n.refs == 0 {
		c.idle.Remove(n.idle)
		n.idle = nil
		c.idleBytes -= n.size
	}
	n.refs++
}

// release drops a reference taken by acquire. A NAR no file has open becomes
// idle, and the least recently used idle NARs are closed to keep the idle
// total within maxIdle.
func (c *narCache) release(n *openNAR) {
	c.mu.Lock()
	n.refs--
	if n.refs == 0 {
		n.idle = c.idle.PushFront(n)
		c.idleBytes += n.size
	}
	evicted := c.evict(c.maxIdle)
	c.mu.Unlock()
	// The files are already unlinked, so a failure to close loses nothing.
	_ = closeAll(evicted)
}

// evict removes idle NARs, least recently used first, until at most limit
// bytes are idle, and returns them for closing. c.mu must be held.
func (c *narCache) evict(limit int64) []*openNAR {
	var evicted []*openNAR
	for c.idle.Len() > 0 && c.idleBytes > limit {
		n := c.idle.Remove(c.idle.Back()).(*openNAR)
		n.idle = nil
		c.idleBytes -= n.size
		delete(c.entries, n.storePath)
		evicted = append(evicted, n)
	}
	return evicted
}

// closeIdle closes every NAR no file has open.
func (c *narCache) closeIdle() error {
	c.mu.Lock()
	evicted := c.evict(-1)
	c.mu.Unlock()
	return closeAll(evicted)
}

func closeAll(nars []*openNAR) error {
	var first error
	for _, n := range nars {
		if err := n.file.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
