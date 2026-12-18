package simplecloud_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mtgban/simplecloud"
)

// fakeStore is the state behind listingS3 and listingGCS: every write
// operation that reached the fake, in order, the objects its uploads
// committed, and the parts of uploads still in progress.
type fakeStore struct {
	// url is the fake server's base URL. Only listingS3 sets it: the GCS
	// client finds its fake through STORAGE_EMULATOR_HOST.
	url string

	mu      sync.Mutex
	ops     []string
	objects map[string][]byte
	pending map[string]*pendingUpload // by upload or session id
	// authorization is the Authorization header of the last request.
	authorization string
}

type pendingUpload struct {
	key   string
	parts map[int][]byte // S3 part number, or a GCS chunk's offset
}

func newFakeStore() *fakeStore {
	return &fakeStore{objects: map[string][]byte{}, pending: map[string]*pendingUpload{}}
}

func (f *fakeStore) record(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, op)
}

// seen reports whether op reached the fake.
func (f *fakeStore) seen(op string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.ops, op)
}

func (f *fakeStore) start(id, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending[id] = &pendingUpload{key: key, parts: map[int][]byte{}}
}

func (f *fakeStore) part(id string, n int, data []byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pending[id]
	if ok {
		p.parts[n] = data
	}
	return ok
}

// finish commits upload id from its parts in order.
func (f *fakeStore) finish(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pending[id]
	if !ok {
		return false
	}
	var data []byte
	for _, n := range slices.Sorted(maps.Keys(p.parts)) {
		data = append(data, p.parts[n]...)
	}
	f.objects[p.key] = data
	delete(f.pending, id)
	return true
}

func (f *fakeStore) commit(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = data
}

func (f *fakeStore) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[key]
	return data, ok
}

// serveS3Write answers the requests that write and read an object for
// listingS3: PutObject, the four multipart calls and GetObject. It reports
// false for any other request, which listingS3 then answers itself.
func (f *fakeStore) serveS3Write(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	key := strings.TrimPrefix(r.URL.Path, "/bucket/")
	f.mu.Lock()
	f.authorization = r.Header.Get("Authorization")
	f.mu.Unlock()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return true
	}

	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.record("CreateMultipartUpload")
		f.start("upload-1", key)
		io.WriteString(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>`+key+
			`</Key><UploadId>upload-1</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == http.MethodPut && q.Has("partNumber"):
		f.record("UploadPart")
		n, err := strconv.Atoi(q.Get("partNumber"))
		if err != nil || !f.part(q.Get("uploadId"), n, body) {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `<Error><Code>NoSuchUpload</Code><Message>no upload</Message></Error>`)
			return true
		}
		w.Header().Set("ETag", fmt.Sprintf(`"part-%d"`, n))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		f.record("CompleteMultipartUpload")
		if !f.finish(q.Get("uploadId")) {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `<Error><Code>NoSuchUpload</Code><Message>no upload</Message></Error>`)
			return true
		}
		io.WriteString(w, `<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>`+key+
			`</Key></CompleteMultipartUploadResult>`)
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.record("AbortMultipartUpload")
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		f.record("PutObject")
		f.commit(key, body)
		w.Header().Set("ETag", `"object"`)
	case r.Method == http.MethodGet && q.Get("x-id") == "GetObject" && key == refusedPrefix:
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>refused</Message></Error>`)
	case r.Method == http.MethodGet && q.Get("x-id") == "GetObject":
		data, ok := f.object(key)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`)
			return true
		}
		io.Copy(w, bytes.NewReader(data))
	default:
		return false
	}
	return true
}

// serveGCSWrite answers the requests that write and read an object for
// listingGCS: a single-request multipart upload, which the client uses below
// its 16 MiB chunk size, a resumable upload above it, and a media read. It
// reports false for any other request, which listingGCS then answers itself.
func (f *fakeStore) serveGCSWrite(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Get("uploadType") == "multipart":
		f.record("multipart upload")
		data, err := gcsMedia(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return true
		}
		f.commit(q.Get("name"), data)
		gcsObject(w, q.Get("name"), len(data))
	case q.Has("upload_id"):
		f.serveGCSChunk(w, r, q.Get("upload_id"))
	case r.Method == http.MethodPost && q.Get("uploadType") == "resumable":
		f.record("start resumable")
		f.start("session-1", q.Get("name"))
		w.Header().Set("Location", "http://"+r.Host+"/upload/session?upload_id=session-1")
	case r.Method == http.MethodGet && r.URL.Path == "/bucket/"+refusedPrefix:
		http.Error(w, "refused", http.StatusForbidden)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/bucket/"):
		data, ok := f.object(strings.TrimPrefix(r.URL.Path, "/bucket/"))
		if !ok {
			http.NotFound(w, r)
			return true
		}
		io.Copy(w, bytes.NewReader(data))
	default:
		return false
	}
	return true
}

// serveGCSChunk takes one chunk of a resumable upload. A Content-Range with a
// known total is the final chunk, which is what commits the object; any other
// is acknowledged as incomplete with the range received so far. The client
// asks for that as 200 with X-Http-Status-Code-Override (X-GUploader-No-308),
// so Go's client does not take a 308 for a redirect.
func (f *fakeStore) serveGCSChunk(w http.ResponseWriter, r *http.Request, id string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// bytes first-last/total, bytes */total, or bytes first-last/*
	spec, total, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Content-Range"), "bytes "), "/")
	first, last, _ := strings.Cut(spec, "-")
	offset, _ := strconv.Atoi(first)
	if spec != "*" && !f.part(id, offset, body) {
		http.NotFound(w, r)
		return
	}
	if total == "*" {
		f.record("chunk")
		w.Header().Set("Range", "bytes=0-"+last)
		w.Header().Set("X-Http-Status-Code-Override", "308")
		return
	}
	f.record("finalize")
	f.mu.Lock()
	key := f.pending[id].key
	f.mu.Unlock()
	f.finish(id)
	data, _ := f.object(key)
	gcsObject(w, key, len(data))
}

// gcsMedia returns the media part of a multipart/related upload body.
func gcsMedia(r *http.Request) ([]byte, error) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return nil, err
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	if _, err := mr.NextPart(); err != nil { // the JSON metadata
		return nil, err
	}
	media, err := mr.NextPart()
	if err != nil {
		return nil, err
	}
	return io.ReadAll(media)
}

func gcsObject(w http.ResponseWriter, name string, size int) {
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"bucket": "bucket", "name": "`+name+`", "size": "`+strconv.Itoa(size)+`"}`)
}

// payload is n bytes repeating every 251, a prime that divides neither the S3
// part size nor the GCS chunk size, so parts committed in the wrong order or
// at the wrong offset do not compare equal.
func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// bytesBucket serves data, then fails as failingBucket does if fail is set.
type bytesBucket struct {
	data []byte
	fail bool
}

func (b bytesBucket) NewReader(_ context.Context, _ string) (io.ReadCloser, error) {
	if !b.fail {
		return io.NopCloser(bytes.NewReader(b.data)), nil
	}
	return io.NopCloser(io.MultiReader(bytes.NewReader(b.data), errReader{})), nil
}

// The sizes either side of each client's switch to a multi-request upload:
// manager.Uploader's 5 MiB part size, and the GCS writer's 16 MiB chunk size.
const (
	s3Large  = 6 << 20
	gcsLarge = 17 << 20
)

// TestCloudWrite_RoundTrip writes through Copy and reads back through
// NewReader, on each side of the size at which the S3 and GCS clients switch
// to a multi-request upload.
func TestCloudWrite_RoundTrip(t *testing.T) {
	tests := []struct {
		name   string
		bucket func(t *testing.T) (simplecloud.ReadWriter, *fakeStore)
		size   int
		commit string
	}{
		{"s3 small", s3Fake, 100, "PutObject"},
		{"s3 multipart", s3Fake, s3Large, "CompleteMultipartUpload"},
		{"gcs small", gcsFake, 100, "multipart upload"},
		{"gcs resumable", gcsFake, gcsLarge, "finalize"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bucket, store := tt.bucket(t)
			want := payload(tt.size)
			n, err := simplecloud.Copy(ctx, bytesBucket{data: want}, bucket, "src.bin", "/dst.bin")
			if err != nil {
				t.Fatalf("Copy: %v", err)
			}
			if n != int64(tt.size) {
				t.Errorf("Copy wrote %d bytes, want %d", n, tt.size)
			}
			if !store.seen(tt.commit) {
				t.Errorf("no %s reached the fake; it saw %q", tt.commit, store.ops)
			}
			if got, _ := store.object("dst.bin"); !bytes.Equal(got, want) {
				t.Fatalf("committed %d bytes under dst.bin, want the %d written", len(got), len(want))
			}
			r, err := bucket.NewReader(ctx, "/dst.bin")
			if err != nil {
				t.Fatal(err)
			}
			if got := readAll(t, r); got != string(want) {
				t.Errorf("read back %d bytes, want the %d written", len(got), len(want))
			}
		})
	}
}

// TestCloudWrite_FailedCopyCommitsNothing pins invariant 1 on S3 and GCS: a
// Copy whose source fails partway publishes nothing. On S3 above the part size
// it also pins invariant 6: AbortMultipartUpload reaches the server, which it
// cannot if Abort cancels the upload's context before the uploader sends it.
func TestCloudWrite_FailedCopyCommitsNothing(t *testing.T) {
	tests := []struct {
		name    string
		bucket  func(t *testing.T) (simplecloud.ReadWriter, *fakeStore)
		size    int
		want    []string // operations that must reach the fake
		commits []string // operations that would publish the object
	}{
		{"s3 small", s3Fake, 100, nil, []string{"PutObject", "CompleteMultipartUpload"}},
		{"s3 multipart", s3Fake, s3Large, []string{"CreateMultipartUpload", "UploadPart", "AbortMultipartUpload"},
			[]string{"PutObject", "CompleteMultipartUpload"}},
		{"gcs small", gcsFake, 100, nil, []string{"multipart upload", "finalize"}},
		{"gcs resumable", gcsFake, gcsLarge, []string{"start resumable", "chunk"}, []string{"multipart upload", "finalize"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bucket, store := tt.bucket(t)
			src := bytesBucket{data: payload(tt.size), fail: true}
			_, err := simplecloud.Copy(ctx, src, bucket, "src.bin", "dst.bin")
			if err == nil || !strings.Contains(err.Error(), "network died mid-stream") {
				t.Fatalf("Copy error = %v, want the source's failure", err)
			}
			for _, op := range tt.want {
				if !store.seen(op) {
					t.Errorf("no %s reached the fake; it saw %q", op, store.ops)
				}
			}
			for _, op := range tt.commits {
				if store.seen(op) {
					t.Errorf("a failed Copy sent %s; the fake saw %q", op, store.ops)
				}
			}
			if _, ok := store.object("dst.bin"); ok {
				t.Error("a failed Copy committed dst.bin")
			}
		})
	}
}

func s3Fake(t *testing.T) (simplecloud.ReadWriter, *fakeStore) {
	return listingS3(t)
}

func gcsFake(t *testing.T) (simplecloud.ReadWriter, *fakeStore) {
	return listingGCS(t)
}
