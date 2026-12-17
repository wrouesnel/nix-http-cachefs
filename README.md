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

- **Signatures.** Like Nix with `require-sigs`, a store path is only served if
  its narinfo has a valid signature by a trusted key. By default that is
  cache.nixos.org's key (`NixOSCacheKey`). For other caches, give their keys
  with `WithTrustedPublicKeys`, in nix.conf's `name:base64-key` form, or turn
  checking off with `WithoutSignatureVerification`. Every NAR is checked against
  the narinfo's `NarHash` and `NarSize`.
- **Several caches.** Each store path is looked up in the caches in the order
  given. The first cache whose narinfo and NAR are both valid is used: one that
  doesn't have the path, or serves an unsigned, corrupt or truncated one, moves
  on to the next.
- **Store directory.** Taken from `WithStoreDirectory`, or else from the first
  cache whose `nix-cache-info` can be read. A cache whose `nix-cache-info`
  names another store directory is never used. A failure to read it is not
  remembered, so the next request tries again.
- **Symlinks.** They are followed across store objects, absolute or relative,
  as in a real store, so a `buildEnv` symlink farm reads as expected. A link
  outside the store directory doesn't exist. More than 40 links in one lookup
  fails with `ELOOP`. `Lstat` (afero's `LstatIfPossible`) and `Readlink`
  (`ReadlinkIfPossible`) see links themselves.
- **narinfo files.** `<store dir>/<hash>.narinfo` and a store path with
  `.narinfo` appended both open the narinfo exactly as the cache served it,
  without downloading the NAR. A store object whose own name ends in
  `.narinfo` is still reachable: the name is only taken for a narinfo when the
  narinfo is for exactly that store path.
- **Errors.** A path that no cache has fails with an error matching
  `fs.ErrNotExist`. If any cache failed in another way, such as a server error,
  timeout or bad signature, the error doesn't match `fs.ErrNotExist` and lists
  each cache's error. Anything that would write fails with `EROFS`.
- **Compression.** All of Nix's NAR compressions are read: none, bzip2 (also when
  `Compression` is missing), gzip, xz, zstd, lzip, lz4 and brotli.
- **io/fs.** `afero.NewIOFS(fsys)` works, with unrooted names
  (`nix/store/...`), as does `afero.NewHttpFs`.

## Untrusted caches

A cache server is treated as untrusted beyond what the trusted keys vouch for:

- Credentials from netrc are only sent to the cache's own origin (scheme, host
  and port). A narinfo `URL` on another origin is refused, and a redirect to
  another origin is followed without the `Authorization` header.
- Responses are size-limited: narinfo and `nix-cache-info` to 1 MiB, a download
  to its narinfo's `FileSize` (or a bound derived from `NarSize`), and the
  decompressed NAR to its `NarSize`, so a decompression bomb stops early.
  `WithMaxNARSize` refuses NARs over a given size before downloading them.
- A server that sends nothing for `WithStallTimeout` (a minute by default) is
  abandoned. `OpenContext` and `StatContext` take a context to cancel a lookup.
- Only `http` and `https` cache URLs are accepted.

## Options

| Option | Effect |
|---|---|
| `WithTrustedPublicKeys(keys...)` | Trust these keys instead of `NixOSCacheKey`. `New` fails on a malformed key. |
| `WithoutSignatureVerification` | Serve narinfo files without checking signatures. |
| `WithNetrc`, `WithNetrcFile` | HTTP basic auth from netrc content or a netrc file: the entry for the cache's host (case-insensitive), or the `default` entry. A malformed file makes `New` fail, with the line number. |
| `WithPersistentCache(afero.Fs)` | Keep verified narinfo files and decompressed NARs, and serve repeat requests from them, also across processes. See below. |
| `WithTransport` | Replace the HTTP transport. |
| `WithStallTimeout` | How long a request may go without receiving data (default 1 minute; 0 for none). |
| `WithMaxNARSize` | Refuse store objects whose NAR is bigger than this (default: no limit). |
| `WithStoreDirectory` | Set the store directory instead of reading `nix-cache-info`. |
| `WithTempDir` | Where downloaded NARs are held. The files are deleted as soon as they are created. |
| `WithNARCacheSize` | How many bytes of NARs to keep after their files are closed (default 256 MiB; 0 keeps none). |
| `WithLogger(*slog.Logger)` | Logging, described below. Nothing is logged by default. |

### Persistent cache

The persistent cache holds:

- `narinfo/<cache>/<hash>.narinfo`: each narinfo, under its cache's escaped URL
  (scheme, host, port and path), so caches never share narinfo files;
- `nar/<NarHash>.nar`: each NAR, decompressed, named by its SHA-256 `NarHash`,
  and so shared between caches.

Only data that passed every check is stored, and it is checked again when it is
read back: a narinfo's signature and a NAR's size against the narinfo. A bad
entry is fetched again. Files are written to a temporary file, synced and
renamed into place, so readers never see partial ones, and temporary files left
over a day by a crashed process are removed. Failing to write the cache, for
example on a read-only filesystem, is logged and otherwise ignored.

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
  `cache`, `digest` and `error`). This is at debug level when the cache doesn't
  have the path, and at warn level for any other failure, such as a server
  error, a bad signature or a corrupt NAR;
- persistent cache writes that failed, at warn level.

URLs are logged with any password redacted.

## Limitations

- **Whole NARs.** Reading any path in a store object downloads, decompresses
  and checks that object's whole NAR, into a temporary file. Files open at the same
  time share one download. After the last one closes, the NAR is kept for later
  opens, up to `WithNARCacheSize` bytes (256 MiB by default), and the least recently
  used NARs are dropped first. `FS.Close` drops them all. Downloading is limited by
  decompression: Go's xz decoder manages roughly 20 MB/s, while zstd and
  uncompressed NARs are limited by SHA-256 hashing (about 170 MB/s on an AVX2 CPU
  without SHA extensions).
- **No listing of the store directory.** It can't be listed or opened, since binary
  caches have no index of their contents.
- **Not on Windows.** NARs are held in temporary files that are deleted while
  open, which Windows doesn't allow, so opening a store path fails there.

## Development

```sh
go run mage.go test       # tests, against a fake cache
go run mage.go lint
go run mage.go style      # or fmt to fix
CACHEFS_NETWORK_TESTS=1 go test ./...   # also read from cache.nixos.org
```

## License

MIT
