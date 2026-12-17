package cachefs

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"

	"github.com/spf13/afero"
)

// CachingRoundTripper stores successful GET responses in Cache and serves later
// requests for the same URL from it without contacting the server.
//
// It is not a general HTTP cache: it assumes, as holds for Nix binary caches,
// that the content at a URL never changes. Only 200 responses are stored, and
// they are keyed by host and path; the query string and headers are ignored.
// Entries are written to a temporary file and renamed into place once complete,
// so an interrupted download is never served.
type CachingRoundTripper struct {
	// Cache holds the stored responses.
	Cache afero.Fs
	// Next performs requests that miss the cache. If nil, [http.DefaultTransport] is used.
	Next http.RoundTripper
}

func (c *CachingRoundTripper) next() http.RoundTripper {
	if c.Next == nil {
		return http.DefaultTransport
	}
	return c.Next
}

// cachePath returns where the response for a URL is stored. path.Clean on a
// rooted path cannot climb above the root.
func cachePath(request *http.Request) string {
	return path.Join("/", request.URL.Host, path.Clean("/"+request.URL.Path))
}

// RoundTrip implements [http.RoundTripper].
func (c *CachingRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method != http.MethodGet {
		return c.next().RoundTrip(request)
	}

	key := cachePath(request)
	if resp, err := c.cachedResponse(request, key); err == nil {
		return resp, nil
	}

	resp, err := c.next().RoundTrip(request)
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	defer resp.Body.Close()

	if err := c.store(key, resp.Body); err != nil {
		return nil, fmt.Errorf("persistent cache: store %s: %w", request.URL.Redacted(), err)
	}
	return c.cachedResponse(request, key)
}

func (c *CachingRoundTripper) cachedResponse(request *http.Request, key string) (*http.Response, error) {
	fh, err := c.Cache.Open(key)
	if err != nil {
		return nil, err
	}
	info, err := fh.Stat()
	if err != nil || !info.Mode().IsRegular() {
		fh.Close()
		return nil, errors.Join(errors.New("not a cached response"), err)
	}
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Length": []string{strconv.FormatInt(info.Size(), 10)}},
		Body:          fh,
		ContentLength: info.Size(),
		Request:       request,
	}, nil
}

func (c *CachingRoundTripper) store(key string, body io.Reader) error {
	dir := path.Dir(key)
	if err := c.Cache.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := afero.TempFile(c.Cache, dir, "."+path.Base(key)+".tmp-*")
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(tmp, body)
	closeErr := tmp.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = c.Cache.Remove(tmp.Name())
		return err
	}
	if err := c.Cache.Rename(tmp.Name(), key); err != nil {
		_ = c.Cache.Remove(tmp.Name())
		return err
	}
	return nil
}

var _ http.RoundTripper = (*CachingRoundTripper)(nil)
