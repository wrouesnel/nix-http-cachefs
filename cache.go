package cachefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	nix "github.com/wrouesnel/go-nix"
)

// maxMetadataSize caps the size of nix-cache-info and narinfo files. Real ones
// are a few kilobytes even with thousands of references.
const maxMetadataSize = 1 << 20

// binaryCache is one configured cache.
type binaryCache struct {
	// url is the cache's root, ending in a slash.
	url *url.URL
	// origin is scheme://host:port, the only place credentials are sent.
	origin string
	creds  *netrcCredentials

	mu   sync.Mutex
	info *nix.CacheInfo // nil until fetched successfully
}

func newBinaryCache(u *url.URL, netrc *netrc) (*binaryCache, error) {
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("cache URL %s: scheme must be http or https", u.Redacted())
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("cache URL %s: no host", u.Redacted())
	}
	root := *u
	// NAR URLs in a narinfo are relative to the cache root, so the root must
	// end in a slash for url.ResolveReference to keep its path.
	if !strings.HasSuffix(root.Path, "/") {
		root.Path += "/"
		if root.RawPath != "" {
			root.RawPath += "/"
		}
	}
	c := &binaryCache{url: &root, origin: origin(&root)}
	if netrc != nil {
		if creds, ok := netrc.lookup(root.Hostname()); ok {
			c.creds = &creds
		}
	}
	return c, nil
}

// origin returns scheme://host:port for u, with the default port filled in.
func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return strings.ToLower(u.Scheme) + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// errStalled is the cause of a request cancelled for making no progress.
var errStalled = errors.New("no data received within the stall timeout")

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

// tooLargeError is returned when a response is bigger than allowed.
type tooLargeError struct {
	url   string
	limit int64
}

func (e *tooLargeError) Error() string {
	return fmt.Sprintf("GET %s: response larger than %d bytes", e.url, e.limit)
}

// body is a response body that enforces a size limit and keeps the stall
// timer from firing while data arrives.
type body struct {
	rc       io.ReadCloser
	remain   int64 // bytes still allowed
	limitErr error
	timer    *time.Timer
	stall    time.Duration
	ctx      context.Context
	cancel   context.CancelCauseFunc
}

func (b *body) Read(p []byte) (int, error) {
	if b.remain == 0 {
		// Anything more is over the limit.
		var one [1]byte
		if n, _ := b.rc.Read(one[:]); n > 0 {
			return 0, b.limitErr
		}
		return 0, io.EOF
	}
	if int64(len(p)) > b.remain {
		p = p[:b.remain]
	}
	n, err := b.rc.Read(p)
	b.remain -= int64(n)
	if n > 0 && b.timer != nil {
		b.timer.Reset(b.stall)
	}
	if err != nil && context.Cause(b.ctx) == errStalled {
		err = errStalled
	}
	return n, err
}

func (b *body) Close() error {
	if b.timer != nil {
		b.timer.Stop()
	}
	err := b.rc.Close()
	b.cancel(nil)
	return err
}

// get fetches u, which must be in cache c, and returns its body if the response
// is 200. The body fails once more than limit bytes are read, and the request
// is cancelled if no data arrives for the stall timeout.
func (fsys *FS) get(ctx context.Context, c *binaryCache, u *url.URL, limit int64) (io.ReadCloser, error) {
	if origin(u) != c.origin {
		// A narinfo naming another host must not be able to make us send this
		// cache's credentials there, or fetch from it on this cache's behalf.
		return nil, fmt.Errorf("URL %s is not on cache %s", u.Redacted(), c.url.Redacted())
	}
	fsys.logger.DebugContext(ctx, "HTTP request", "method", http.MethodGet, "url", u.Redacted())

	ctx, cancel := context.WithCancelCause(ctx)
	var timer *time.Timer
	if stall := fsys.opts.stallTimeout; stall > 0 {
		timer = time.AfterFunc(stall, func() { cancel(errStalled) })
	}
	fail := func(err error) (io.ReadCloser, error) {
		if timer != nil {
			timer.Stop()
		}
		if context.Cause(ctx) == errStalled {
			err = fmt.Errorf("GET %s: %w", u.Redacted(), errStalled)
		}
		cancel(nil)
		return nil, err
	}

	req := (&http.Request{
		Method: http.MethodGet,
		URL:    u,
		Header: make(http.Header),
		Host:   u.Host,
	}).WithContext(ctx)
	if c.creds != nil {
		req.SetBasicAuth(c.creds.login, c.creds.password)
	}
	resp, err := fsys.client.Do(req)
	if err != nil {
		return fail(err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return fail(&statusError{url: u.Redacted(), status: resp.Status, code: resp.StatusCode})
	}
	return &body{
		rc:       resp.Body,
		remain:   limit,
		limitErr: &tooLargeError{url: u.Redacted(), limit: limit},
		timer:    timer,
		stall:    fsys.opts.stallTimeout,
		ctx:      ctx,
		cancel:   cancel,
	}, nil
}

// checkRedirect keeps redirects from carrying credentials to another origin.
// Go already drops them for another domain, but not for another port or a
// switch from https to http on the same host.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if origin(req.URL) != origin(via[0].URL) {
		req.Header.Del("Authorization")
	}
	return nil
}

// readSmall reads a small metadata file from a cache.
func (fsys *FS) readSmall(ctx context.Context, c *binaryCache, u *url.URL) ([]byte, error) {
	b, err := fsys.get(ctx, c, u, maxMetadataSize)
	if err != nil {
		return nil, err
	}
	defer b.Close()
	return io.ReadAll(b)
}

// cacheInfo returns the cache's nix-cache-info, fetching it the first time it
// is needed. Only success is remembered, so a failure is retried next time. A
// cache without a nix-cache-info file is taken to serve the default store.
func (fsys *FS) cacheInfo(ctx context.Context, c *binaryCache) (*nix.CacheInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.info != nil {
		return c.info, nil
	}
	info := &nix.CacheInfo{StoreDirectory: nix.DefaultStoreDirectory}
	data, err := fsys.readSmall(ctx, c, c.url.JoinPath(nix.CacheInfoName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", nix.CacheInfoName, err)
	default:
		if err := info.UnmarshalText(data); err != nil {
			return nil, fmt.Errorf("read %s from %s: %w", nix.CacheInfoName, c.url.Redacted(), err)
		}
	}
	c.info = info
	return info, nil
}
