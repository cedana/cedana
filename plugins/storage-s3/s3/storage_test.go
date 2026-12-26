package s3

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/cedana/cedana/pkg/config"
)

// serveBucket is an S3 endpoint with one bucket, "b", of the objects by key.
func serveBucket(t *testing.T, objects map[string]string) {
	t.Helper()
	type item struct{ Key, Prefix string }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if bucket != "b" {
			http.Error(w, "", http.StatusNotFound)
			return
		}
		switch {
		case r.Method == http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			objects[key] = string(body)
		case r.Method == http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Query().Has("list-type"):
			var list struct {
				XMLName        xml.Name `xml:"ListBucketResult"`
				Contents       []item
				CommonPrefixes []item
			}
			prefix := r.URL.Query().Get("prefix")
			for key := range objects {
				name, under := strings.CutPrefix(key, prefix)
				if !under {
					continue
				}
				if dir, _, nested := strings.Cut(name, "/"); nested && r.URL.Query().Get("delimiter") == "/" {
					if d := (item{Prefix: prefix + dir + "/"}); !slices.Contains(list.CommonPrefixes, d) {
						list.CommonPrefixes = append(list.CommonPrefixes, d)
					}
					continue
				}
				list.Contents = append(list.Contents, item{Key: key})
			}
			_ = xml.NewEncoder(w).Encode(list)
		}
	}))
	saved := config.Global.AWS
	config.Global.AWS = config.AWS{CredentialsMode: CredentialsModeStatic, AccessKeyID: "a", SecretAccessKey: "s", Region: "us-east-1", Endpoint: server.URL}
	t.Cleanup(func() { server.Close(); config.Global.AWS = saved })
}

// Checkpoints can be kept in the bucket itself, and are found, and deleted whole, however many
// slashes the directory was given with.
func TestStorage(t *testing.T) {
	ctx := t.Context()
	for _, dir := range []string{"s3://b", "s3://b/", "s3://b/ckpts", "s3://b/ckpts/"} {
		objects := map[string]string{"other/file": "x", "ckpts-old/file": "x"}
		serveBucket(t, objects)
		s, err := NewStorage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"c1.tar", "c2/img-0", "c2/img-1"} {
			w, err := s.Create(ctx, dir+"/"+name) // as a dump names it
			if err != nil {
				t.Fatal(err)
			}
			if _, err = w.Write([]byte("data")); err != nil {
				t.Fatal(err)
			}
			if err = w.Close(); err != nil {
				t.Fatal(err)
			}
		}
		names, err := s.ReadDir(ctx, dir)
		if err != nil || !slices.Contains(names, "c1.tar") || !slices.Contains(names, "c2") || slices.Contains(names, "c2/img-0") {
			t.Errorf("%s lists %v, %v", dir, names, err)
		}
		if isDir, err := s.IsDir(ctx, dir); err != nil || !isDir {
			t.Errorf("%s is a directory: %v, %v", dir, isDir, err)
		}
		for _, name := range []string{"c1.tar", "c2", "gone"} {
			if err := s.Delete(ctx, strings.TrimRight(dir, "/")+"/"+name); err != nil { // as the scan of it does
				t.Errorf("%s: delete %s: %v", dir, name, err)
			}
		}
		if len(objects) != 2 {
			t.Errorf("%s: left after deleting all: %v", dir, objects)
		}
		if err := s.Delete(ctx, "s3://b/"); err == nil {
			t.Error("deleted a whole bucket")
		}
	}
}
