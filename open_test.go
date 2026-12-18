package simplecloud_test

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mtgban/simplecloud"
)

// countingTransport counts the requests it carries.
type countingTransport struct{ n atomic.Int32 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

func TestOpen_HTTPUsesWithHTTPClient(t *testing.T) {
	srv := httptestServe(t, "via the given client")
	transport := new(countingTransport)

	r, err := simplecloud.Open(ctx, srv+"/x.txt", simplecloud.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != "via the given client" {
		t.Fatalf("got %q", got)
	}
	if transport.n.Load() == 0 {
		t.Fatal("Open did not use the client from WithHTTPClient")
	}
}

func TestOpen_S3(t *testing.T) {
	_, store := listingS3(t)
	store.commit("dir/obj.txt", []byte("from s3"))

	r, err := simplecloud.Open(ctx, "s3://bucket/dir/obj.txt",
		simplecloud.WithS3Credentials("open-id", "open-secret"),
		simplecloud.WithS3Endpoint(store.url),
		simplecloud.WithS3Region("eu-west-1"))
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != "from s3" {
		t.Fatalf("got %q, want %q", got, "from s3")
	}
	store.mu.Lock()
	auth := store.authorization
	store.mu.Unlock()
	// SigV4 names the access key and the region in the credential scope.
	if !strings.Contains(auth, "Credential=open-id/") || !strings.Contains(auth, "/eu-west-1/s3/") {
		t.Fatalf("request was signed as %q, want access key open-id in region eu-west-1", auth)
	}
}

func TestOpen_GCS(t *testing.T) {
	_, store := listingGCS(t)
	store.commit("dir/obj.txt", []byte("from gcs"))

	r, err := simplecloud.Open(ctx, "gs://bucket/dir/obj.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, r); got != "from gcs" {
		t.Fatalf("got %q, want %q", got, "from gcs")
	}
}

// The client reads the file while it is constructed, so the failure needs no
// network. The emulator is turned off because the client then skips
// credentials altogether.
func TestOpen_GCSUsesServiceAccount(t *testing.T) {
	t.Setenv("STORAGE_EMULATOR_HOST", "")
	const missing = "/nonexistent/service-account.json"

	_, err := simplecloud.Open(ctx, "gs://bucket/obj.txt", simplecloud.WithGCSServiceAccount(missing))
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("Open with a missing service-account file returned %v, want an error naming it", err)
	}
}

// apiRedirect sends every request to host over plain HTTP, whatever host it
// names.
type apiRedirect struct {
	next http.RoundTripper
	host string
}

func (a apiRedirect) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = "http", a.host
	return a.next.RoundTrip(r)
}

// Open's b2 scheme takes no endpoint, so the test points
// http.DefaultTransport, which blazer uses, at the fake.
func TestOpen_B2(t *testing.T) {
	_, calls := refusingB2(t)
	u, err := url.Parse(calls.url)
	if err != nil {
		t.Fatal(err)
	}
	orig := http.DefaultTransport
	http.DefaultTransport = apiRedirect{next: orig, host: u.Host}
	t.Cleanup(func() { http.DefaultTransport = orig })

	creds := simplecloud.WithB2Credentials("open-id", "open-key")
	r, err := simplecloud.Open(ctx, "b2://bucket/stored.txt", creds)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()

	calls.mu.Lock()
	auth := calls.authorization
	calls.mu.Unlock()
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("open-id:open-key")); auth != want {
		t.Fatalf("b2_authorize_account sent %q, want %q", auth, want)
	}

	// The host names the bucket; the fake has only "bucket".
	if _, err := simplecloud.Open(ctx, "b2://other/obj.txt", creds); err == nil {
		t.Fatal("Open of a bucket the account does not have succeeded")
	}
}

// httptestServe serves body at every path and returns the server's URL.
func httptestServe(t *testing.T, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
