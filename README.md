# simplecloud

A tiny Go package for reading and writing objects across different storage backends with a unified interface.

## Installation

```sh
go get github.com/mtgban/simplecloud
```

## Supported Backends

| Backend | Read | Write | Constructor |
|---------|------|-------|-------------|
| Local filesystem | ✓ | ✓ | `&FileBucket{}`, or `&FileBucket{Root: dir}` |
| HTTP/HTTPS | ✓ | — | `NewHTTPBucket(client, baseURL)` |
| Backblaze B2 | ✓ | ✓ | `NewB2Client(ctx, accessKey, secretKey, bucket)` |
| Google Cloud Storage | ✓ | ✓ | `NewGCSClient(ctx, serviceAccountFile, bucket)` |
| Amazon S3 | ✓ | ✓ | `NewS3Client(ctx, accessKey, secretKey, bucket, endpoint, region)` |

## Usage

All backends implement the same interface:

```go
type Reader interface {
    NewReader(context.Context, string) (io.ReadCloser, error)
}

type Writer interface {
    NewWriter(context.Context, string) (io.WriteCloser, error)
}
```

### Reading from GCS

```go
bucket, err := simplecloud.NewGCSClient(ctx, "service-account.json", "my-bucket")
if err != nil {
    log.Fatal(err)
}

reader, err := bucket.NewReader(ctx, "path/to/file.txt")
if err != nil {
    log.Fatal(err)
}
defer reader.Close()

data, err := io.ReadAll(reader)
```

### Writing to B2

```go
bucket, err := simplecloud.NewB2Client(ctx, accessKey, secretKey, "my-bucket")
if err != nil {
    log.Fatal(err)
}

writer, err := bucket.NewWriter(ctx, "path/to/file.txt")
if err != nil {
    log.Fatal(err)
}

_, err = writer.Write([]byte("hello world"))
if err != nil {
    writer.Close()
    log.Fatal(err)
}

if err := writer.Close(); err != nil {
    log.Fatal(err)  // important: Close() flushes to cloud storage
}
```

### HTTP base paths

The base URL passed to `NewHTTPBucket` may include a path prefix, which is
preserved on every request; the per-call path is joined onto it. For example, a
base of `https://host/v1` reading `/data.json` requests
`https://host/v1/data.json`. Any credentials in the base URL are reused and
redacted from error messages.

### A local directory as a bucket

A `FileBucket` with a `Root` resolves every path inside that directory, so a
directory laid out like a bucket can stand in for it, with no `chdir`:

```go
bucket := &simplecloud.FileBucket{Root: "/srv/dumps"}

for obj, err := range bucket.List(ctx, "magic/") {
    if err != nil {
        log.Fatal(err)
    }
    // obj.Key is "magic/...", relative to Root, as B2 would return it.
    r, err := simplecloud.InitReader(ctx, bucket, obj.Key)
    if err != nil {
        log.Fatal(err)
    }
    // ...
    r.Close()
}
```

A leading slash is ignored, as on the cloud backends, so `/magic/x.json.xz`
and `magic/x.json.xz` name the same file. A path that would leave `Root`,
through `..` or a symbolic link, is refused with an error. `NewWriter` creates
any missing directories, `Root` included. A `FileBucket` without a `Root`
takes every path exactly as given, relative to the working directory or
absolute.

## Transparent Compression

Use `InitReader` and `InitWriter` to automatically handle compressed files based on extension:

| Extension | Compression |
|-----------|-------------|
| `.gz` | gzip |
| `.bz2` | bzip2 |
| `.xz` | xz/lzma |

```go
// Automatically decompresses .gz file
reader, err := simplecloud.InitReader(ctx, bucket, "data.json.gz")
if err != nil {
    log.Fatal(err)
}
defer reader.Close()
// reader yields decompressed data

// Automatically compresses to .xz
writer, err := simplecloud.InitWriter(ctx, bucket, "output.json.xz")
if err != nil {
    log.Fatal(err)
}
// writes are compressed before storage
```

## Copying Between Backends

Copy files between any backends, with automatic compression/decompression:

```go
src, _ := simplecloud.NewGCSClient(ctx, "sa.json", "source-bucket")
dst, _ := simplecloud.NewB2Client(ctx, key, secret, "dest-bucket")

// Copy and transcode: decompress gzip, recompress as xz
n, err := simplecloud.Copy(ctx, src, dst, "input.json.gz", "output.json.xz")
if err != nil {
    log.Fatal(err)
}
fmt.Printf("copied %d bytes\n", n)
```

If the transfer fails partway, `Copy` aborts the destination instead of closing
it. This matters because `Close()` is what commits an object on every cloud
backend — closing a failed transfer would publish a truncated object that later
readers cannot distinguish from a good one. The `FileBucket`, `B2Bucket`,
`GCSBucket`, and `S3Bucket` writers all support this via the `Aborter`
interface; a custom destination that doesn't implement it is closed instead, and
retains whatever was written.

## Opening by URL

`Open` picks a backend from the path's scheme so callers don't have to
construct one, applying transparent decompression via `InitReader`:

| Scheme | Backend |
|--------|---------|
| (none) | Local filesystem |
| `http`, `https` | HTTP(S) |
| `b2` | Backblaze B2 (host is the bucket name) |
| `s3` | Amazon S3 / S3-compatible (host is the bucket name) |
| `gs` | Google Cloud Storage (host is the bucket name) |

Backend-specific configuration — credentials, the HTTP client, endpoints,
concurrency — is passed with functional options, so the package never sources
credentials on its own:

```go
r, err := simplecloud.Open(ctx, "b2://my-bucket/data/report.json.xz",
    simplecloud.WithB2Credentials(keyID, appKey),
    simplecloud.WithConcurrentDownloads(8),
)
if err != nil {
    log.Fatal(err)
}
defer r.Close()
// r yields decompressed data

// S3-compatible (e.g. Cloudflare R2):
r, err = simplecloud.Open(ctx, "s3://my-bucket/data/report.json.gz",
    simplecloud.WithS3Credentials(accessKey, secretKey),
    simplecloud.WithS3Endpoint("https://<account>.r2.cloudflarestorage.com"),
)

// A local path needs no options and no scheme:
r, err = simplecloud.Open(ctx, "/data/report.json.gz")
```

For any other scheme — or to control client lifecycle instead of the per-call
client the `s3` and `gs` schemes create — supply a resolver. It is consulted
before the built-in schemes (so it can also override them); returning
`(nil, nil)` falls through:

```go
gcs, _ := simplecloud.NewGCSClient(ctx, "sa.json", "my-bucket") // closed by you
r, err := simplecloud.Open(ctx, "gs://my-bucket/data/report.json.gz",
    simplecloud.WithResolver(func(_ context.Context, scheme, host string) (simplecloud.Reader, error) {
        if scheme == simplecloud.SchemeGCS {
            return gcs, nil
        }
        return nil, nil
    }),
)
```

## Limitations

This is a lightweight helper, and some operations are not covered:

- No retry logic or exponential backoff
- No ACL or permission management
- No multipart upload configuration
- Context cancellation doesn't interrupt local file operations
- Cloud clients aren't exposed for cleanup (create short-lived or manage externally)

For advanced use cases, use the underlying SDKs directly:
- [cloud.google.com/go/storage](https://pkg.go.dev/cloud.google.com/go/storage)
- [github.com/Backblaze/blazer/b2](https://pkg.go.dev/github.com/Backblaze/blazer/b2)
- [github.com/aws/aws-sdk-go-v2](https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/welcome.html)

## Listing

The three cloud backends and the local filesystem backend implement the
optional `Lister` interface. Listing is flat (no delimiter) and pages
internally, so breaking out of the loop stops the requests:

```go
bucket, err := simplecloud.NewB2Client(ctx, keyID, appKey, "my-bucket")
if err != nil {
    log.Fatal(err)
}

for obj, err := range bucket.List(ctx, "magic/") {
    if err != nil {
        log.Fatal(err)
    }
    fmt.Println(obj.Key, obj.Size, obj.LastModified)
}
```

`HTTPBucket` does not implement it: HTTP has no listing operation. `Size` is
the stored (compressed) size, and `LastModified` means slightly different
things per backend; see [SPECIFICATIONS.md §10](SPECIFICATIONS.md).

`FileBucket` implements `Lister` too. With a `Root`, its keys are relative to
that directory and slash-separated, exactly as a bucket's are. Without one,
`prefix` and every `Key` it returns are filesystem paths exactly as
`NewReader` takes them, not bucket-relative keys, so a leading slash is
significant rather than stripped. See
[SPECIFICATIONS.md §10.4](SPECIFICATIONS.md).

## Deleting

The same four backends implement the optional `Deleter` interface; `HTTPBucket`
does not. Deleting an object that does not exist succeeds, and the path is
taken exactly as `NewWriter` takes it, so a path that was written deletes what
it wrote:

```go
if d, ok := bucket.(simplecloud.Deleter); ok {
    if err := d.Delete(ctx, "magic/old.json.xz"); err != nil {
        log.Fatal(err)
    }
}
```

On B2, `Delete` removes every version of the name rather than only the newest,
which would bring back the previous upload. On a versioned S3 or GCS bucket the
older versions stay. See [SPECIFICATIONS.md §11](SPECIFICATIONS.md).

## Further documentation

- [SPECIFICATIONS.md](SPECIFICATIONS.md) — the behaviour contract: path and
  key handling, compression, abort semantics, error wrapping, and what is
  explicitly not guaranteed.
- [AGENTS.md](AGENTS.md) — for anyone changing this repo: the required
  checks, and the invariants that must not be broken (several exist because
  breaking them corrupted production data).
- [todo/](todo/) — known improvements that are deliberately not done yet,
  each with its reasoning and blockers.

## License

MIT
