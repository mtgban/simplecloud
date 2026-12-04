# AGENTS.md

Working notes for automated agents (and humans) changing this repository.
Read this before editing; several of the rules below exist because breaking
them produced silent data corruption in production, not hypothetically.

## What this is

`github.com/mtgban/simplecloud` is a small Go library giving one interface
over five storage backends: the local filesystem, HTTP(S), Backblaze B2,
Google Cloud Storage and Amazon S3 (including S3-compatible stores). It is
consumed by `go-mtgban`, which uses it to publish and read compressed
datastore dumps.

`SPECIFICATIONS.md` describes the behaviour contract. `todo/` holds known
improvements that are deliberately not done yet, each with the reasoning.

## The gate

Every change must pass all of these, and CI enforces them:

```sh
gofmt -s -l .                 # must print nothing
go vet ./...
go run github.com/mgechev/revive@v1.17.1 -set_exit_status -config .revive.toml ./...
go run honnef.co/go/tools/cmd/staticcheck@2026.2.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
go build ./...
go test -race ./...
```

Both linters are pinned on purpose: an unpinned release finding new things
would fail a build that changed nothing. govulncheck is not: its verdict
follows the vulnerability database. No `reflect`: compare with `slices`/`maps`
or a comparison written for the type.

**Run them under the `go.mod` toolchain, not a newer local Go.** staticcheck
understands the compiler's export data only up to the Go release it was
built against, so a newer local toolchain makes it fail with

```
internal error in importing "container/list" (cannot decode …,
export data version 4 is greater than maximum supported version 2)
```

which looks like a broken tree and is not. CI is unaffected because
`setup-go` reads `go-version-file: go.mod`. Locally, match it:

```sh
GOTOOLCHAIN=go1.26.11 go run honnef.co/go/tools/cmd/staticcheck@2026.2.2 ./...
```

Observed with local Go 1.27.1 against staticcheck 2025.1.1; an older
staticcheck (v0.4.6) panics outright on a Go it does not know, so the
symptom varies with the pair. When bumping the pin, bump it to a release
built against a Go at least as new as `go.mod`'s.

**A `revive ./...` pass is not sufficient, locally or on CI.** It applies
rules that need type information, such as `unhandled-error`, to only one of
the two packages in this directory (`simplecloud` and its external test
package `simplecloud_test`), chosen at random on each run, so a finding can
pass one run and fail the next (`todo/009`). Syntactic rules (`var-naming`)
always fire, which makes the gap easy to miss. Before pushing, also run
revive in two passes, each seeing one package, which is stable:

```sh
go run github.com/mgechev/revive@v1.17.1 -set_exit_status -config .revive.toml \
  $(grep -l '^package simplecloud_test$' *_test.go | sed 's/^/-exclude /') ./...
go run github.com/mgechev/revive@v1.17.1 -set_exit_status -config .revive.toml \
  $(grep -l '^package simplecloud_test$' *_test.go)
```

The first pass skips the external test files, the second lints only them.

## Invariants that must not be broken

### 1. `Close()` publishes. Never close a stream whose operation failed.

On **every** cloud backend, `Close()` is what commits the object: the S3
uploader completes, B2 and GCS finalise. Closing a writer after a failed
transfer therefore publishes a **truncated or empty object** that later
readers cannot distinguish from a good one, while the caller sees only an
error.

Use `abortWrite(w)` instead, and do not discard its result — a failed abort
can strand an unfinished multipart upload whose parts keep incurring
storage charges. `Copy` and `InitWriter` both do this; any new failure path
that has already opened a storage writer must too.

### 2. Object keys are not URLs. Do not run them through `url.Parse`.

`cleanPath` uses string operations, not `url.Parse`, and must keep doing so.
`url.Parse` rejects a bare `%` as an invalid escape and swallows `#...` as a
fragment — both are legal in filesystem paths and object keys. A previous
version parsed keys as URLs and silently wrote objects under truncated
names.

`Open` does use `url.Parse`, but only to read the scheme and host; the
original path still goes to `InitReader`, so the key is untouched. Keep that
split.

### 3. A scheme-qualified URL is not an object key.

`b2://bucket/dir/file.xz` must resolve to key `dir/file.xz` in `bucket`.
Release v0.0.10 wrote the entire URL as the object key — a real dump landed
at the literal key `b2://mtgban-dumps/magic/.../HASealed.json.xz`. That is
what `retract v0.0.10` in `go.mod` refers to, and what `TestCleanPath`
guards.

### 4. Leading slashes are stripped on every cloud backend.

Not cosmetic. `aws-sdk-go-v2`'s `Upload`/`PutObject` **silently succeeds
without storing anything** when the key begins with `/`
(aws/aws-sdk-go-v2#1701), and reads with leading or double slashes 404
(aws/aws-sdk-go#2559). B2 and GCS would create objects literally named
`/foo`. Do not "clean up" the `strings.TrimLeft(path, "/")` calls.

### 5. B2 needs `WithCancelOnError` to cancel a large-file upload.

Cancelling the write context alone is **not** enough. blazer only issues
`b2_cancel_large_file` when the writer was created with
`b2.WithCancelOnError`; otherwise `setErr` returns early on a nil `w.ctxf`
and the unfinished large file is left behind, billable
and invisible in a normal object listing. The cancel request also needs a
context that outlives the cancelled one, hence `context.WithoutCancel`, and
a deadline (`b2CancelTimeout`): from blazer v0.10.0 `Close` waits for the
cancel request, so without one a B2 that never answers hangs `Close` and
`Abort`. `TestB2Bucket_CancelLargeFileHasDeadline` guards it.

Verified against a live bucket: before the fix a 150 MiB failing transfer
left an entry in `b2_list_unfinished_large_files`; after it, three
consecutive runs left nothing.

The option needs blazer v0.9.0 or later. Before it, `setErr` cancelled the
large file on any error, through a nil `w.file` when none was started, and
so panicked (Backblaze/blazer#54): under the 100 MB `ChunkSize` in `Close`
when an upload was refused, timed out or aborted, and over it in `Write`
when `b2_start_large_file` failed. `TestB2Bucket_FailedUploadReturnsError`
fails on every one of those paths against a blazer without the fix.

### 6. `s3PipeWriter.Abort`'s ordering is load-bearing.

`manager.Uploader` issues `AbortMultipartUpload` on the *same* context
passed to `Upload`. `Abort` must fail the pipe read, wait on `done`, and
only then `cancel()`. Cancelling first kills the abort request too and
strands the parts. There is a comment saying so at the call site; keep it.

### 7. The two xz libraries are deliberate.

`io.go` imports `ulikunitz/xz` for writing and `xi2/xz` for reading. Reading
with `ulikunitz` instead drops a memory guard that no configuration restores.
`xi2` caps the LZMA2 dictionary at 64 MiB and returns `ErrMemlimit`;
`ulikunitz` allocates whatever the stream's block header declares, to a
maximum of 4 GiB - 1. An 84-byte `.xz` allocates 1 GiB. `DictCap` does not cap
it — `lzmafilter.go` raises it to the declared size. That exposure matters most
for `HTTPBucket`, which reads whatever URL it is given.

Reported as ulikunitz/xz#84. `v0.6.0-alpha.3` allocates by need rather than by
declaration, so the exposure goes away there, but it panics at 2 GiB and above,
unrecoverably under its default parallel reader. Re-measure when v0.6 lands
rather than assuming either half still holds.

The read bug that originally forced this split was fixed in v0.5.17; see
`todo/004-consolidate-xz-libraries.md` before touching any of it.

### 8. B2 `Delete` removes every version, oldest first.

Do not "simplify" it to blazer's `Object.Delete`. That deletes only the
newest version, and B2 then makes the previous upload of the name current
again, so a deleted object comes back as its last build. Deleting oldest
first means a partial failure leaves the newest version readable, never an
older one. `TestB2Bucket_DeleteRemovesEveryVersion` guards both.

## House style

- **No wrapper function whose body is a single stdlib call.** Inline it and
  put the rationale in a comment. A helper earns its place when it has real
  logic — `cleanPath` does; a `normalizeKey` that only called
  `strings.TrimLeft` did not, and was rejected in review.
- **Resolve a linter finding by fixing the code or exempting the rule
  family in `.revive.toml`** — not by annotating the call site with
  `_, _ =`. The exemption list carries the reasoning.
- Comments explain *why*, especially for anything that looks removable.
  Most of the invariants above are one-line changes away from being
  "simplified" back into bugs.
- Doc comments on all exported symbols, starting with the symbol name.
- Errors are wrapped with `%w` and a `simplecloud:` prefix in the
  `Init*`/`Copy`/`Open` layer; the thin backend methods return SDK errors
  as-is.

## Testing expectations

Tests run offline — no credentials or network beyond `httptest` — except
`TestList_LiveB2`, which skips unless B2 credentials are set. New
behaviour needs a test that **fails without the change**; several fixes in
this repo were verified that way and it caught a wrong first attempt.

Cloud behaviour is faked with `commitBucket`, which models the real
semantics: `Close` records `committed`, `Abort` records `aborted`, and
`failWrites` makes a compressor fail to initialise. Prefer extending it over
writing a new fake. Behaviour inside blazer, which `commitBucket` replaces
and so cannot reach, is faked one level down by `refusingB2`, an `httptest`
fake of the B2 HTTP API: extend that one instead. S3 and GCS are faked at the
same level by `listingS3` and `listingGCS`, reached through `NewS3Client`'s
endpoint and `STORAGE_EMULATOR_HOST`; extend those rather than adding more.

Be aware that mocks were **not** sufficient historically: the B2 large-file
leak passed every mock test and the small-file live test, and only appeared
in a >100 MB transfer against a real bucket.

## Git and release conventions

- Work in a git worktree, never a shared checkout.
- Every PR branches off `master`. **Never stack PRs.**
- Never push to `master` without being asked for that specific push.
- The Go module proxy is immutable: a bad release can only be
  **retracted**, and the `retract` directive must live in a *later*
  version's `go.mod`, released at the same time, or consumers resolve
  backwards to an older, worse version.
- Not every change deserves a release. CI, lint config and verified
  behaviour-preserving changes ride along with the next real one.
- **`go.mod`'s `go` line is the floor, not the version we prefer.** Every
  consumer inherits it as a minimum, so raise it only as far as a dependency
  or a language feature needs (`go mod tidy` enforces the former). The
  `toolchain` line is what this repo builds, tests and scans with, and CI
  reads it; consumers ignore it. The standard library's patch level belongs
  to the applications that build binaries, so pin that there, not here.
