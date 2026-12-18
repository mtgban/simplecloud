# SPECIFICATIONS

The behaviour contract of `github.com/mtgban/simplecloud`. Where a statement
here was established by experiment rather than by reading a vendor's
documentation, it says so.

## 1. Scope

One interface over five storage backends for whole-object reads and writes,
with transparent compression driven by the path extension.

Listing and deleting are available on the three cloud backends and the
local filesystem backend via the optional `Lister` (§10) and `Deleter` (§11)
interfaces.

Deliberately **not** provided: copying server-side, ACL or
permission management, metadata or content-type control, multipart tuning,
retries or backoff, and resumable transfers. Callers needing those use the
underlying SDKs directly.

## 2. Interfaces

```go
type Reader interface {
    NewReader(context.Context, string) (io.ReadCloser, error)
}

type Writer interface {
    NewWriter(context.Context, string) (io.WriteCloser, error)
}

type ReadWriter interface { Reader; Writer }

type Aborter interface { Abort() error }

type Lister interface {
    List(ctx context.Context, prefix string) iter.Seq2[ObjectInfo, error]
}

type Deleter interface {
    Delete(ctx context.Context, path string) error
}
```

A backend implements `Reader`, `Writer`, or both. `Aborter`, `Lister` and
`Deleter` are optional capability interfaces, reached by type assertion; they
are described in §6, §10 and §11.

### 2.1 Lifecycle

- The caller closes every `io.ReadCloser` returned.
- The caller closes every `io.WriteCloser` returned. **On the cloud
  backends `Close` is what commits the object**; a writer that is never
  closed publishes nothing.
- A `Close` error is meaningful on writers and must be checked: for S3 it
  carries the upload result, because the upload runs in a background
  goroutine.

## 3. Backends

| Backend | Read | Write | Constructor |
|---|---|---|---|
| Local filesystem | ✓ | ✓ | `&FileBucket{}`, or `&FileBucket{Root: dir}` |
| HTTP / HTTPS | ✓ | — | `NewHTTPBucket(client, baseURL)` |
| Backblaze B2 | ✓ | ✓ | `NewB2Client(ctx, keyID, appKey, bucket)` |
| Google Cloud Storage | ✓ | ✓ | `NewGCSClient(ctx, serviceAccountFile, bucket)` |
| Amazon S3 / compatible | ✓ | ✓ | `NewS3Client(ctx, accessKey, secretKey, bucket, endpoint, region)` |

### 3.1 Local filesystem

Without a `Root`, every path is used exactly as given, relative to the
working directory or absolute.

With `Root` set, every path is resolved inside that directory, so a
directory laid out like a bucket stands in for one:

- A leading slash is ignored, as on the cloud backends (§4): `/magic/x` and
  `magic/x` name the same file.
- A path that would leave `Root` is refused with an error, whether through
  `..` or through a symbolic link. Paths are resolved with `os.Root`, which
  follows a link only when its target is relative and stays inside `Root`,
  so an absolute link is refused even when it points back inside.
- `Root` is opened afresh on every call, and nothing is held open between
  calls.

`NewWriter` creates missing parent directories with mode `0755`, `Root`
included, and truncates any existing file. The `ctx` parameter is accepted
to satisfy the interface and is unused: local file operations are not
cancellable. The returned writer implements `Aborter`.

### 3.2 HTTP

Read-only. The per-call path is **joined onto** the base URL, so a base of
`https://host/v1` reading `/obj.gz` requests `https://host/v1/obj.gz`.
Scheme, host and any userinfo credentials are reused for every request; the
bucket's base URL is never mutated. Non-2xx responses become an error with
the URL redacted. Up to 64 KiB of the body is drained first so the
connection can be reused; a longer body closes the connection instead, since
the server, not this package, decides how long an error body is.
A nil client at construction becomes `http.DefaultClient`.

### 3.3 Backblaze B2

`ConcurrentDownloads` sets the number of parallel range requests; zero uses
blazer's default. Writers are created with `b2.WithCancelOnError` — see §6.3.
That option needs blazer v0.9.0 or later: earlier releases panic where they
should return an error (Backblaze/blazer#54), in `Close` when an upload under
the 100 MB large-file threshold is refused, times out or is aborted, and in
`Write` when `b2_start_large_file` fails for a larger one.

### 3.4 Google Cloud Storage

An empty `serviceAccountFile` uses Application Default Credentials. A
non-empty one is declared as a service account
(`option.WithAuthCredentialsFile(option.ServiceAccount, …)`).

**Measured:** declaring the type is presently a no-op. The storage client
resolves credentials through `DetectDefault`, which reads the file but
discards the declared type (`internal/creds.go` passes `credsFile, _`); only
the older `baseCreds` path forwards it. Feeding an `authorized_user` file
and an `external_account` file naming an executable through both the
deprecated and current option produces byte-identical errors. The statement
is therefore an expectation, not an enforced guarantee.

The underlying `*storage.Client` is not exposed and is never closed.

### 3.5 Amazon S3 and S3-compatible

`region` defaults to `"auto"`. A non-empty `endpoint` also enables
path-style addressing, which is what R2 and MinIO need. Both keys empty
falls back to the default AWS credential chain.

Writes stream through an `io.Pipe` into a background `manager.Uploader`, so
payloads are not buffered whole in memory. `Close` blocks until the upload
finishes and returns its error.

## 4. Path and key handling

`InitReader`, `InitWriter`, `Copy` and `Open` all reduce their path argument
to a storage key with `cleanPath`:

1. Everything from the first `?` onward is dropped (a presigned-URL
   signature, typically).
2. If the remainder contains `://`, the scheme and authority are removed and
   the key is everything from the first `/` of the path onward, leading
   slash included. A URL with an authority but no path yields `""`.
3. Otherwise the path is used unchanged.

`cleanPath` deliberately does **not** use `url.Parse`, which rejects a bare
`%` and treats `#...` as a fragment. Both characters are legal in keys and
must survive.

Each cloud backend then strips leading slashes from the key. This is
required, not cosmetic — see AGENTS.md §4.
A `FileBucket` with a `Root` strips them too, since `os.Root` refuses an
absolute name; one without keeps them, since there a leading slash makes the
path absolute.

### 4.1 Worked examples

| Input | Key passed to the backend |
|---|---|
| `magic/x.json.xz` | `magic/x.json.xz` |
| `/magic/x.json.xz` | `/magic/x.json.xz`, then `magic/x.json.xz` on B2/S3/GCS and a rooted `FileBucket` |
| `b2://bucket/magic/x.json.xz` | `/magic/x.json.xz` → `magic/x.json.xz` |
| `https://host/v1/obj.gz?sig=abc` | `/v1/obj.gz` |
| `/data/50%off.json.gz` | unchanged — `%` preserved |
| `report#3.json.gz` | unchanged — `#` preserved |
| `2024:report.gz` | unchanged — not treated as a scheme |
| `b2://bucket` | `""` |

## 5. Compression

Selected by suffix on the cleaned key, for both directions:

| Suffix | Codec | Read | Write |
|---|---|---|---|
| `.gz` | gzip | `compress/gzip` | `compress/gzip` |
| `.bz2` | bzip2 | `compress/bzip2` | `dsnet/compress/bzip2` |
| `.xz` | xz / LZMA2 | `xi2/xz` | `ulikunitz/xz` |

Any other suffix passes through uncompressed. Compression levels are not
configurable; codec defaults apply.

The two different xz libraries are deliberate — see AGENTS.md §7 and
`todo/004`.

Because the suffix drives both directions independently, `Copy` transcodes:
a `.gz` source to a `.xz` destination decompresses and recompresses in one
streaming pass.

## 6. Abort semantics

### 6.1 The problem

`Close` publishes. If a transfer fails partway and the destination is
closed, a truncated object is committed and the caller cannot tell a later
reader that it is bad.

### 6.2 The contract

`Copy` calls `abortWrite(w)` instead of `Close` when the transfer fails, and
joins any abort error onto the transfer error rather than dropping it — a
failed abort can strand billable multipart parts. `InitWriter` does the same
when a compressor fails to construct over an already-opened storage stream.

A destination that does not implement `Aborter` is closed instead and
retains whatever was written. This is stated, not silently assumed.

Which abort failures can be reported depends on what the client exposes:

- **B2** reports a failed `b2_cancel_large_file`, from `Abort` and from
  `Close` after a failed upload alike, since either can leave an unfinished
  large file behind. blazer hands the result to the `WithCancelOnError`
  callback, and `Close` waits for that callback.
- **S3** cannot. `manager.Uploader` issues `AbortMultipartUpload` itself and
  discards its error, so `Abort` returns nil whether or not the parts were
  removed. `feature/s3/transfermanager` reports it; see `todo/003`.
- **GCS** has nothing to report: an abandoned resumable upload leaves nothing
  billable (below).
- **Local** reports a failed `os.Remove`.

For a compressed destination, `multiWriteCloser.Abort` deliberately skips the
compression layer — flushing it would only finish framing a partial
object — and aborts the underlying storage stream instead.

### 6.3 Per-backend mechanism

| Backend | Mechanism |
|---|---|
| Local | close the file and `os.Remove` it — `NewWriter` already truncated any previous contents, so leaving it would be truncated data that reads as valid |
| S3 | `pw.CloseWithError` fails the uploader's read so it aborts instead of completing from a clean EOF, then the context is cancelled — **in that order** |
| B2 | cancel the write context; the writer is built with `b2.WithCancelOnError` so `b2_cancel_large_file` is actually issued, using a `context.WithoutCancel` context that outlives the cancelled one, with a one-minute deadline because `Close` waits for that request |
| GCS | cancel the write context, which is what Google's docs prescribe (`CloseWithError` is deprecated) |

**Verification status.** The local and compressed paths are covered by
offline tests. The B2 path is verified against a live bucket, including a
150 MiB transfer that crosses blazer's 100 MB large-file threshold.
Offline, `TestB2Bucket_FailedUploadReturnsError` runs blazer's writer
against a fake of the B2 HTTP API and pins that a refused or aborted upload
returns its error rather than panicking, and that an aborted small upload
sends nothing. The S3 and GCS paths are covered offline the same way, each
client against a fake of its service's HTTP API
(`TestCloudWrite_FailedCopyCommitsNothing`): a failed `Copy` sends no
`PutObject` or `CompleteMultipartUpload` to S3 and no final chunk to GCS, on
both sides of the size at which each client switches to a multi-request
upload, and above S3's 5 MiB part size `AbortMultipartUpload` reaches the
server. The fakes answer the way this package expects; what a live service
does with those requests is still unverified (`todo/008`).

**GCS residue:** incomplete resumable uploads never appear in the bucket and
do not count toward storage; the session expires after one week. So an
abandoned GCS upload leaves nothing billable, unlike S3 and B2 parts.

## 7. Errors

`InitReader`, `InitWriter`, `Copy` and `Open` wrap failures with `%w` and a
`simplecloud:` prefix naming the operation and key, so `errors.Is` and
`errors.As` keep working — `os.ErrNotExist` survives, and a test asserts it.
The thin backend methods return SDK errors unwrapped, with one exception.

`NewReader` fails on a missing object with an error that is `os.ErrNotExist`
on every backend and keeps the SDK's own (blazer's already is one), so a
caller can tell "not there" from "could not be read": a refusal or an outage
is not `os.ErrNotExist`. An HTTP 404 counts as missing.

S3 and GCS send the read's request at open, and B2, whose reader starts
downloading only on its first `Read`, looks the object up first
(`Object.Attrs`). Cloud `NewWriter` returns a nil error eagerly; the handle is
lazy, so failures surface on first `Write` or `Close`.

## 8. `Open` — scheme dispatch

`Open(ctx, path, opts...)` picks a backend from the URL scheme and delegates
to `InitReader`.

| Scheme | Constant | Backend | Required options |
|---|---|---|---|
| *(none)* | `SchemeFile` | local filesystem | — |
| `http`, `https` | `SchemeHTTP`, `SchemeHTTPS` | HTTP(S), base = scheme + host | `WithHTTPClient` (optional) |
| `b2` | `SchemeB2` | Backblaze B2, host = bucket | `WithB2Credentials` |
| `s3` | `SchemeS3` | S3 / compatible, host = bucket | `WithS3Credentials`, `WithS3Endpoint`, `WithS3Region` |
| `gs` | `SchemeGCS` | GCS, host = bucket | `WithGCSServiceAccount` |
| anything else | — | error, unless a resolver handles it | `WithResolver` |

A resolver receives the scheme spelled exactly as the constant. They are
untyped strings, so `BucketResolver` keeps its `string` parameter and existing
resolvers compile unchanged.

Scheme and host come from `url.Parse`. A path with no host — a local file,
or a `scheme:opaque` form such as `report:v2/file.gz` — or one `url.Parse`
rejects, such as a local path containing a bare `%`, is treated as a local
filesystem path. The **original** path is passed to `InitReader`, so keys
keep their `#`.

Consequence: a *remote* key containing a bare `%` is not addressable through
`Open`, because `url.Parse` fails and the path falls back to local.
Percent-encode it, or construct the backend directly.

### 8.1 Resolver

```go
type BucketResolver func(ctx context.Context, scheme, host string) (Reader, error)
```

Consulted **before** the built-in schemes, so it can add new schemes or
override built-in ones. Returning `(nil, nil)` falls through.

It is also the supported way to control client lifecycle: the built-in `s3`
and `gs` schemes construct a client per call and never close it, which is
fine for short-lived processes but leaks in a long-running one. A resolver
can return a shared backend whose client the caller closes.

### 8.2 Options

`OpenOption` values apply in order; a later option of the same kind
overrides an earlier one. The library never reads credentials from the
environment on its own — except through each SDK's own default chain when
the corresponding option is left empty.

## 9. Guarantees and non-guarantees

**Guaranteed**

- A given path addresses the same object on every backend.
- A failed `Copy` publishes no object on a backend implementing `Aborter`.
- Compression round-trips for all three codecs.
- `errors.Is`/`As` see through the wrapping.
- `%` and `#` survive in keys (`#` through `Open` too).
- `Delete` of an object that does not exist succeeds, on every backend.

**Not guaranteed**

- Context cancellation does not interrupt local filesystem operations.
- No retries, backoff or resumption.
- Cloud clients created by `Open` are not closed.
- Concurrent use of one writer from multiple goroutines is not supported.
- Error strings are not stable; match with `errors.Is`, never on text.

## 10. Listing

`Lister` is optional and implemented by `S3Bucket`, `GCSBucket`, `B2Bucket`
and `FileBucket`. `HTTPBucket` does **not** implement it: HTTP has no
listing operation at all. Compile-time assertions in `cloud.go` keep the four
conforming.

```go
for obj, err := range bucket.List(ctx, "magic/") {
    if err != nil {
        return err
    }
    fmt.Println(obj.Key, obj.Size, obj.LastModified)
}
```

### 10.1 Semantics

- **Flat.** No delimiter is applied, so a key containing `/` is returned in
  full rather than collapsed into a common prefix. There are no "folders".
- **Prefix.** A leading slash is stripped, matching key handling elsewhere.
  An empty prefix lists the whole bucket. A prefix matching nothing yields
  no objects and no error. A `FileBucket` without a `Root` is the exception
  to the leading-slash rule (§10.4).
- **Order** is whatever the backend returns; none is promised.
- **Pagination** is internal. The iterator fetches further pages as it is
  consumed, so breaking out of the loop stops the requests.
- **Errors** are yielded as one final pair whose `ObjectInfo` is the zero
  value and whose error is non-nil, after which iteration ends. The error
  must therefore be checked on every iteration, not only after the loop.

### 10.2 `ObjectInfo`

| Field | Meaning |
|---|---|
| `Key` | Full object key, not relative to the prefix, no leading slash (FileBucket: relative to its `Root`, or without one the filesystem path as given, §10.4) |
| `Size` | Stored size in bytes — the **compressed** size for a compressed object, not what `InitReader` will yield |
| `LastModified` | See below |

`LastModified` does not mean the same thing on every backend, and is
normalised only as far as it can be:

- **S3** — `LastModified` from `ListObjectsV2`, always server-set.
- **GCS** — `ObjectAttrs.Updated`, always server-set.
- **B2** — blazer populates `LastModified` only when the uploader supplied
  `src_last_modified_millis`; otherwise it is the zero time. Since
  `UploadTimestamp` is always set, it is substituted, so the field is never
  zero. This means a B2 value may be an upload time where an S3 value is a
  modification time.

Treat it as "roughly when this object appeared", and do not compare values
across backends.

### 10.3 Verification status

The offline tests cover the iterator contract — prefix filtering,
leading-slash normalisation, early termination, and error-as-final-pair —
against a **fake** `Lister`, so they pin what a caller may rely on, not what
any backend actually does.

Each cloud backend's own `List` also runs offline, in
`TestList_CloudBackends`, against an `httptest` fake of its API: S3 through
`NewS3Client`'s endpoint, GCS through `STORAGE_EMULATOR_HOST`, B2 through
`refusingB2`. Each lists a match, an empty result and a refusal, and
`TestList_S3KeylessEntryIsAnError` covers an S3 entry with no key. The fakes answer the way this package reads each API,
so they prove the code handles those responses, not that the real service
sends them. None of them returns a second page.

The **B2** implementation is additionally verified against a live bucket by
`TestList_LiveB2`, which skips unless credentials are set. It asserts, as
separate subtests rather than as a one-off manual measurement:

- every listed object has a non-empty key, a non-zero `LastModified` (so the
  `UploadTimestamp` fallback is exercised, not assumed), and no timestamp in
  the future;
- a prefix *derived from the bucket's own contents* returns only keys
  carrying it, and returns at least one;
- the same prefix with a leading slash returns an identical key sequence;
- a prefix matching nothing yields no objects and no error;
- breaking out of the loop stops after exactly one object.

Run it with:

```sh
B2_APPLICATION_KEY_ID_DATASTORE=... B2_APPLICATION_KEY_DATASTORE=... \
  SIMPLECLOUD_TEST_B2_BUCKET=my-bucket go test -run TestList_LiveB2 -v
```

**S3** and **GCS** have not been listed against a live bucket; no
credentials were available. Pagination is untested on both, live or
offline. Their paginators are the standard ones (`ListObjectsV2Paginator`,
`ObjectIterator`), but this package has been misled by source reading
before; see `todo/008`.

### 10.4 Local filesystem

`FileBucket`'s `List` walks a directory tree, and what `prefix` and `Key`
mean depends on whether the bucket has a `Root` (§3.1):

- **With a `Root`, keys.** `prefix` and every yielded `Key` are relative to
  `Root` and slash-separated, as B2 returns them, and a leading slash on
  `prefix` is ignored. Every `Key` can be opened with `NewReader`. A prefix
  that would leave `Root`, such as `../`, is refused with an error, and a
  missing `Root` yields no objects and no error.
- **Without a `Root`, paths.** `prefix` and every yielded `Key` are
  filesystem paths exactly as `NewReader` takes them. A leading slash is
  significant and is never stripped: stripping it would turn an absolute
  path into a relative one, which `NewReader` would resolve against the
  working directory instead of `/`. Every `Key` can be opened directly with
  `NewReader`.

Either way, `List` departs from §10.1 in ways the other three backends do
not, with paths read relative to `Root` when there is one:

- **Prefix is a string match, not a directory filter.** `prefix` may name a
  directory outright (trailing slash) or a partial file or directory name:
  `dumps/lorcana/cool` matches `dumps/lorcana/coolstuffinc/retail/CSI.json.xz`
  because the *string* `"dumps/lorcana/cool"` is a prefix of the *string*
  `"dumps/lorcana/coolstuffinc/retail/CSI.json.xz"`, independent of where a
  path separator falls. An empty prefix lists the whole tree: `Root`'s, or
  else the working directory's. `prefix` is cleaned with `filepath.Clean`
  before matching, keeping a trailing slash's meaning, so
  `"./dumps/lorcana/"` and `"dumps//lorcana/"` match the same files as
  `"dumps/lorcana/"`: the walk always yields clean paths, so matching
  against an uncleaned prefix would otherwise silently match nothing.
- **The walk starts at the deepest directory the cleaned prefix names or
  implies**: the directory itself when prefix ends in a separator, otherwise
  its parent (`filepath.Dir`), and never at `/` or the working directory, so
  listing a narrow prefix does not read an unrelated part of the filesystem.
  A prefix whose implied directory does not exist yields no objects and no
  error, the same as a cloud prefix matching nothing; any other error (for
  example, a permission failure) is yielded as the final pair per §10.1.
- **Regular files only.** Directories are never yielded, but the walk
  descends into every one under the start directory regardless of whether
  its own name matches `prefix`, filtering by the string check above rather
  than pruning by directory. A symlink to a regular file is yielded, using
  the target's size and modification time; a dangling symlink is skipped
  silently. The walk does not recurse into a symlinked directory, matching
  `filepath.WalkDir`'s own behaviour; this is not widened further.
- **Symlinks under a `Root`** resolve inside it, through `os.Root`. A link
  that is absolute, even one pointing back inside, or whose target leaves
  `Root`, ends the listing with an error, as `NewReader` would refuse it,
  whether it points at a file, a directory or nothing. The directory the walk
  starts from is walked even when it is itself a symlink to a directory
  inside `Root`: `fs.WalkDir` stats its start, where `filepath.WalkDir`
  lstats it.
- **`Size` and `LastModified`** come directly from the file's `os.FileInfo`
  (`ModTime`), so they mean exactly what they do for any local file, unlike
  the per-backend caveats in §10.2.

## 11. Deleting

`Deleter` is optional and implemented by `S3Bucket`, `GCSBucket`, `B2Bucket`
and `FileBucket`. `HTTPBucket` does **not** implement it. Compile-time
assertions in `cloud.go` keep the four conforming.

```go
if d, ok := bucket.(simplecloud.Deleter); ok {
    err := d.Delete(ctx, "magic/old.json.xz")
}
```

### 11.1 Semantics

- **The path is taken as `NewWriter` takes it** on the same backend, so a
  path that was written deletes the object that write created: the cloud
  backends and a `FileBucket` with a `Root` strip a leading slash, and a
  `FileBucket` without one uses the path as given. `Delete` is a backend
  method, like `NewWriter`, so it does not run `cleanPath`: a full URL is
  not reduced to its key.
- **Missing is success.** Deleting an object that does not exist returns
  nil on every backend, so a retried `Delete` after a partial failure is
  idempotent.
- **No compression handling.** `Delete` removes the stored object under the
  exact key given; there is no extension logic.

### 11.2 Per backend

| Backend | What `Delete` does |
|---|---|
| S3 | `DeleteObject`. S3 answers a missing key with success; an S3-compatible store that answers `NoSuchKey` is treated the same. On a versioned bucket S3 adds a delete marker and keeps the older versions. |
| GCS | `objects.delete`; `storage.ErrObjectNotExist` is success. With Object Versioning the live version becomes noncurrent and is kept. |
| B2 | Deletes **every version** of the name, hide markers included, oldest first. See below. |
| Local | Removes the file, or a symbolic link itself rather than its target. A directory is refused with `EISDIR`; a missing file or missing `Root` is success; a path that would leave `Root` is refused, as in §3.1. Parent directories are left in place. |

**B2 deletes versions; it does not hide.** B2 keeps every upload of a name
as a version. `b2_delete_file_version` removes one, and when that is the
newest, the version before it becomes current again; blazer's
`Object.Delete` does exactly that. A rebuilt object deleted that way would
come back as its previous build. Hiding (`b2_hide_file`) would make the name
unreadable, but keeps every version billable. So `Delete` lists the name's
versions with `b2_list_file_versions` and deletes each one, which is what
"delete" means on the other backends.

- Versions are deleted **oldest first**. A `Delete` that fails partway
  leaves the newest version current, so readers still see the latest
  object, never an older one, and a retry finishes the job.
- A version that is already gone (`400 file_not_present`, as when two
  deletes of one name race) is skipped.
- An unfinished large file of the same name is left alone: it may be an
  upload still in progress.
- A file under Object Lock retention is refused by B2, and the error is
  returned; `Delete` does not bypass governance mode.

### 11.3 Verification status

All four backends are covered by offline tests against fakes of their APIs
(`TestDelete_CloudBackends`, `TestB2Bucket_DeleteRemovesEveryVersion`,
`TestFileBucket_Delete`). B2's `file_not_present` answer is taken from
Backblaze's API documentation, not observed against a live bucket.

## 12. Versioning

The API is pre-1.0 and has taken breaking changes (`MultiCloser` was
unexported in v0.0.13). The Go module proxy is immutable,
so a defective release can only be retracted, and the `retract` directive
must ship in a *later* version's `go.mod` — otherwise consumers resolve
backwards. `v0.0.10` and `v0.0.12` are retracted; both entries in `go.mod`
record why.
