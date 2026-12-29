package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/cedana/cedana/pkg/door/doortest"
)

// fakeCloud is Cedana Cloud's storage routes and the bucket behind them: whole files, and
// multipart uploads assembled on completion.
type fakeCloud struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	files    map[string][]byte
	parts    map[string]map[int][]byte // upload id → part number → bytes
	calls    []string
	failPart int // a PUT of this part number fails
}

func newFakeCloud(t *testing.T) *fakeCloud {
	f := &fakeCloud{t: t, files: map[string][]byte{}, parts: map[string]map[int][]byte{}}
	mux := http.NewServeMux()
	route := func(action string, fn func(body map[string]any) any) {
		mux.HandleFunc("POST /v1/storage/files:"+action, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.calls = append(f.calls, action)
			res := fn(body)
			f.mu.Unlock()
			json.NewEncoder(w).Encode(res)
		})
	}
	url := func(query string) map[string]string { return map[string]string{"url": f.server.URL + "/blob?" + query} }
	route("upload", func(b map[string]any) any { return url("path=" + b["path"].(string)) })
	route("startMultipart", func(b map[string]any) any {
		id := fmt.Sprintf("u%d", len(f.parts)+1)
		f.parts[id] = map[int][]byte{}
		return map[string]string{"uploadId": id}
	})
	route("uploadPart", func(b map[string]any) any {
		return url(fmt.Sprintf("upload=%s&part=%v", b["uploadId"], b["partNumber"]))
	})
	route("completeMultipart", func(b map[string]any) any {
		var whole []byte
		for i, p := range b["parts"].([]any) {
			p := p.(map[string]any)
			n := int(p["number"].(float64))
			if n != i+1 || p["etag"] != fmt.Sprintf(`"etag-%d"`, n) {
				f.t.Errorf("completed with part %v, want number %d and its ETag", p, i+1)
			}
			whole = append(whole, f.parts[b["uploadId"].(string)][n]...)
		}
		f.files[b["path"].(string)] = whole
		delete(f.parts, b["uploadId"].(string))
		return map[string]any{}
	})
	route("abortMultipart", func(b map[string]any) any {
		delete(f.parts, b["uploadId"].(string))
		return map[string]any{}
	})
	mux.HandleFunc("PUT /blob", func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength < 0 || len(r.TransferEncoding) > 0 {
			http.Error(w, "MissingContentLength", http.StatusLengthRequired)
			return
		}
		data, _ := io.ReadAll(r.Body)
		q := r.URL.Query()
		f.mu.Lock()
		defer f.mu.Unlock()
		if q.Get("upload") == "" {
			f.files[q.Get("path")] = data
			return
		}
		n, _ := strconv.Atoi(q.Get("part"))
		if n == f.failPart {
			http.Error(w, "InternalError", http.StatusInternalServerError)
			return
		}
		f.parts[q.Get("upload")][n] = data
		w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, n))
	})
	f.server = httptest.NewServer(mux) // the bucket
	doortest.Serve(t, mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeCloud) storage() *Storage {
	return &Storage{}
}

// write writes data to path in chunks, as a dump does, and returns Close's error.
func write(t *testing.T, s *Storage, path string, data []byte) error {
	t.Helper()
	w, err := s.Create(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	for rest := data; len(rest) > 0; {
		n := min(7, len(rest))
		if _, err := w.Write(rest[:n]); err != nil {
			w.Close()
			return err
		}
		rest = rest[n:]
	}
	return w.Close()
}

func withPartSize(t *testing.T, n int64) {
	was := PartSize
	PartSize = n
	t.Cleanup(func() { PartSize = was })
}

// A file up to a part goes in one PUT with a Content-Length (presigned PUTs need one); an empty
// file is still made.
func TestSmallFileIsOnePut(t *testing.T) {
	withPartSize(t, 64)
	f := newFakeCloud(t)
	want := bytes.Repeat([]byte("checkpoint"), 5)
	if err := write(t, f.storage(), "cedana://dir/small", want); err != nil {
		t.Fatal(err)
	}
	if err := write(t, f.storage(), "cedana://dir/empty", nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.files["dir/small"], want) || f.files["dir/empty"] == nil || len(f.files["dir/empty"]) != 0 {
		t.Errorf("files %q", f.files)
	}
	if !slices.Equal(f.calls, []string{"upload", "upload"}) {
		t.Errorf("calls %v, want one upload each", f.calls)
	}
}

// A file larger than a part (over 5 GB in S3) goes in parts, completed in order with their ETags.
func TestLargeFileIsMultipart(t *testing.T) {
	withPartSize(t, 16)
	f := newFakeCloud(t)
	want := bytes.Repeat([]byte("0123456789"), 5) // 50 bytes: parts of 16, 16, 16 and 2
	if err := write(t, f.storage(), "cedana://dir/large", want); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.files["dir/large"], want) {
		t.Errorf("assembled %q, want %q", f.files["dir/large"], want)
	}
	if want := []string{"startMultipart", "uploadPart", "uploadPart", "uploadPart", "uploadPart", "completeMultipart"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls %v, want %v", f.calls, want)
	}
}

// A failed part fails the write and aborts the upload, so its parts are not kept.
func TestFailedPartAborts(t *testing.T) {
	withPartSize(t, 16)
	f := newFakeCloud(t)
	f.failPart = 2
	if err := write(t, f.storage(), "cedana://dir/large", bytes.Repeat([]byte("x"), 50)); err == nil {
		t.Fatal("a failed part was not an error")
	}
	if len(f.parts) != 0 || f.files["dir/large"] != nil {
		t.Errorf("left parts %v, files %v", f.parts, f.files)
	}
	if f.calls[len(f.calls)-1] != "abortMultipart" || slices.Contains(f.calls, "completeMultipart") {
		t.Errorf("calls %v, want it aborted and never completed", f.calls)
	}
}

// The upload happens on Close, so a failed upload must be Close's error, not lost.
func TestUploadFailureIsReturnedByClose(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPost {
			json.NewEncoder(w).Encode(map[string]string{"url": server.URL + "/blob"})
			return
		}
		http.Error(w, "InternalError", http.StatusInternalServerError)
	}))
	defer server.Close()
	doortest.Serve(t, server.Config.Handler)
	s := &Storage{}
	if err := write(t, s, "cedana://file", []byte("checkpoint")); err == nil {
		t.Error("Close returned no error for a failed upload")
	}
}

func TestMain(m *testing.M) {
	retryWait = time.Millisecond // the tests' servers answer at once
	os.Exit(m.Run())
}

// A send that failed on the way is sent again, from the spool.
func TestUploadRetried(t *testing.T) {
	var mu sync.Mutex
	puts := 0
	var stored []byte
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost {
			json.NewEncoder(w).Encode(map[string]string{"url": server.URL + "/blob"})
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if puts++; puts == 1 {
			http.Error(w, "SlowDown", http.StatusServiceUnavailable)
			return
		}
		stored = data
	}))
	defer server.Close()
	doortest.Serve(t, server.Config.Handler)
	s := &Storage{}
	if err := write(t, s, "cedana://file", []byte("checkpoint")); err != nil {
		t.Fatal(err)
	}
	if puts != 2 || string(stored) != "checkpoint" {
		t.Errorf("%d sends stored %q, want the whole file on the second", puts, stored)
	}
}

// A file that is not there reads as fs.ErrNotExist, so a scan can tell it from storage failing.
func TestMissingFileIsNotExist(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/storage/files:download":
			json.NewEncoder(w).Encode(map[string]string{"url": server.URL + "/blob" + r.URL.RawQuery})
		case "/blob":
			http.Error(w, "NoSuchKey", http.StatusNotFound)
		default:
			http.Error(w, "Forbidden", http.StatusForbidden)
		}
	}))
	defer server.Close()
	doortest.Serve(t, server.Config.Handler)
	s := &Storage{}
	file, err := s.Open(context.Background(), PATH_PREFIX+"dir/gone.manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("reading a missing file: %v, want fs.ErrNotExist", err)
	}
	doortest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "Forbidden", http.StatusForbidden) }))
	file, _ = s.Open(context.Background(), PATH_PREFIX+"dir/gone.manifest.json")
	if _, err := io.ReadAll(file); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("reading with storage refusing: %v, want an error other than fs.ErrNotExist", err)
	}
}
