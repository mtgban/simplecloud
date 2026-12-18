package simplecloud

import (
	"context"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/Backblaze/blazer/b2"
	"github.com/Backblaze/blazer/base"
)

// b2CancelTimeout bounds the b2_cancel_large_file request for a failed large
// upload, which blazer's Close waits on. It covers blazer's retries of a single
// small request, not a transfer.
const b2CancelTimeout = time.Minute

// B2Bucket implements Reader, Writer, Lister and Deleter for a Backblaze B2
// bucket.
type B2Bucket struct {
	// Bucket is the underlying blazer bucket handle that reads and writes go
	// through.
	Bucket *b2.Bucket

	// ConcurrentDownloads controls how many parallel range requests are used
	// when downloading large objects. Zero uses the blazer library default.
	ConcurrentDownloads int
}

// NewB2Client authenticates with Backblaze B2 using accessKey and secretKey,
// then opens the named bucket.
func NewB2Client(ctx context.Context, accessKey, secretKey, bucketName string) (*B2Bucket, error) {
	client, err := b2.NewClient(ctx, accessKey, secretKey)
	if err != nil {
		return nil, err
	}

	bucket, err := client.Bucket(ctx, bucketName)
	if err != nil {
		return nil, err
	}

	return &B2Bucket{
		Bucket: bucket,
	}, nil
}

// NewReader opens the object at path in the bucket for reading. A leading slash
// is stripped: blazer interpolates the name straight into the object URL path,
// so "/foo" would create an object literally named "/foo".
//
// blazer's reader only starts downloading on its first Read, so NewReader looks
// the object up first: a missing one fails here with blazer's error, as it does
// on S3 and GCS.
func (b *B2Bucket) NewReader(ctx context.Context, path string) (io.ReadCloser, error) {
	src := strings.TrimLeft(path, "/")
	obj := b.Bucket.Object(src)
	_, err := obj.Attrs(ctx)
	if err != nil {
		return nil, err
	}
	reader := obj.NewReader(ctx)
	reader.ConcurrentDownloads = b.ConcurrentDownloads
	return reader, nil
}

// NewWriter opens the object at path in the bucket for writing. A leading slash
// is stripped (see NewReader). The caller must call Close when done; Close
// finalises the upload to B2. The returned writer implements Aborter: aborting
// cancels the write's context, and for uploads large enough to have switched to
// the large-file API it also issues b2_cancel_large_file so the uploaded parts
// are discarded rather than left billable. If that request fails, Abort, or
// Close after a failed upload, returns its error.
func (b *B2Bucket) NewWriter(ctx context.Context, path string) (io.WriteCloser, error) {
	dst := strings.TrimLeft(path, "/")
	writeCtx, cancel := context.WithCancel(ctx)

	// blazer only calls b2_cancel_large_file when given WithCancelOnError;
	// without it a failed multipart upload silently leaves an unfinished large
	// file behind, whose parts keep consuming storage. The cancel request needs
	// a context that outlives the one being cancelled, hence WithoutCancel, and
	// a deadline, because Close waits for it. blazer calls cancelCtx and then
	// release once each, in turn, so release frees the timer, and Close waits
	// for release, so cancelErr is set by the time Close returns.
	var stop context.CancelFunc
	var cancelErr error
	cancelCtx := func() context.Context {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), b2CancelTimeout)
		stop = cancel
		return c
	}
	release := func(err error) {
		if err != nil {
			cancelErr = fmt.Errorf("b2_cancel_large_file: %w", err)
		}
		if stop != nil {
			stop()
		}
	}
	w := b.Bucket.Object(dst).NewWriter(writeCtx, b2.WithCancelOnError(cancelCtx, release))
	return &cancelWriter{WriteCloser: w, cancel: cancel, cleanupErr: func() error { return cancelErr }}, nil
}

// Delete removes every version of the object at path, hide markers included.
// A leading slash is stripped (see NewReader), and a name with no versions is
// not an error.
//
// Deleting only the newest version, as blazer's Object.Delete does, would make
// the previous upload of the same name current again, so a rebuilt object
// would come back instead of going away. Versions are deleted oldest first, so
// a Delete that fails partway leaves the newest version readable and a retry
// finishes the job. An unfinished large file of the same name is left alone:
// it may be an upload still in progress.
func (b *B2Bucket) Delete(ctx context.Context, path string) error {
	name := strings.TrimLeft(path, "/")

	// b2_list_file_versions sorts by name, then newest first, and name sorts
	// before every longer name it is a prefix of, so its versions come first.
	var versions []*b2.Object
	it := b.Bucket.List(ctx, b2.ListPrefix(name), b2.ListHidden())
	for it.Next() {
		obj := it.Object()
		if obj.Name() != name {
			break
		}
		// Attrs is free here, as in List: the listing populated it.
		attrs, err := obj.Attrs(ctx)
		if err != nil {
			return err
		}
		if attrs.Status == b2.Uploaded || attrs.Status == b2.Hider {
			versions = append(versions, obj)
		}
	}
	if err := it.Err(); err != nil {
		return err
	}

	for _, obj := range slices.Backward(versions) {
		err := obj.Delete(ctx)
		// Another Delete of the same name may have got to this version first.
		if _, code, _ := base.MsgCode(err); code == "file_not_present" {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// List iterates over objects in the bucket whose key begins with prefix. The
// blazer iterator pages lazily, so abandoning it stops the requests.
//
// Attrs is free here: the objects come back from the listing with their file
// info already populated, so reading them costs no extra request.
func (b *B2Bucket) List(ctx context.Context, prefix string) iter.Seq2[ObjectInfo, error] {
	return func(yield func(ObjectInfo, error) bool) {
		p := strings.TrimLeft(prefix, "/")
		it := b.Bucket.List(ctx, b2.ListPrefix(p))
		for it.Next() {
			obj := it.Object()
			attrs, err := obj.Attrs(ctx)
			if err != nil {
				yield(ObjectInfo{}, fmt.Errorf("simplecloud: list %q: %w", p, err))
				return
			}

			// B2 only records LastModified when the uploader supplied
			// src_last_modified_millis; UploadTimestamp is always set, so it
			// stands in rather than reporting a zero time.
			mtime := attrs.LastModified
			if mtime.IsZero() {
				mtime = attrs.UploadTimestamp
			}

			if !yield(ObjectInfo{Key: attrs.Name, Size: attrs.Size, LastModified: mtime}, nil) {
				return
			}
		}
		if err := it.Err(); err != nil {
			yield(ObjectInfo{}, fmt.Errorf("simplecloud: list %q: %w", p, err))
		}
	}
}
