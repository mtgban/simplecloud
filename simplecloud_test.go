package simplecloud_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Backblaze/blazer/b2"
	"github.com/mtgban/simplecloud"
)

var ctx = context.Background()

// ---- helpers ----------------------------------------------------------------

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func readAll(t *testing.T, r io.ReadCloser) string {
	t.Helper()
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---- Open -------------------------------------------------------------------

func TestOpen_LocalFileWithCompression(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.json.gz")
	const want = `{"hello":"world"}`

	w, err := simplecloud.InitWriter(ctx, &simplecloud.FileBucket{}, path)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, want)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// No scheme -> local filesystem, and the .gz is decompressed transparently.
	r, err := simplecloud.Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestOpen_LocalPathWithPercent(t *testing.T) {
	// Open must not run the path through url.Parse: a '%' is a hard parse error
	// there but a legal filename byte here.
	dir := t.TempDir()
	path := filepath.Join(dir, "50%off.txt")
	const want = "no url.Parse please"
	writeFile(t, path, want)

	r, err := simplecloud.Open(ctx, path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestOpen_HTTP(t *testing.T) {
	const want = "served over http"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/dir/file.txt" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		io.WriteString(w, want)
	}))
	defer srv.Close()

	r, err := simplecloud.Open(ctx, srv.URL+"/dir/file.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestOpen_UnsupportedScheme(t *testing.T) {
	_, err := simplecloud.Open(ctx, "ftp://host/object.json")
	if err == nil {
		t.Fatal("expected error for unsupported scheme, got nil")
	}
	if !strings.Contains(err.Error(), "unsupported scheme") {
		t.Fatalf("error should mention unsupported scheme, got %q", err.Error())
	}
}

// stringBucket is a trivial Reader that serves fixed content, used to exercise
// the resolver extension point without a live cloud backend.
type stringBucket struct {
	gotKey  string
	content string
}

func (b *stringBucket) NewReader(_ context.Context, path string) (io.ReadCloser, error) {
	b.gotKey = path
	return io.NopCloser(strings.NewReader(b.content)), nil
}

func TestOpen_ResolverHandlesCustomScheme(t *testing.T) {
	fake := &stringBucket{content: "from resolver"}
	var gotScheme, gotHost string
	resolver := func(_ context.Context, scheme, host string) (simplecloud.Reader, error) {
		gotScheme, gotHost = scheme, host
		if scheme == "mem" {
			return fake, nil
		}
		return nil, nil
	}

	// The '#' in the key also guards that Open takes only scheme/host from
	// url.Parse (which would treat '#v2' as a fragment) while the original path
	// still reaches the backend intact.
	r, err := simplecloud.Open(ctx, "mem://my-bucket/dir/obj#v2.txt", simplecloud.WithResolver(resolver))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := readAll(t, r); got != "from resolver" {
		t.Fatalf("got %q, want %q", got, "from resolver")
	}
	if gotScheme != "mem" || gotHost != "my-bucket" {
		t.Fatalf("resolver saw scheme=%q host=%q, want mem/my-bucket", gotScheme, gotHost)
	}
	if fake.gotKey != "/dir/obj#v2.txt" {
		t.Fatalf("bucket saw key %q, want /dir/obj#v2.txt", fake.gotKey)
	}
}

// TestOpen_ResolverSeesSchemeConstants pins each Scheme constant to what Open
// actually hands a resolver for a path spelled the way callers spell it. The
// resolver always answers, so no built-in backend is constructed.
func TestOpen_ResolverSeesSchemeConstants(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"dir/x.txt", simplecloud.SchemeFile},
		{"http://host/x.txt", simplecloud.SchemeHTTP},
		{"https://host/x.txt", simplecloud.SchemeHTTPS},
		{"b2://bucket/x.txt", simplecloud.SchemeB2},
		{"s3://bucket/x.txt", simplecloud.SchemeS3},
		{"gs://bucket/x.txt", simplecloud.SchemeGCS},
	}
	for _, tt := range tests {
		var got string
		resolver := func(_ context.Context, scheme, _ string) (simplecloud.Reader, error) {
			got = scheme
			return &stringBucket{content: "ok"}, nil
		}
		r, err := simplecloud.Open(ctx, tt.path, simplecloud.WithResolver(resolver))
		if err != nil {
			t.Fatalf("Open(%q): %v", tt.path, err)
		}
		r.Close()
		if got != tt.want {
			t.Errorf("Open(%q) gave the resolver scheme %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestOpen_ResolverFallsThroughToBuiltin(t *testing.T) {
	// A resolver that declines (nil, nil) must let the built-in schemes handle
	// the path.
	dir := t.TempDir()
	path := filepath.Join(dir, "local.txt")
	const want = "built-in wins"
	writeFile(t, path, want)

	resolver := func(_ context.Context, scheme, host string) (simplecloud.Reader, error) {
		return nil, nil // decline everything
	}

	r, err := simplecloud.Open(ctx, path, simplecloud.WithResolver(resolver))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// ---- FileBucket -------------------------------------------------------------

func TestFileBucket_ReadWrite(t *testing.T) {
	dir := t.TempDir()
	bucket := &simplecloud.FileBucket{}
	path := filepath.Join(dir, "sub", "hello.txt")
	const want = "hello, world"

	w, err := bucket.NewWriter(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, want); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := bucket.NewReader(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFileBucket_ReaderMissingFile(t *testing.T) {
	bucket := &simplecloud.FileBucket{}
	_, err := bucket.NewReader(ctx, "/nonexistent/path/file.txt")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ErrNotExist, got %v", err)
	}
}

func TestFileBucket_Root_LeadingSlashIsIgnored(t *testing.T) {
	// Through InitWriter and InitReader, which hand the bucket the key as
	// given, so the slash reaches NewWriter and NewReader themselves.
	root := t.TempDir()
	bucket := &simplecloud.FileBucket{Root: root}
	const want = "under Root"

	w, err := simplecloud.InitWriter(ctx, bucket, "/magic/x.json.xz")
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(w, want)
	if err != nil {
		t.Fatal(err)
	}
	err = w.Close()
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(filepath.Join(root, "magic", "x.json.xz"))
	if err != nil {
		t.Fatalf("not written inside Root: %v", err)
	}

	// A bucket URL reduces to the same slashed key, so it resolves inside
	// Root too.
	for _, path := range []string{"magic/x.json.xz", "/magic/x.json.xz", "//magic/x.json.xz", "b2://bucket/magic/x.json.xz"} {
		r, err := simplecloud.InitReader(ctx, bucket, path)
		if err != nil {
			t.Fatalf("InitReader(%q): %v", path, err)
		}
		got := readAll(t, r)
		if got != want {
			t.Errorf("InitReader(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestFileBucket_Root_RefusesEscape(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "magic", "x.json.xz"), "inside Root")
	writeFile(t, filepath.Join(outside, "secret.txt"), "outside Root")

	// up is the way out of Root to outside, e.g. "../002".
	up, err := filepath.Rel(root, outside)
	if err != nil {
		t.Fatal(err)
	}
	up = filepath.ToSlash(up)

	links := map[string]string{
		"abs.txt": filepath.Join(outside, "secret.txt"),
		"rel.txt": up + "/secret.txt",
		"outdir":  outside,
	}
	for link, dest := range links {
		err := os.Symlink(dest, filepath.Join(root, link))
		if err != nil {
			t.Fatal(err)
		}
	}

	bucket := &simplecloud.FileBucket{Root: root}

	reads := []string{
		up + "/secret.txt",
		"/" + up + "/secret.txt",
		"magic/../" + up + "/secret.txt",
		"abs.txt",
		"rel.txt",
		"outdir/secret.txt",
	}
	for _, path := range reads {
		r, err := bucket.NewReader(ctx, path)
		if err == nil {
			r.Close()
			t.Errorf("NewReader(%q) read outside Root", path)
			continue
		}
		t.Logf("NewReader(%q): %v", path, err)
	}

	for _, path := range []string{up + "/new.txt", "outdir/new.txt"} {
		w, err := bucket.NewWriter(ctx, path)
		if err == nil {
			w.Close()
			t.Errorf("NewWriter(%q) wrote outside Root", path)
			continue
		}
		t.Logf("NewWriter(%q): %v", path, err)
	}
	_, err = os.Stat(filepath.Join(outside, "new.txt"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused NewWriter still created a file outside Root (stat: %v)", err)
	}

	for _, prefix := range []string{"../", up + "/"} {
		var gotErr error
		for obj, err := range bucket.List(ctx, prefix) {
			if err != nil {
				gotErr = err
				continue
			}
			t.Errorf("List(%q) yielded %q from outside Root", prefix, obj.Key)
		}
		if gotErr == nil {
			t.Errorf("List(%q) was not refused", prefix)
			continue
		}
		t.Logf("List(%q): %v", prefix, gotErr)
	}
}

// ---- HTTPBucket -------------------------------------------------------------

func TestHTTPBucket_NewReader(t *testing.T) {
	const want = "served content"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, want)
	}))
	defer srv.Close()

	bucket, err := simplecloud.NewHTTPBucket(nil, srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	r, err := bucket.NewReader(ctx, "/")
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestHTTPBucket_NonSuccessStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	bucket, err := simplecloud.NewHTTPBucket(nil, srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	_, err = bucket.NewReader(ctx, "/missing")
	if err == nil {
		t.Fatal("expected error for 404, got nil")
	}
}

// TestHTTPBucket_LongErrorBodyIsNotReadToTheEnd pins that a non-2xx response
// is not drained whole: the server, not the caller, decides its length.
func TestHTTPBucket_LongErrorBodyIsNotReadToTheEnd(t *testing.T) {
	const bodySize = 256 << 20
	sent := make(chan int, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		chunk := bytes.Repeat([]byte("x"), 64<<10)
		n := 0
		for n < bodySize {
			m, err := w.Write(chunk)
			n += m
			if err != nil {
				break
			}
		}
		sent <- n
	}))
	defer srv.Close()

	bucket, err := simplecloud.NewHTTPBucket(nil, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bucket.NewReader(ctx, "/broken"); err == nil {
		t.Fatal("expected an error for a 500")
	}
	// Socket buffers let the server get some way past what was read; the
	// whole body getting through means it was drained to the end.
	if n := <-sent; n >= bodySize {
		t.Errorf("server sent all %d bytes of its error body; NewReader drained it whole", n)
	}
}

func TestHTTPBucket_BasePathPrefix(t *testing.T) {
	// A base URL with a path prefix should be preserved; the per-call path is
	// joined onto it rather than replacing it.
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		io.WriteString(w, "ok")
	}))
	defer srv.Close()

	bucket, err := simplecloud.NewHTTPBucket(nil, srv.URL+"/v1")
	if err != nil {
		t.Fatal(err)
	}
	r, err := bucket.NewReader(ctx, "/obj.txt")
	if err != nil {
		t.Fatal(err)
	}
	r.Close()

	if want := "/v1/obj.txt"; gotPath != want {
		t.Fatalf("server saw path %q, want %q", gotPath, want)
	}
}

func TestHTTPBucket_NilClient(t *testing.T) {
	// NewHTTPBucket(nil, ...) should not panic; NewReader should work.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer srv.Close()

	bucket, err := simplecloud.NewHTTPBucket(nil, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	r, err := bucket.NewReader(ctx, "/")
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
}

// ---- B2Bucket ---------------------------------------------------------------

// b2Calls records what reached a refusingB2 fake.
type b2Calls struct {
	// url is the fake's API base.
	url string

	// uploads counts the requests that reached /upload.
	uploads atomic.Int32

	mu sync.Mutex
	// deleted is the fileId of every b2_delete_file_version, in order.
	deleted []string
	// authorization is the Authorization header of b2_authorize_account.
	authorization string
}

// refusingB2 fakes just enough of the B2 HTTP API for blazer to open a bucket
// and start an upload, small or large, then refuses the upload itself. It
// answers listings through serveB2List and serveB2Versions, deletes through
// serveB2Delete, and downloads and their lookups through serveB2Download and
// serveB2FileInfo, and records what reached it. opts go to blazer's client.
func refusingB2(t *testing.T, opts ...b2.ClientOption) (*simplecloud.B2Bucket, *b2Calls) {
	t.Helper()
	calls := new(b2Calls)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		self := "http://" + r.Host
		switch r.URL.Path {
		case "/b2api/v4/b2_authorize_account":
			calls.mu.Lock()
			calls.authorization = r.Header.Get("Authorization")
			calls.mu.Unlock()
			io.WriteString(w, `{"accountId": "id", "authorizationToken": "token", "apiInfo": {"storageApi": {"apiUrl": "`+self+`", "downloadUrl": "`+self+`"}}}`)
		case "/b2api/v4/b2_list_buckets":
			io.WriteString(w, `{"buckets": [{"bucketId": "id", "bucketName": "bucket"}]}`)
		case "/b2api/v4/b2_get_upload_url":
			io.WriteString(w, `{"uploadUrl": "`+self+`/upload", "authorizationToken": "token"}`)
		case "/upload":
			calls.uploads.Add(1)
			fallthrough
		case "/b2api/v4/b2_start_large_file":
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"status": 400, "code": "bad_request", "message": "refused"}`)
		case "/b2api/v4/b2_list_file_names":
			serveB2List(w, r)
		case "/b2api/v4/b2_list_file_versions":
			serveB2Versions(w, r)
		case "/b2api/v4/b2_delete_file_version":
			serveB2Delete(w, r, calls)
		case "/b2api/v4/b2_get_file_info":
			serveB2FileInfo(w, r)
		case "/b2api/v4/b2_download_file_by_id":
			serveB2Download(w, r, strings.TrimPrefix(r.URL.Query().Get("fileId"), "id-"))
		default:
			if name, ok := strings.CutPrefix(r.URL.Path, "/file/bucket/"); ok {
				serveB2Download(w, r, name)
				return
			}
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	calls.url = srv.URL

	opts = append([]b2.ClientOption{b2.APIBase(srv.URL)}, opts...)
	client, err := b2.NewClient(ctx, "id", "key", opts...)
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := client.Bucket(ctx, "bucket")
	if err != nil {
		t.Fatal(err)
	}
	return &simplecloud.B2Bucket{Bucket: bucket}, calls
}

// b2Stored is what serveB2Download holds, by name; any other name is missing.
var b2Stored = map[string]string{"stored.txt": "stored", "empty.txt": ""}

// serveB2Download answers b2_download_file_by_name, and b2_download_file_by_id
// for the id serveB2FileInfo gives, as B2 does: the object, with the headers
// blazer reads, or B2's 404 for a name it does not hold.
func serveB2Download(w http.ResponseWriter, r *http.Request, name string) {
	if name == refusedPrefix {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"status": 403, "code": "access_denied", "message": "refused"}`)
		return
	}
	body, found := b2Stored[name]
	if !found {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"status": 404, "code": "not_found", "message": "File with such name does not exist."}`)
		return
	}
	// A range past the end is refused, as B2 does, the empty object's too:
	// ServeContent would serve a whole empty body
	var start int
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &start); err == nil && start >= len(body) && start > 0 {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.Header().Set("X-Bz-File-Id", "id-"+name)
	w.Header().Set("X-Bz-File-Name", name)
	w.Header().Set("X-Bz-Content-Sha1", fmt.Sprintf("%x", sha1.Sum([]byte(body))))
	w.Header().Set("Content-Type", "text/plain")
	http.ServeContent(w, r, name, time.Time{}, strings.NewReader(body))
}

// serveB2FileInfo answers b2_get_file_info for an object serveB2Download holds,
// whose id is its name after "id-".
func serveB2FileInfo(w http.ResponseWriter, r *http.Request) {
	var req struct{ FileID string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	name := strings.TrimPrefix(req.FileID, "id-")
	body, found := b2Stored[name]
	if !found {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"status": 404, "code": "not_found", "message": "File not present: `+req.FileID+`"}`)
		return
	}
	io.WriteString(w, fmt.Sprintf(`{"fileId": %q, "fileName": %q, "contentLength": %d, "contentSha1": "%x", "contentType": "text/plain", "fileInfo": {}, "action": "upload", "uploadTimestamp": 0}`,
		req.FileID, name, len(body), sha1.Sum([]byte(body))))
}

// Every backend opens a missing object as os.ErrNotExist, through InitReader
// too, and a refused one as an error that is not.
func TestNewReader_MissingIsErrNotExist(t *testing.T) {
	backends := []struct {
		name string
		new  func(t *testing.T) simplecloud.Reader
	}{
		{"s3", func(t *testing.T) simplecloud.Reader { b, _ := listingS3(t); return b }},
		{"gcs", func(t *testing.T) simplecloud.Reader { b, _ := listingGCS(t); return b }},
		{"b2", func(t *testing.T) simplecloud.Reader { b, _ := refusingB2(t); return b }},
		{"http", func(t *testing.T) simplecloud.Reader {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/"+missingKey {
					http.NotFound(w, r)
					return
				}
				http.Error(w, "refused", http.StatusForbidden)
			}))
			t.Cleanup(srv.Close)
			b, err := simplecloud.NewHTTPBucket(nil, srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}},
	}
	for _, be := range backends {
		t.Run(be.name, func(t *testing.T) {
			bucket := be.new(t)
			_, err := bucket.NewReader(ctx, missingKey)
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("NewReader of a missing object: %v, want os.ErrNotExist", err)
			}
			_, err = simplecloud.InitReader(ctx, bucket, missingKey)
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("InitReader of a missing object: %v, want os.ErrNotExist", err)
			}
			_, err = bucket.NewReader(ctx, refusedPrefix)
			if err == nil || errors.Is(err, os.ErrNotExist) {
				t.Errorf("NewReader of a refused object: %v, want an error that is not os.ErrNotExist", err)
			}
		})
	}
}

// Looking a B2 object up before reading it leaves the read whole, the empty
// object's included.
func TestB2Bucket_NewReaderReadsWholeObjects(t *testing.T) {
	bucket, _ := refusingB2(t)
	for name, want := range b2Stored {
		r, err := bucket.NewReader(ctx, "/"+name)
		if err != nil {
			t.Fatalf("NewReader(%q): %v", name, err)
		}
		got, err := io.ReadAll(r)
		if err != nil || string(got) != want {
			t.Errorf("%s read %q, %v; want %q", name, got, err, want)
		}
		if err := r.Close(); err != nil {
			t.Errorf("%s Close: %v", name, err)
		}
	}
}

// tinyChunks lowers blazer's large-file threshold to 8 bytes, so that a short
// payload starts a large file.
var tinyChunks = b2.DefaultWriterOptions(b2.WriterOptionFunc(func(w *b2.Writer) { w.ChunkSize = 8 }))

// panickyTransport panics with itself on a request to the path it names,
// standing in for a failure inside blazer that records no error.
type panickyTransport string

func (p panickyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == string(p) {
		panic(p)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// panicValue runs f and returns what it panicked with, or nil.
func panicValue(f func()) (r any) {
	defer func() {
		r = recover()
	}()
	f()
	return nil
}

// TestB2Bucket_FailedUploadReturnsError runs failed uploads through blazer's
// own writer, against a fake of the B2 HTTP API. Extending commitBucket would
// not reach what it pins, which is inside blazer: with WithCancelOnError, a
// failure before any large file was started must return its error, not cancel
// a nil file and panic (Backblaze/blazer#54, handled from blazer v0.9.0).
func TestB2Bucket_FailedUploadReturnsError(t *testing.T) {
	tests := []struct {
		name    string
		src     simplecloud.Reader
		opts    []b2.ClientOption
		want    string
		uploads int32
	}{
		// The transfer succeeds, so Copy closes the writer, which uploads.
		{"refused", &stringBucket{content: "small payload"}, nil, "refused", 1},
		// Nothing is written, which takes blazer's other branch through Close.
		{"empty", &stringBucket{content: ""}, nil, "refused", 1},
		// The source fails, so Copy aborts, which must upload nothing.
		{"aborted", failingBucket{}, nil, "network died mid-stream", 0},
		// Write crosses ChunkSize and starts a large file, which is refused.
		{"large", &stringBucket{content: "large payload"}, []b2.ClientOption{tinyChunks}, "refused", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bucket, calls := refusingB2(t, tt.opts...)
			var err error
			r := panicValue(func() {
				_, err = simplecloud.Copy(ctx, tt.src, bucket, "src.txt", "dst.txt")
			})
			if r != nil {
				t.Fatalf("Copy panicked: %v", r)
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Copy error = %v, want one containing %q", err, tt.want)
			}
			if calls.uploads.Load() != tt.uploads {
				t.Errorf("uploads reaching B2: %d, want %d", calls.uploads.Load(), tt.uploads)
			}
		})
	}
}

// largeFileTransport lets blazer start a large file against refusingB2, whose
// /upload then refuses the part, and answers b2_cancel_large_file itself,
// recording whether that request carried a deadline. With refuseCancel it
// refuses the cancel too.
type largeFileTransport struct {
	cancelled, hadDeadline atomic.Bool
	refuseCancel           bool
}

func (l *largeFileTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body := ""
	switch r.URL.Path {
	case "/b2api/v4/b2_start_large_file":
		body = `{"fileId": "file", "fileName": "dst.txt"}`
	case "/b2api/v4/b2_get_upload_part_url":
		body = `{"uploadUrl": "http://` + r.Host + `/upload", "authorizationToken": "token"}`
	case "/b2api/v4/b2_cancel_large_file":
		_, ok := r.Context().Deadline()
		l.hadDeadline.Store(ok)
		l.cancelled.Store(true)
		if l.refuseCancel {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"status": 400, "code": "bad_request", "message": "cancel refused"}`)),
				Request:    r,
			}, nil
		}
		body = `{"fileId": "file"}`
	default:
		return http.DefaultTransport.RoundTrip(r)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

// TestB2Bucket_CancelLargeFileHasDeadline pins that the b2_cancel_large_file
// request for a failed large upload carries a deadline. blazer's Close waits
// for that request, so without one a B2 that never answers hangs Close.
func TestB2Bucket_CancelLargeFileHasDeadline(t *testing.T) {
	transport := &largeFileTransport{}
	bucket, calls := refusingB2(t, b2.Transport(transport), tinyChunks)
	_, err := simplecloud.Copy(ctx, &stringBucket{content: "large payload"}, bucket, "src.txt", "dst.txt")
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("Copy error = %v, want one containing %q", err, "refused")
	}
	if calls.uploads.Load() == 0 {
		t.Fatal("no part reached B2; the large file never started")
	}
	if !transport.cancelled.Load() {
		t.Fatal("b2_cancel_large_file was not called")
	}
	if !transport.hadDeadline.Load() {
		t.Error("b2_cancel_large_file context has no deadline")
	}
}

// TestB2Bucket_FailedCancelIsReported pins that a b2_cancel_large_file B2
// refuses reaches the caller, from Abort and from Close alike. Dropping it
// would hide exactly the failure that leaves billable parts behind.
func TestB2Bucket_FailedCancelIsReported(t *testing.T) {
	// The source fails after its first ten bytes have started a large file,
	// so Copy aborts.
	t.Run("abort", func(t *testing.T) {
		transport := &largeFileTransport{refuseCancel: true}
		bucket, _ := refusingB2(t, b2.Transport(transport), tinyChunks)
		_, err := simplecloud.Copy(ctx, failingBucket{}, bucket, "src.txt", "dst.txt")
		if !transport.cancelled.Load() {
			t.Fatal("b2_cancel_large_file was not called")
		}
		if err == nil || !strings.Contains(err.Error(), "cancel refused") {
			t.Errorf("Copy error = %v, want one carrying the refused cancel", err)
		}
	})

	// The part upload is refused, which blazer reports at Close.
	t.Run("close", func(t *testing.T) {
		transport := &largeFileTransport{refuseCancel: true}
		bucket, _ := refusingB2(t, b2.Transport(transport), tinyChunks)
		w, err := bucket.NewWriter(ctx, "dst.txt")
		if err != nil {
			t.Fatal(err)
		}
		// The refused part may surface here or at Close.
		io.WriteString(w, "large payload")
		err = w.Close()
		if !transport.cancelled.Load() {
			t.Fatal("b2_cancel_large_file was not called")
		}
		if err == nil || !strings.Contains(err.Error(), "cancel refused") {
			t.Errorf("Close error = %v, want one carrying the refused cancel", err)
		}
	})
}

// TestB2Bucket_UnrecordedPanicIsRaised pins the other side: a panic inside
// blazer comes back with its own value rather than as a result, and a caller's
// deferred Close does not replace it with a panic of its own.
func TestB2Bucket_UnrecordedPanicIsRaised(t *testing.T) {
	t.Run("close", func(t *testing.T) {
		transport := panickyTransport("/upload")
		bucket, _ := refusingB2(t, b2.Transport(transport))
		var n int64
		var err error
		r := panicValue(func() {
			n, err = simplecloud.Copy(ctx, &stringBucket{content: "small payload"}, bucket, "src.txt", "dst.txt")
		})
		if r != transport {
			t.Fatalf("Copy panicked with %v and returned n=%d, err=%v; want it to panic with %q", r, n, err, transport)
		}
	})

	t.Run("write", func(t *testing.T) {
		transport := panickyTransport("/b2api/v4/b2_start_large_file")
		bucket, _ := refusingB2(t, b2.Transport(transport), tinyChunks)
		w, err := simplecloud.InitWriter(ctx, bucket, "dst.txt")
		if err != nil {
			t.Fatal(err)
		}
		r := panicValue(func() {
			defer w.Close()
			io.WriteString(w, "large payload")
		})
		if r != transport {
			t.Fatalf("Write panicked with %v, want %q", r, transport)
		}
	})
}

// ---- compression (InitReader / InitWriter) ----------------------------------

var compressionCases = []struct {
	ext  string
	name string
}{
	{".gz", "gzip"},
	{".bz2", "bzip2"},
	{".xz", "xz"},
}

func TestCompression_RoundTrip(t *testing.T) {
	const want = "the quick brown fox jumps over the lazy dog"

	for _, tc := range compressionCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bucket := &simplecloud.FileBucket{}
			path := filepath.Join(dir, "data"+tc.ext)

			w, err := simplecloud.InitWriter(ctx, bucket, path)
			if err != nil {
				t.Fatal(err)
			}
			// A compressing writer has no read side to offer; a Read on one
			// would dereference a nil Reader.
			if _, ok := w.(io.Reader); ok {
				t.Error("InitWriter's result implements io.Reader")
			}
			if _, err := io.WriteString(w, want); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}

			r, err := simplecloud.InitReader(ctx, bucket, path)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := r.(io.Writer); ok {
				t.Error("InitReader's result implements io.Writer")
			}
			if got := readAll(t, r); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestCompression_FileIsActuallyCompressed(t *testing.T) {
	// Verify the file on disk isn't just plain text.
	const content = "compressible content"

	for _, tc := range compressionCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bucket := &simplecloud.FileBucket{}
			path := filepath.Join(dir, "data"+tc.ext)

			w, err := simplecloud.InitWriter(ctx, bucket, path)
			if err != nil {
				t.Fatal(err)
			}
			io.WriteString(w, content)
			w.Close()

			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(raw, []byte(content)) {
				t.Fatal("file appears uncompressed")
			}
		})
	}
}

func TestInitReader_UnknownExtension(t *testing.T) {
	// .json should pass through without decompression.
	dir := t.TempDir()
	bucket := &simplecloud.FileBucket{}
	path := filepath.Join(dir, "data.json")
	const want = `{"key":"value"}`
	writeFile(t, path, want)

	r, err := simplecloud.InitReader(ctx, bucket, path)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestInitReader_WrapsErrorPreservingIs(t *testing.T) {
	// A failure from the backend must be wrapped with package context while
	// remaining inspectable via errors.Is (i.e. wrapped with %w, not %s).
	bucket := &simplecloud.FileBucket{}
	_, err := simplecloud.InitReader(ctx, bucket, "/nonexistent/simplecloud/file.json.gz")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wrapped error should preserve os.ErrNotExist, got %v", err)
	}
	if !strings.Contains(err.Error(), "simplecloud:") {
		t.Errorf("error should carry package context, got %q", err.Error())
	}
}

func TestInitReader_SpecialCharsInPath(t *testing.T) {
	// Filenames containing '%' or '#' are legal on disk and in object keys.
	// They must not trip up query stripping or extension detection: the file
	// should still be compressed (.gz applied) and round-trip cleanly.
	names := []string{
		"data50%off.json.gz",
		"report#3.json.gz",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			bucket := &simplecloud.FileBucket{}
			path := filepath.Join(dir, name)
			const want = "special chars content"

			w, err := simplecloud.InitWriter(ctx, bucket, path)
			if err != nil {
				t.Fatalf("InitWriter: %v", err)
			}
			if _, err := io.WriteString(w, want); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}

			// The on-disk file must actually be gzip-compressed, proving the
			// ".gz" suffix was detected despite the '%'/'#' in the name.
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(raw, []byte(want)) {
				t.Fatal("file appears uncompressed: extension detection failed")
			}

			r, err := simplecloud.InitReader(ctx, bucket, path)
			if err != nil {
				t.Fatalf("InitReader: %v", err)
			}
			if got := readAll(t, r); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestInitReader_PresignedURL(t *testing.T) {
	// A query string on the path should not confuse extension detection.
	dir := t.TempDir()
	bucket := &simplecloud.FileBucket{}
	path := filepath.Join(dir, "data.gz")
	const want = "presigned content"

	w, err := simplecloud.InitWriter(ctx, bucket, path)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, want)
	w.Close()

	// Simulate a pre-signed URL by appending a fake query string.
	r, err := simplecloud.InitReader(ctx, bucket, path+"?X-Amz-Signature=abc123")
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// ---- Copy abort -------------------------------------------------------------

// commitBucket mimics cloud semantics, where Close is what publishes an object
// and Abort discards it.
type commitBucket struct {
	committed string
	aborted   bool
	// failWrites makes every Write fail, which is how a compressor is made to
	// fail to initialise.
	failWrites bool
}

func (b *commitBucket) NewWriter(_ context.Context, _ string) (io.WriteCloser, error) {
	return &commitWriter{b: b}, nil
}

type commitWriter struct {
	b   *commitBucket
	buf []byte
}

func (w *commitWriter) Write(p []byte) (int, error) {
	if w.b.failWrites {
		return 0, errors.New("simulated write failure")
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

func (w *commitWriter) Close() error {
	w.b.committed = string(w.buf)
	return nil
}

func (w *commitWriter) Abort() error {
	w.b.aborted = true
	return nil
}

// failingBucket serves a reader that fails partway through the stream.
type failingBucket struct{}

func (failingBucket) NewReader(_ context.Context, _ string) (io.ReadCloser, error) {
	return io.NopCloser(io.MultiReader(
		strings.NewReader("GOOD-DATA-"),
		errReader{},
	)), nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("network died mid-stream") }

func TestInitWriter_AbortsWhenCompressorFails(t *testing.T) {
	// xz.NewWriter writes its stream header immediately, so a destination that
	// fails on Write makes the compressor fail to initialise. The storage
	// stream already opened for it must be aborted rather than closed: Close is
	// what publishes on the cloud backends, so closing would commit an empty
	// object at the destination.
	dst := &commitBucket{failWrites: true}

	_, err := simplecloud.InitWriter(ctx, dst, "data.json.xz")
	if err == nil {
		t.Fatal("expected error from failing compressor init, got nil")
	}
	if !dst.aborted {
		t.Error("storage writer was not aborted")
	}
	if dst.committed != "" {
		t.Errorf("empty object was committed: %q", dst.committed)
	}
}

func TestCopy_AbortsInsteadOfCommittingOnError(t *testing.T) {
	// A mid-transfer read failure must not publish a truncated object: Close
	// is what commits on the cloud backends, so Copy must Abort instead.
	dst := &commitBucket{}
	_, err := simplecloud.Copy(ctx, failingBucket{}, dst, "src.txt", "dst.txt")
	if err == nil {
		t.Fatal("expected error from failing source, got nil")
	}
	if !dst.aborted {
		t.Error("destination writer was not aborted")
	}
	if dst.committed != "" {
		t.Errorf("truncated object was committed: %q", dst.committed)
	}
}

func TestCopy_AbortWithCompression(t *testing.T) {
	// With a compressed destination the abort must reach the underlying storage
	// stream through the compression layer, rather than flushing the encoder
	// and committing a partial object.
	dst := &commitBucket{}
	_, err := simplecloud.Copy(ctx, failingBucket{}, dst, "src.txt", "dst.txt.gz")
	if err == nil {
		t.Fatal("expected error from failing source, got nil")
	}
	if !dst.aborted {
		t.Error("storage writer was not aborted through the compression layer")
	}
	if dst.committed != "" {
		t.Errorf("truncated compressed object was committed: %q", dst.committed)
	}
}

func TestCopy_AbortRemovesPartialLocalFile(t *testing.T) {
	// A failed transfer to the local filesystem must not leave a truncated file
	// behind: NewWriter already truncated any previous contents, so a partial
	// file would read as valid data.
	dir := t.TempDir()
	dst := filepath.Join(dir, "out.txt")

	_, err := simplecloud.Copy(ctx, failingBucket{}, &simplecloud.FileBucket{}, "src.txt", dst)
	if err == nil {
		t.Fatal("expected error from failing source, got nil")
	}
	if _, statErr := os.Stat(dst); !errors.Is(statErr, os.ErrNotExist) {
		got, _ := os.ReadFile(dst)
		t.Fatalf("partial file left behind with contents %q", got)
	}
}

func TestCopy_AbortRemovesPartialFileUnderRoot(t *testing.T) {
	// Abort removes the file by the name os.Root gave it, which must be its
	// path inside Root rather than the key alone.
	root := t.TempDir()
	bucket := &simplecloud.FileBucket{Root: root}

	_, err := simplecloud.Copy(ctx, failingBucket{}, bucket, "src.txt", "out/partial.txt")
	if err == nil {
		t.Fatal("expected error from failing source, got nil")
	}
	_, err = os.Stat(filepath.Join(root, "out", "partial.txt"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial file left behind under Root (stat: %v)", err)
	}
}

func TestCopy_CommitsOnSuccess(t *testing.T) {
	// The abort path must not disturb the success path.
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	const want = "complete payload"
	writeFile(t, src, want)

	dst := &commitBucket{}
	n, err := simplecloud.Copy(ctx, &simplecloud.FileBucket{}, dst, src, "dst.txt")
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(want)) {
		t.Errorf("copied %d bytes, want %d", n, len(want))
	}
	if dst.aborted {
		t.Error("writer was aborted on a successful copy")
	}
	if dst.committed != want {
		t.Errorf("committed %q, want %q", dst.committed, want)
	}
}

// ---- Copy -------------------------------------------------------------------

func TestCopy_SameFormat(t *testing.T) {
	dir := t.TempDir()
	bucket := &simplecloud.FileBucket{}
	src := filepath.Join(dir, "src.gz")
	dst := filepath.Join(dir, "dst.gz")
	const want = "copy me"

	w, err := simplecloud.InitWriter(ctx, bucket, src)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, want)
	w.Close()

	if _, err := simplecloud.Copy(ctx, bucket, bucket, src, dst); err != nil {
		t.Fatal(err)
	}

	r, err := simplecloud.InitReader(ctx, bucket, dst)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestCopy_Transcode(t *testing.T) {
	// Copy from .gz to .bz2 — should decompress and recompress transparently.
	dir := t.TempDir()
	bucket := &simplecloud.FileBucket{}
	src := filepath.Join(dir, "src.gz")
	dst := filepath.Join(dir, "dst.bz2")
	const want = "transcode me"

	w, err := simplecloud.InitWriter(ctx, bucket, src)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, want)
	w.Close()

	if _, err := simplecloud.Copy(ctx, bucket, bucket, src, dst); err != nil {
		t.Fatal(err)
	}

	r, err := simplecloud.InitReader(ctx, bucket, dst)
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
