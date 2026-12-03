package simplecloud_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/mtgban/simplecloud"
)

// The delete fakes hold one object, deletedKey, have nothing at missingKey,
// and refuse everything else, so a key sent with its leading slash still on
// is refused rather than quietly matched.
const (
	deletedKey = "dumps/a.json.xz"
	missingKey = "dumps/gone.json.xz"
	lockedKey  = "dumps/locked.json.xz" // B2 only: its one version refuses to be deleted
)

// serveS3Delete answers DeleteObject for listingS3, which addresses the bucket
// path-style.
func serveS3Delete(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/bucket/" + deletedKey:
		w.WriteHeader(http.StatusNoContent)
	case "/bucket/" + missingKey:
		// S3 itself answers 204 here; an S3-compatible store may not.
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>`)
	default:
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>refused</Message></Error>`)
	}
}

// serveGCSDelete answers objects.delete for listingGCS.
func serveGCSDelete(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/storage/v1/b/bucket/o/" + deletedKey:
		w.WriteHeader(http.StatusNoContent)
	case "/storage/v1/b/bucket/o/" + missingKey:
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error": {"code": 404, "message": "No such object"}}`)
	default:
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error": {"code": 403, "message": "refused"}}`)
	}
}

// b2Version is one entry of a b2_list_file_versions answer.
type b2Version struct {
	FileID   string `json:"fileId"`
	FileName string `json:"fileName"`
	Action   string `json:"action"`
}

// b2Versions is what serveB2Versions holds, newest first within a name, as B2
// sorts it. Each name is followed by a longer one it prefixes, which Delete
// must not touch.
var b2Versions = []b2Version{
	{"v3", deletedKey, "upload"},
	{"v2", deletedKey, "hide"},
	{"v1", deletedKey, "upload"},
	{"started", deletedKey, "start"},
	{"bak", deletedKey + ".bak", "upload"},
	{"old", missingKey + ".old", "upload"},
	{"deny", lockedKey, "upload"},
}

// serveB2Versions answers b2_list_file_versions for refusingB2 from
// b2Versions, and refuses refusedPrefix.
func serveB2Versions(w http.ResponseWriter, r *http.Request) {
	var req struct{ Prefix string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Prefix == refusedPrefix {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"status": 400, "code": "bad_request", "message": "refused"}`)
		return
	}
	var files []b2Version
	for _, v := range b2Versions {
		if strings.HasPrefix(v.FileName, req.Prefix) {
			files = append(files, v)
		}
	}
	if err := json.NewEncoder(w).Encode(map[string]any{"files": files}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// serveB2Delete answers b2_delete_file_version for refusingB2, recording every
// attempt. v2 is answered as already deleted, as if a concurrent Delete got
// there first, and "deny" is refused.
func serveB2Delete(w http.ResponseWriter, r *http.Request, calls *b2Calls) {
	var req struct{ FileID, FileName string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	calls.mu.Lock()
	calls.deleted = append(calls.deleted, req.FileID)
	calls.mu.Unlock()

	switch req.FileID {
	case "v2":
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"status": 400, "code": "file_not_present", "message": "File not present: `+req.FileName+` v2"}`)
	case "deny":
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"status": 400, "code": "bad_request", "message": "refused"}`)
	default:
		if err := json.NewEncoder(w).Encode(req); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}
}

// TestDelete_CloudBackends runs each cloud backend's Delete against a fake of
// its API: an object that exists, the same with the leading slash NewWriter
// strips, an object that does not exist, and a refusal.
func TestDelete_CloudBackends(t *testing.T) {
	backends := []struct {
		name string
		new  func(t *testing.T) simplecloud.Deleter
	}{
		{"s3", func(t *testing.T) simplecloud.Deleter { b, _ := listingS3(t); return b }},
		{"gcs", func(t *testing.T) simplecloud.Deleter { b, _ := listingGCS(t); return b }},
		{"b2", func(t *testing.T) simplecloud.Deleter { b, _ := refusingB2(t); return b }},
	}
	cases := []struct {
		name, path string
		wantErr    bool
	}{
		{"exists", deletedKey, false},
		{"leading slash", "/" + deletedKey, false},
		{"missing", missingKey, false},
		{"refused", refusedPrefix, true},
	}
	for _, be := range backends {
		for _, tc := range cases {
			t.Run(be.name+"/"+tc.name, func(t *testing.T) {
				err := be.new(t).Delete(ctx, tc.path)
				if (err != nil) != tc.wantErr {
					t.Errorf("Delete(%q) = %v, want error: %v", tc.path, err, tc.wantErr)
				}
			})
		}
	}
}

// TestB2Bucket_DeleteRemovesEveryVersion pins the B2 choice: every version of
// the name goes, oldest first, so deleting a rebuilt object does not bring its
// previous upload back, while a longer name sharing the prefix and an
// unfinished large file are left alone.
func TestB2Bucket_DeleteRemovesEveryVersion(t *testing.T) {
	tests := []struct {
		name, path string
		want       []string
	}{
		{"every version, oldest first", deletedKey, []string{"v1", "v2", "v3"}},
		{"no versions", missingKey, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bucket, calls := refusingB2(t)
			if err := bucket.Delete(ctx, tt.path); err != nil {
				t.Fatalf("Delete(%q): %v", tt.path, err)
			}
			if !slices.Equal(calls.deleted, tt.want) {
				t.Errorf("deleted versions %q, want %q", calls.deleted, tt.want)
			}
		})
	}

	t.Run("refused delete is an error", func(t *testing.T) {
		bucket, _ := refusingB2(t)
		err := bucket.Delete(ctx, lockedKey)
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("Delete(%q) = %v, want the refusal", lockedKey, err)
		}
	})
}

// Deleter is optional, and HTTP has no delete; see
// TestList_HTTPDoesNotImplementLister.
func TestDelete_HTTPDoesNotImplementDeleter(t *testing.T) {
	if _, ok := any(&simplecloud.HTTPBucket{}).(simplecloud.Deleter); ok {
		t.Error("HTTPBucket implements Deleter; HTTP has no delete operation")
	}
}

func TestFileBucket_Delete(t *testing.T) {
	// deleted asserts that Delete(path) succeeds and leaves nothing to read.
	deleted := func(t *testing.T, bucket *simplecloud.FileBucket, path string) {
		t.Helper()
		if err := bucket.Delete(ctx, path); err != nil {
			t.Fatalf("Delete(%q): %v", path, err)
		}
		if _, err := bucket.NewReader(ctx, path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("NewReader(%q) after Delete: %v, want ErrNotExist", path, err)
		}
		// Again, as a retried prune would.
		if err := bucket.Delete(ctx, path); err != nil {
			t.Fatalf("second Delete(%q): %v", path, err)
		}
	}
	isDir := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, syscall.EISDIR) {
			t.Errorf("Delete of a directory = %v, want EISDIR", err)
		}
	}

	t.Run("no Root", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "dumps", "a.json.xz")
		writeFile(t, path, "x")
		bucket := &simplecloud.FileBucket{}
		deleted(t, bucket, path)
		isDir(t, bucket.Delete(ctx, filepath.Join(dir, "dumps")))
	})

	t.Run("Root, written with a leading slash", func(t *testing.T) {
		bucket := &simplecloud.FileBucket{Root: t.TempDir()}
		w, err := bucket.NewWriter(ctx, "/"+deletedKey)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, "x")
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		deleted(t, bucket, "/"+deletedKey)
		isDir(t, bucket.Delete(ctx, "dumps"))
	})

	t.Run("Root refuses a path that leaves it", func(t *testing.T) {
		parent := t.TempDir()
		outside := filepath.Join(parent, "outside.json.xz")
		writeFile(t, outside, "x")
		bucket := &simplecloud.FileBucket{Root: filepath.Join(parent, "root")}
		if err := os.Mkdir(bucket.Root, 0755); err != nil {
			t.Fatal(err)
		}
		if err := bucket.Delete(ctx, "../outside.json.xz"); err == nil {
			t.Error("Delete outside Root succeeded")
		}
		if _, err := os.Stat(outside); err != nil {
			t.Errorf("file outside Root: %v", err)
		}
	})

	t.Run("missing Root", func(t *testing.T) {
		bucket := &simplecloud.FileBucket{Root: filepath.Join(t.TempDir(), "none")}
		if err := bucket.Delete(ctx, deletedKey); err != nil {
			t.Errorf("Delete under a missing Root: %v", err)
		}
	})

	t.Run("symlink is removed, not its target", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.json.xz")
		link := filepath.Join(dir, "link.json.xz")
		writeFile(t, target, "x")
		if err := os.Symlink("target.json.xz", link); err != nil {
			t.Fatal(err)
		}
		bucket := &simplecloud.FileBucket{Root: dir}
		if err := bucket.Delete(ctx, "link.json.xz"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("link after Delete: %v", err)
		}
		if _, err := os.Stat(target); err != nil {
			t.Errorf("target after Delete: %v", err)
		}
	})
}
