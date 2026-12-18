package simplecloud

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// httpDrainLimit bounds how much of a failed response's body NewReader reads
// so the connection can be reused. A longer body closes the connection
// instead: HTTPBucket reads whatever URL it is given, and an error body has no
// size limit of its own.
const httpDrainLimit = 64 << 10

// HTTPBucket implements Reader for HTTP and HTTPS sources. It does not support
// writes; use a different backend for upload destinations.
type HTTPBucket struct {
	// Client issues the GET requests; if nil at construction, NewHTTPBucket
	// substitutes http.DefaultClient.
	Client *http.Client
	// URL is the base URL whose scheme, host, credentials, and path are reused
	// for every request.
	URL *url.URL
}

// NewHTTPBucket constructs an HTTPBucket with the given base URL. The scheme,
// host, any credentials, and any base path are reused for every request; the
// per-call path is joined onto the base path in NewReader. If client is nil,
// http.DefaultClient is used.
func NewHTTPBucket(client *http.Client, path string) (*HTTPBucket, error) {
	if client == nil {
		client = http.DefaultClient
	}
	u, err := url.Parse(path)
	if err != nil {
		return nil, err
	}
	return &HTTPBucket{
		Client: client,
		URL:    u,
	}, nil
}

// NewReader issues a GET request for path joined onto the bucket's base URL and
// returns the response body. A base path, if any, is preserved as a prefix (so
// a base of https://host/v1 and a path of /obj.gz requests /v1/obj.gz). Non-2xx
// responses are returned as an error with the URL redacted. The caller must
// close the returned ReadCloser when done.
func (h *HTTPBucket) NewReader(ctx context.Context, path string) (io.ReadCloser, error) {
	// JoinPath returns a fresh *url.URL, copying scheme, host, and credentials
	// without mutating the bucket's base URL.
	u := h.URL.JoinPath(path)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}

	resp, err := h.Client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, httpDrainLimit))
		resp.Body.Close()
		err = fmt.Errorf("GET %s: %s", u.Redacted(), resp.Status)
		if resp.StatusCode == http.StatusNotFound {
			return nil, notExist(err)
		}
		return nil, err
	}

	return resp.Body, nil
}
