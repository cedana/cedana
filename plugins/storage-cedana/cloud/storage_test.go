package cloud

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/cedana/cedana/pkg/door/doortest"
)

// Files are written to and read from the URLs the storage routes hand out through the door;
// a path is a directory when something is listed under it
func TestStorage(t *testing.T) {
	files := map[string][]byte{}
	path := func(r *http.Request) string {
		var body struct{ Path string }
		json.NewDecoder(r.Body).Decode(&body)
		return body.Path
	}
	mux := http.NewServeMux()
	refuse := false
	doortest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse {
			http.Error(w, `{"code": 403, "message": "not yours"}`, http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	bucket := httptest.NewServer(mux)
	defer bucket.Close()
	url := func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"url": bucket.URL + "/blob?path=" + path(r)})
	}
	mux.HandleFunc("POST /v1/storage/files:upload", url)
	mux.HandleFunc("POST /v1/storage/files:download", url)
	mux.HandleFunc("POST /v1/storage/files:delete", func(w http.ResponseWriter, r *http.Request) {
		delete(files, path(r))
		w.Write([]byte("{}"))
	})
	mux.HandleFunc("GET /v1/storage/files", func(w http.ResponseWriter, r *http.Request) {
		names := []string{}
		for file := range files {
			if name, under := strings.CutPrefix(file, r.URL.Query().Get("path")+"/"); under {
				names = append(names, name)
			}
		}
		json.NewEncoder(w).Encode(map[string][]string{"names": names})
	})
	mux.HandleFunc("/blob", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			files[r.URL.Query().Get("path")], _ = io.ReadAll(r.Body)
			return
		}
		w.Write(files[r.URL.Query().Get("path")])
	})

	ctx := context.Background()
	s := &Storage{}

	w, err := s.Create(ctx, "cedana://dir/file")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("checkpoint"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := s.Open(ctx, "cedana://dir/file")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(r); string(got) != "checkpoint" {
		t.Errorf("read %q, want the bytes written", got)
	}
	r.Close()

	if names, err := s.ReadDir(ctx, "cedana://dir"); err != nil || !slices.Equal(names, []string{"file"}) {
		t.Errorf("ReadDir = %v, %v, want [file]", names, err)
	}
	if dir, _ := s.IsDir(ctx, "cedana://dir"); !dir {
		t.Error("a path with a file under it is not a directory")
	}
	if dir, _ := s.IsDir(ctx, "cedana://dir/file"); dir {
		t.Error("a file is a directory")
	}

	if err := s.Delete(ctx, "cedana://dir/file"); err != nil {
		t.Fatal(err)
	}
	if dir, _ := s.IsDir(ctx, "cedana://dir"); dir {
		t.Error("the file is still listed after Delete")
	}
	files["streamed/img-0"], files["streamed/img-1"], files["streamed-2/img-0"] = nil, nil, nil
	if err := s.Delete(ctx, "cedana://streamed"); err != nil || len(files) != 1 {
		t.Errorf("left after deleting a streamed checkpoint: %v, %v", slices.Collect(maps.Keys(files)), err)
	}

	refuse = true
	r, err = s.Open(ctx, "cedana://dir/file")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err == nil {
		t.Error("read what the spoke refuses")
	}
}

// An object with the directory's own key consumes a listing slot but has no child name.
func TestDirectoryMarker(t *testing.T) {
	doortest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pageToken") == "" {
			io.WriteString(w, `{"names":[],"nextPageToken":"next+page"}`)
			return
		}
		if r.URL.Query().Get("pageToken") != "next+page" {
			t.Error("bad token")
		}
		io.WriteString(w, `{"names":["child"]}`)
	}))
	s := &Storage{}
	if dir, err := s.IsDir(t.Context(), "cedana://dir"); err != nil || !dir {
		t.Errorf("directory hidden by marker: %v, %v", dir, err)
	}
	if names, err := s.ReadDir(t.Context(), "cedana://dir"); err != nil || !slices.Equal(names, []string{"child"}) {
		t.Errorf("ReadDir: %v, %v", names, err)
	}
}

// "cedana://" itself, where checkpoints go unless told otherwise, is a directory.
func TestWholeStorage(t *testing.T) {
	doortest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("path"); got != "/" {
			t.Errorf("listed %q, want /", got)
		}
		io.WriteString(w, `{"names":["a.tar"]}`)
	}))
	s := &Storage{}
	for _, path := range []string{"cedana://", "cedana:///"} {
		if dir, err := s.IsDir(t.Context(), path); err != nil || !dir {
			t.Errorf("IsDir(%s) = %v, %v", path, dir, err)
		}
		if names, err := s.ReadDir(t.Context(), path); err != nil || !slices.Equal(names, []string{"a.tar"}) {
			t.Errorf("ReadDir(%s) = %v, %v", path, names, err)
		}
	}
	if _, err := s.Open(t.Context(), "cedana://"); err == nil {
		t.Error("opened the whole storage as a file")
	}
}
