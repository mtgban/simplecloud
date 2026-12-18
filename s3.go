package simplecloud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

// S3Bucket implements Reader, Writer, Lister and Deleter for an Amazon S3
// bucket (or any S3-compatible object store).
type S3Bucket struct {
	client *s3.Client
	//lint:ignore SA1019 feature/s3/transfermanager supersedes manager.Uploader,
	// but Abort depends on this uploader calling AbortMultipartUpload on the
	// Upload context when a read fails (LeavePartsOnError defaults false).
	// Migrating means re-verifying that abort against a live bucket first.
	uploader *manager.Uploader
	// Bucket is the name of the target S3 bucket.
	Bucket string
}

// NewS3Client creates an S3 client for the named bucket. accessKey and
// secretKey are optional; if both are empty, the default AWS credential chain
// is used. endpoint may be set to target S3-compatible stores (e.g.
// Cloudflare R2, MinIO); path-style addressing is enabled automatically when
// an endpoint is provided. region defaults to "auto" if empty.
func NewS3Client(ctx context.Context, accessKey, secretKey, bucketName, endpoint, region string) (*S3Bucket, error) {
	if region == "" {
		region = "auto"
	}
	opts := []func(*config.LoadOptions) error{
		config.WithRegion(region),
	}
	if accessKey != "" && secretKey != "" {
		opts = append(opts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		))
	}

	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true
		}
	})

	//lint:ignore SA1019 see the uploader field on S3Bucket.
	uploader := manager.NewUploader(client)

	return &S3Bucket{
		client:   client,
		uploader: uploader,
		Bucket:   bucketName,
	}, nil
}

// NewReader opens the object at path in the bucket for reading. A leading slash
// is stripped: aws-sdk-go-v2 does not canonicalise keys, and reads with
// leading/double slashes 404 (aws/aws-sdk-go#2559).
func (s *S3Bucket) NewReader(ctx context.Context, path string) (io.ReadCloser, error) {
	key := strings.TrimLeft(path, "/")

	resp, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &s.Bucket,
		Key:    &key,
	})
	if isNoSuchKey(err) {
		return nil, notExist(err)
	}
	if err != nil {
		return nil, err
	}

	return resp.Body, nil
}

// Delete removes the object at path. A leading slash is stripped (see
// NewWriter). S3 itself answers a delete of a missing key with success; some
// S3-compatible stores answer NoSuchKey instead, which is treated the same.
// On a versioned bucket S3 adds a delete marker rather than removing data.
func (s *S3Bucket) Delete(ctx context.Context, path string) error {
	key := strings.TrimLeft(path, "/")
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: &s.Bucket,
		Key:    &key,
	})
	if isNoSuchKey(err) {
		return nil
	}
	return err
}

// isNoSuchKey reports whether err is S3's answer for a missing object.
func isNoSuchKey(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchKey"
}

// List iterates over objects in the bucket whose key begins with prefix. The
// paginator is advanced lazily, so abandoning the iterator stops the requests.
func (s *S3Bucket) List(ctx context.Context, prefix string) iter.Seq2[ObjectInfo, error] {
	return func(yield func(ObjectInfo, error) bool) {
		p := strings.TrimLeft(prefix, "/")
		paginator := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
			Bucket: &s.Bucket,
			Prefix: &p,
		})

		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				yield(ObjectInfo{}, fmt.Errorf("simplecloud: list %q: %w", p, err))
				return
			}
			for _, obj := range page.Contents {
				// Every field on types.Object is a pointer. A missing key means
				// a response this code cannot interpret, so it is surfaced
				// rather than silently skipped — dropping an entry would
				// under-report a listing with no sign anything went wrong.
				if obj.Key == nil {
					yield(ObjectInfo{}, fmt.Errorf("simplecloud: list %q: response contained an object with no key", p))
					return
				}
				info := ObjectInfo{Key: *obj.Key}
				if obj.Size != nil {
					info.Size = *obj.Size
				}
				if obj.LastModified != nil {
					info.LastModified = *obj.LastModified
				}
				if !yield(info, nil) {
					return
				}
			}
		}
	}
}

type s3PipeWriter struct {
	pw     *io.PipeWriter
	done   chan error
	cancel context.CancelFunc
}

func (w *s3PipeWriter) Write(p []byte) (int, error) {
	return w.pw.Write(p)
}

func (w *s3PipeWriter) Close() error {
	w.pw.Close()
	err, ok := <-w.done
	if ok {
		close(w.done)
	}
	w.cancel()
	return err
}

// errUploadAborted fails the uploader's read so that Upload returns an error
// instead of completing the object from a truncated stream.
var errUploadAborted = errors.New("simplecloud: upload aborted")

// Abort discards the upload instead of committing it. Closing the pipe normally
// would signal a clean EOF, which makes the uploader complete a partial object;
// failing the read makes it abort instead.
//
// The order here is load-bearing. Failing the read makes manager.Uploader call
// AbortMultipartUpload (it defaults to LeavePartsOnError=false), and it issues
// that request on the same context passed to Upload. Waiting for done before
// cancelling means the abort has already been sent; cancelling first would kill
// the abort request too, stranding the uploaded parts, which continue to incur
// storage charges until removed.
func (w *s3PipeWriter) Abort() error {
	w.pw.CloseWithError(errUploadAborted)
	if _, ok := <-w.done; ok {
		close(w.done)
	}
	w.cancel()
	return nil
}

// NewWriter opens the object at path in the bucket for writing using a
// background goroutine and an io.Pipe so that data is streamed to S3 without
// buffering the entire payload in memory. A leading slash is stripped:
// aws-sdk-go-v2 Upload/PutObject silently succeeds without storing anything
// when the key begins with a slash (aws/aws-sdk-go-v2#1701), so the strip
// prevents silent data loss. The caller must call Close when done; Close blocks
// until the upload completes and returns any upload error.
func (s *S3Bucket) NewWriter(ctx context.Context, path string) (io.WriteCloser, error) {
	key := strings.TrimLeft(path, "/")

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(ctx)

	go func() {
		//lint:ignore SA1019 see the uploader field on S3Bucket.
		_, err := s.uploader.Upload(ctx, &s3.PutObjectInput{
			Bucket: &s.Bucket,
			Key:    &key,
			Body:   pr,
		})
		pr.CloseWithError(err)
		done <- err
	}()

	return &s3PipeWriter{
		pw:     pw,
		done:   done,
		cancel: cancel,
	}, nil
}
