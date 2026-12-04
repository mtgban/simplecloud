package simplecloud

import (
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	bzip2Writer "github.com/dsnet/compress/bzip2"
	"github.com/ulikunitz/xz"
	xzReader "github.com/xi2/xz"
)

// cleanPath reduces a path to the object key used for storage access and
// extension-based compression detection. A trailing query string (e.g. a
// presigned-URL signature) is always dropped. When the path is a full URL
// (b2://, gs://, s3://, http(s)://, …) the scheme and authority are stripped
// and only the object key is kept, matching the documented contract.
//
// It deliberately avoids running arbitrary paths through url.Parse, which
// rejects '%' as an invalid escape and swallows '#...' as a URL fragment —
// both legal characters in local file paths and object keys.
func cleanPath(path string) string {
	before, _, _ := strings.Cut(path, "?")

	// Strip a leading scheme://authority for any URL, keeping everything from
	// the first slash of the path onward (leading slash included; the cloud
	// backends strip it as needed).
	if i := strings.Index(before, "://"); i >= 0 {
		rest := before[i+len("://"):]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return rest[slash:]
		}
		return ""
	}
	return before
}

// compression is a codec InitReader and InitWriter apply to a key.
type compression int

const (
	compressNone compression = iota
	compressGzip
	compressBzip2
	compressXZ
)

// compressionFor returns the codec a key's extension selects. It is the only
// place the extensions are listed, so InitReader and InitWriter cannot
// disagree about which keys are compressed.
func compressionFor(key string) compression {
	switch {
	case strings.HasSuffix(key, ".xz"):
		return compressXZ
	case strings.HasSuffix(key, ".bz2"):
		return compressBzip2
	case strings.HasSuffix(key, ".gz"):
		return compressGzip
	default:
		return compressNone
	}
}

// multiReadCloser reads through a decompressor and closes it before the
// storage stream it reads from.
type multiReadCloser struct {
	io.ReadCloser // the decompressor
	stream        io.Closer
}

// Close closes the decompressor, then the storage stream, and returns the
// first error.
func (m *multiReadCloser) Close() error {
	err := m.ReadCloser.Close()
	if streamErr := m.stream.Close(); err == nil {
		err = streamErr
	}
	return err
}

// multiWriteCloser writes through a compressor to a storage stream.
type multiWriteCloser struct {
	io.WriteCloser // the compressor
	stream         io.WriteCloser
}

// Close closes the compressor, which flushes its framing into the stream, then
// the stream, which commits the object on the cloud backends. It returns the
// first error.
func (m *multiWriteCloser) Close() error {
	err := m.WriteCloser.Close()
	if streamErr := m.stream.Close(); err == nil {
		err = streamErr
	}
	return err
}

// Abort discards the in-progress write rather than committing it. The
// compressor is deliberately not closed — flushing it would only finish framing
// a partial object — and the storage stream is aborted instead.
func (m *multiWriteCloser) Abort() error {
	return abortWrite(m.stream)
}

// InitReader opens path from bucket for reading, wrapping the stream in a
// decompressor when the path extension is recognised:
//
//   - .gz  — gzip
//   - .bz2 — bzip2
//   - .xz  — xz/lzma
//
// The path may be a full URL; only the path component is passed to the bucket.
// The caller must close the returned ReadCloser when done.
func InitReader(ctx context.Context, bucket Reader, path string) (io.ReadCloser, error) {
	key := cleanPath(path)

	reader, err := bucket.NewReader(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("simplecloud: open %q for reading: %w", key, err)
	}

	var decoder io.ReadCloser
	switch compressionFor(key) {
	case compressNone:
		return reader, nil
	case compressXZ:
		xzReader, err := xzReader.NewReader(reader, 0)
		if err != nil {
			reader.Close()
			return nil, fmt.Errorf("simplecloud: init xz decoder for %q: %w", key, err)
		}
		decoder = io.NopCloser(xzReader)
	case compressBzip2:
		decoder = io.NopCloser(bzip2.NewReader(reader))
	case compressGzip:
		gzipReader, err := gzip.NewReader(reader)
		if err != nil {
			reader.Close()
			return nil, fmt.Errorf("simplecloud: init gzip decoder for %q: %w", key, err)
		}
		decoder = gzipReader
	}

	return &multiReadCloser{ReadCloser: decoder, stream: reader}, nil
}

// InitWriter opens path on bucket for writing, wrapping the stream in a
// compressor when the path extension is recognised:
//
//   - .gz  — gzip
//   - .bz2 — bzip2
//   - .xz  — xz/lzma
//
// The path may be a full URL; only the path component is passed to the bucket.
// The caller must call Close on the returned WriteCloser when done; for cloud
// backends this is what commits the upload.
func InitWriter(ctx context.Context, bucket Writer, path string) (io.WriteCloser, error) {
	key := cleanPath(path)

	writer, err := bucket.NewWriter(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("simplecloud: open %q for writing: %w", key, err)
	}

	var encoder io.WriteCloser
	switch compressionFor(key) {
	case compressNone:
		return writer, nil
	case compressXZ:
		xzWriter, err := xz.NewWriter(writer)
		if err != nil {
			// Close would commit an empty object on the cloud backends, since
			// Close is what publishes; discard the opened stream instead.
			err = errors.Join(err, abortWrite(writer))
			return nil, fmt.Errorf("simplecloud: init xz encoder for %q: %w", key, err)
		}
		encoder = xzWriter
	case compressBzip2:
		bz2Writer, err := bzip2Writer.NewWriter(writer, nil)
		if err != nil {
			// See the xz case: Close would publish an empty object.
			err = errors.Join(err, abortWrite(writer))
			return nil, fmt.Errorf("simplecloud: init bzip2 encoder for %q: %w", key, err)
		}
		encoder = bz2Writer
	case compressGzip:
		encoder = gzip.NewWriter(writer)
	}

	return &multiWriteCloser{WriteCloser: encoder, stream: writer}, nil
}

// Copy reads from srcPath on src and writes to dstPath on dst, using
// InitReader and InitWriter so that compression and decompression are applied
// automatically based on the path extensions. This means formats can be
// transcoded in a single call — e.g. copying a .gz source to a .xz
// destination will decompress and recompress on the fly.
//
// The returned count is the number of uncompressed bytes transferred between
// the reader and writer, not the number of bytes read from or written to
// storage.
//
// If the transfer fails partway, the destination is aborted rather than closed,
// so no truncated object is published — Close is what commits on the cloud
// backends. Destinations that do not implement Aborter are closed instead, and
// so will retain whatever was written.
func Copy(ctx context.Context, src Reader, dst Writer, srcPath, dstPath string) (int64, error) {
	r, err := InitReader(ctx, src, srcPath)
	if err != nil {
		return 0, err
	}
	defer r.Close()

	w, err := InitWriter(ctx, dst, dstPath)
	if err != nil {
		return 0, err
	}

	n, err := io.Copy(w, r)
	if err != nil {
		// Closing here would commit a truncated object on the cloud backends,
		// since Close is what publishes. Discard the partial write instead.
		// A failed abort is reported alongside the transfer error rather than
		// dropped: it can leave an unfinished multipart upload behind whose
		// parts keep incurring storage charges.
		err = errors.Join(err, abortWrite(w))
		return n, fmt.Errorf("simplecloud: copy %q to %q: %w", srcPath, dstPath, err)
	}

	if err := w.Close(); err != nil {
		return n, fmt.Errorf("simplecloud: copy %q to %q: %w", srcPath, dstPath, err)
	}
	return n, nil
}
