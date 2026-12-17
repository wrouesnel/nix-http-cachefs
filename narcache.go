package cachefs

import (
	"container/list"
	"context"
	"fmt"
	"io"
	"sync"

	nix "github.com/wrouesnel/go-nix"
	"github.com/wrouesnel/go-nix/nar"
)

// DefaultNARCacheSize is the default for [WithNARCacheSize]: 256 MiB.
const DefaultNARCacheSize = 256 << 20

// narFile is where a downloaded NAR is held: an unlinked temporary file, or a
// file in the persistent store.
type narFile interface {
	io.ReaderAt
	io.Closer
}

// openNAR is a downloaded NAR and its listing, shared by every file open in it.
type openNAR struct {
	storePath nix.StorePath
	file      narFile
	listing   *nar.Listing
	size      int64

	refs int           // files open in it
	idle *list.Element // its place in narCache.idle while refs is 0
}

// narCache shares downloaded NARs between the files open in them, and keeps
// NARs no file has open, most recently used first, up to maxIdle bytes.
// Concurrent opens of the same store path share one download.
type narCache struct {
	maxIdle int64

	mu        sync.Mutex
	entries   map[nix.StorePath]*openNAR
	inflight  map[nix.StorePath]*narFetch
	idle      list.List // of *openNAR, front most recent
	idleBytes int64
}

// narFetch is a download in progress.
type narFetch struct {
	done    chan struct{}
	waiters int // callers waiting for it; guarded by narCache.mu
	cancel  context.CancelFunc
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

// acquire returns the NAR for storePath, downloading it with fetch if it isn't
// held. Every successful acquire must be paired with a release.
//
// The download runs on its own, so a caller that gives up (its ctx is done)
// doesn't fail the others waiting for it; it is cancelled only once no caller
// is waiting. Each waiter's reference is taken when the download finishes, so
// the NAR can't be evicted before the waiters get it.
func (c *narCache) acquire(ctx context.Context, storePath nix.StorePath, fetch func(context.Context) (*openNAR, error)) (*openNAR, error) {
	c.mu.Lock()
	if n, ok := c.entries[storePath]; ok {
		c.ref(n)
		c.mu.Unlock()
		return n, nil
	}
	f, ok := c.inflight[storePath]
	if !ok {
		fetchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &narFetch{done: make(chan struct{}), cancel: cancel}
		c.inflight[storePath] = f
		go c.run(fetchCtx, storePath, f, fetch)
	}
	f.waiters++
	c.mu.Unlock()

	select {
	case <-f.done:
		return f.nar, f.err
	case <-ctx.Done():
	}

	c.mu.Lock()
	select {
	case <-f.done:
		// It finished as we gave up, and took a reference for us.
		c.mu.Unlock()
		if f.err == nil {
			c.release(f.nar)
		}
	default:
		f.waiters--
		if f.waiters == 0 {
			f.cancel()
		}
		c.mu.Unlock()
	}
	return nil, ctx.Err()
}

// run performs a download and hands the result to its waiters.
func (c *narCache) run(ctx context.Context, storePath nix.StorePath, f *narFetch, fetch func(context.Context) (*openNAR, error)) {
	defer f.cancel()
	func() {
		defer func() {
			if r := recover(); r != nil {
				f.nar, f.err = nil, fmt.Errorf("downloading %s panicked: %v", storePath, r)
			}
		}()
		f.nar, f.err = fetch(ctx)
	}()

	c.mu.Lock()
	delete(c.inflight, storePath)
	var evicted []*openNAR
	if f.err == nil {
		c.entries[storePath] = f.nar
		f.nar.refs = f.waiters
		if f.nar.refs == 0 {
			// Every caller gave up, but the NAR is here now: keep it if it fits.
			f.nar.idle = c.idle.PushFront(f.nar)
			c.idleBytes += f.nar.size
			evicted = c.evict(c.maxIdle)
		}
	}
	close(f.done)
	c.mu.Unlock()
	_ = closeAll(evicted)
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
	// The files are unlinked or in the persistent store, so a failure to close
	// loses nothing.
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
