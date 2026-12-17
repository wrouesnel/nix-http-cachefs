# nix-http-cachefs

[![Go Reference](https://pkg.go.dev/badge/github.com/wrouesnel/nix-http-cachefs.svg)](https://pkg.go.dev/github.com/wrouesnel/nix-http-cachefs)

A read-only [afero](https://github.com/spf13/afero) filesystem over Nix HTTP
binary caches. You read store paths from it as if the caches were a local Nix
store: opening `/nix/store/<hash>-<name>/bin/foo` downloads that store object's
NAR and reads `bin/foo` from it.

It is a lightweight way to explore derivations and store contents without a Nix
installation, and can back other tools, such as a FUSE mount of a binary cache.

```go
import cachefs "github.com/wrouesnel/nix-http-cachefs"

cache, _ := url.Parse("https://cache.nixos.org/")
fsys, err := cachefs.New([]*url.URL{cache})
if err != nil {
	return err
}
data, err := afero.ReadFile(fsys, "/nix/store/2kgif7n5hi16qhkrnjnv5swnq9aq3qhj-gcc-14-20241116-libgcc/lib/libgcc_s.so.1")
```

## Behaviour

- **Several caches.** Each store path is looked up in the caches in the order
  given. The first cache whose narinfo and NAR are both intact is used. A missing,
  corrupt or truncated NAR (checked against the narinfo's `NarHash` and `NarSize`)
  moves on to the next cache.
- **Store directory.** Read from the first cache's `nix-cache-info` unless
  `WithStoreDirectory` is given.
- **narinfo files.** A store path with `.narinfo` appended opens the narinfo file
  exactly as the cache served it, without downloading the NAR.
- **Errors.** A path that no cache has fails with an error matching
  `fs.ErrNotExist`. Anything that would write fails with `EROFS`.
- **Compression.** All of Nix's NAR compressions are read: none, bzip2 (also when
  `Compression` is missing), gzip, xz, zstd, lzip, lz4 and brotli.

## Options

| Option | Effect |
|---|---|
| `WithNetrc`, `WithNetrcFile` | HTTP basic auth from netrc content or a netrc file: the entry for the cache's host, or the `default` entry. A malformed file makes `New` fail. |
| `WithPersistentCache(afero.Fs)` | Keep downloaded narinfo files and NARs, and serve repeat requests from them. Only successful responses are kept, and entries are written atomically. |
| `WithTransport` | Replace the HTTP transport. |
| `WithStoreDirectory` | Set the store directory instead of reading `nix-cache-info`. |
| `WithTempDir` | Where downloaded NARs are held. The files are deleted as soon as they are created. |
| `WithNARCacheSize` | How many bytes of NARs to keep after their files are closed (default 256 MiB; 0 keeps none). |
| `WithLogger(*slog.Logger)` | Logging, described below. Nothing is logged by default. |

## Logging

The filesystem logs through a [`log/slog`](https://pkg.go.dev/log/slog) logger,
so any `slog.Handler` can receive its records, including bridges to other
logging systems. For example, with zap:

```go
import "go.uber.org/zap/exp/zapslog"

fsys, err := cachefs.New(caches, cachefs.WithLogger(slog.New(zapslog.NewHandler(zapLogger.Core()))))
```

It logs:

- every HTTP request at debug level (`HTTP request`, with `method` and `url`);
- each cache that couldn't serve a store path (`cache lookup failed`, with
  `cache`, `path` and `error`). This is at debug level when the cache doesn't have
  the path, and at warn level for any other failure, such as a server error or a
  corrupt NAR.

URLs are logged with any password redacted.

## Limitations

- **Whole NARs.** Reading any path in a store object downloads, decompresses
  and checks that object's whole NAR, into a temporary file. Files open at the same
  time share one download. After the last one closes, the NAR is kept for later
  opens, up to `WithNARCacheSize` bytes (256 MiB by default), and the least recently
  used NARs are dropped first. `FS.Close` drops them all. Downloading is limited by
  decompression: Go's xz decoder manages roughly 20 MB/s, while zstd and
  uncompressed NARs are limited by SHA-256 hashing (about 200 MB/s on an AVX2 CPU
  without SHA extensions).
- **No listing of the store directory.** It can't be listed or opened, since binary
  caches have no index of their contents.

## Development

```sh
go run mage.go test       # tests, against a fake cache
go run mage.go lint
go run mage.go style      # or fmt to fix
CACHEFS_NETWORK_TESTS=1 go test ./...   # also read from cache.nixos.org
```

## License

MIT
