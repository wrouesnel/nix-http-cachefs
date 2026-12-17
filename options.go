package cachefs

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
)

type options struct {
	netrc          *netrc
	logger         *slog.Logger
	transport      http.RoundTripper
	cache          afero.Fs
	storeDirectory nix.StoreDirectory
	tempDir        string
	narCacheSize   int64
}

// Option configures a filesystem created by [New].
type Option func(opts *options) error

// WithLogger sets the logger used for debug and error messages.
// By default nothing is logged.
func WithLogger(logger *slog.Logger) Option {
	return func(opts *options) error {
		opts.logger = logger
		return nil
	}
}

// WithNetrcFile reads HTTP basic auth credentials for the caches from a netrc file.
// [New] fails if the file cannot be read or parsed.
func WithNetrcFile(path string) Option {
	return func(opts *options) error {
		content, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("netrc file %q: %w", path, err)
		}
		parsed, err := parseNetrc(string(content))
		if err != nil {
			return fmt.Errorf("netrc file %q: %w", path, err)
		}
		opts.netrc = parsed
		return nil
	}
}

// WithNetrc reads HTTP basic auth credentials for the caches from netrc content.
// [New] fails if the content cannot be parsed.
func WithNetrc(content string) Option {
	return func(opts *options) error {
		parsed, err := parseNetrc(content)
		if err != nil {
			return fmt.Errorf("netrc: %w", err)
		}
		opts.netrc = parsed
		return nil
	}
}

// WithTransport replaces the HTTP transport. The default is [http.DefaultTransport].
func WithTransport(transport http.RoundTripper) Option {
	return func(opts *options) error {
		opts.transport = transport
		return nil
	}
}

// WithPersistentCache stores successful responses from the caches in cache and
// serves later requests for the same URLs from it. See [CachingRoundTripper].
func WithPersistentCache(cache afero.Fs) Option {
	return func(opts *options) error {
		opts.cache = cache
		return nil
	}
}

// WithStoreDirectory sets the store directory instead of reading it from the
// first cache's nix-cache-info file.
func WithStoreDirectory(dir string) Option {
	return func(opts *options) error {
		cleaned, err := nix.CleanStoreDirectory(dir)
		if err != nil {
			return fmt.Errorf("store directory: %w", err)
		}
		opts.storeDirectory = cleaned
		return nil
	}
}

// WithTempDir sets the directory for the temporary files that hold downloaded
// NARs. The default is [os.TempDir]. The files are deleted as soon as they are
// created, so they never outlive the process.
func WithTempDir(dir string) Option {
	return func(opts *options) error {
		opts.tempDir = dir
		return nil
	}
}

// WithNARCacheSize sets how many bytes of downloaded NARs to keep after the
// last file open in them is closed, so later opens of the same store paths
// don't download them again. The least recently used are dropped first. The
// default is [DefaultNARCacheSize]; 0 keeps none. NARs are held in temporary
// files (see [WithTempDir]), so this is disk space, or memory if the temporary
// directory is a tmpfs. Files open at the same time always share one download.
func WithNARCacheSize(bytes int64) Option {
	return func(opts *options) error {
		if bytes < 0 {
			return fmt.Errorf("NAR cache size %d is negative", bytes)
		}
		opts.narCacheSize = bytes
		return nil
	}
}
