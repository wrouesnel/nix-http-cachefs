package cachefs

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/spf13/afero"
	nix "github.com/wrouesnel/go-nix"
)

// NixOSCacheKey is the public key that signs cache.nixos.org, trusted unless
// [WithTrustedPublicKeys] says otherwise.
const NixOSCacheKey = "cache.nixos.org-1:6NCHdD59X431o0gWypbMrAURkbJ16ZPMQFGspcDShjY="

// DefaultStallTimeout is the default for [WithStallTimeout].
const DefaultStallTimeout = time.Minute

type options struct {
	netrc            *netrc
	logger           *slog.Logger
	transport        http.RoundTripper
	persistentCache  afero.Fs
	storeDirectory   nix.StoreDirectory
	tempDir          string
	narCacheSize     int64
	maxNARSize       int64
	stallTimeout     time.Duration
	verifySignatures bool
	trustedKeyNames  []string
	trustedKeys      []*nix.PublicKey // parsed from trustedKeyNames by New
}

func defaultOptions() options {
	return options{
		narCacheSize:     DefaultNARCacheSize,
		stallTimeout:     DefaultStallTimeout,
		verifySignatures: true,
		trustedKeyNames:  []string{NixOSCacheKey},
	}
}

// parseTrustedKeys parses the trusted keys, for New.
func (opts *options) parseTrustedKeys() error {
	opts.trustedKeys = opts.trustedKeys[:0]
	for _, s := range opts.trustedKeyNames {
		k, err := nix.ParsePublicKey(s)
		if err != nil {
			return fmt.Errorf("trusted public key: %w", err)
		}
		opts.trustedKeys = append(opts.trustedKeys, k)
	}
	return nil
}

// Option configures a filesystem created by [New].
type Option func(opts *options) error

// WithLogger sets the logger. Any [slog.Handler] can receive the records,
// including bridges to other logging systems. By default nothing is logged.
func WithLogger(logger *slog.Logger) Option {
	return func(opts *options) error {
		opts.logger = logger
		return nil
	}
}

// WithTrustedPublicKeys sets the keys whose signatures on narinfo files are
// trusted, replacing the default, [NixOSCacheKey]. Keys are written as in
// nix.conf's trusted-public-keys: "name:base64-key". As with Nix's
// require-sigs, a store path is only served if its narinfo has a valid
// signature by one of them.
func WithTrustedPublicKeys(keys ...string) Option {
	return func(opts *options) error {
		if len(keys) == 0 {
			return errors.New("no trusted public keys given")
		}
		opts.trustedKeyNames = keys
		opts.verifySignatures = true
		return nil
	}
}

// WithoutSignatureVerification serves store paths whether or not their narinfo
// files are signed. Then any configured cache, and anyone able to tamper with
// its traffic, can serve arbitrary content for any store path.
func WithoutSignatureVerification() Option {
	return func(opts *options) error {
		opts.verifySignatures = false
		return nil
	}
}

// WithNetrcFile reads HTTP basic auth credentials for the caches from a netrc
// file. A cache's credentials are its host's entry, or the default entry, and
// are only sent to that cache's scheme, host and port. [New] fails if the file
// can't be read or parsed.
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

// WithNetrc reads HTTP basic auth credentials from netrc content, as for
// [WithNetrcFile].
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

// WithStallTimeout sets how long a request may go without receiving any data,
// waiting for the response or during the body, before it fails. The default is
// [DefaultStallTimeout]; 0 means no limit.
func WithStallTimeout(d time.Duration) Option {
	return func(opts *options) error {
		if d < 0 {
			return fmt.Errorf("stall timeout %v is negative", d)
		}
		opts.stallTimeout = d
		return nil
	}
}

// WithPersistentCache keeps verified narinfo files and NARs in fsys, so later
// filesystems and processes using the same fsys don't download them again.
// Give it a directory of its own, such as afero.NewBasePathFs(afero.NewOsFs(),
// dir). NARs are stored decompressed, and nothing is ever removed: the caller
// manages its size. Failures to store are logged and otherwise ignored.
func WithPersistentCache(fsys afero.Fs) Option {
	return func(opts *options) error {
		opts.persistentCache = fsys
		return nil
	}
}

// WithStoreDirectory sets the store directory instead of reading it from the
// caches' nix-cache-info files.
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
// don't fetch them again. The least recently used are dropped first. The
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

// WithMaxNARSize refuses to fetch NARs bigger than bytes, as the narinfo gives
// their size. The default, 0, means no limit.
func WithMaxNARSize(bytes int64) Option {
	return func(opts *options) error {
		if bytes < 0 {
			return fmt.Errorf("maximum NAR size %d is negative", bytes)
		}
		opts.maxNARSize = bytes
		return nil
	}
}
