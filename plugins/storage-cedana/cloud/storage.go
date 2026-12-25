package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/cedana/cedana/pkg/door"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/utils"
)

const PATH_PREFIX = "cedana://"

// Cedana managed storage, whose files the spoke gives signed URLs for through the node's door
type Storage struct{}

func NewStorage(ctx context.Context) (cedana_io.Storage, error) {
	return &Storage{}, nil
}

func (s *Storage) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	path, err := s.sanitizePath(path)
	if err != nil {
		return nil, err
	}

	// The URL is asked for once the file is read: a reader can start long after it opens.
	return &File{ctx: ctx, url: func() (string, error) {
		var res struct {
			URL string `json:"url"`
		}
		if err := s.post(ctx, "download", map[string]any{"path": path}, &res); err != nil {
			return "", fmt.Errorf("failed to get download URL: %w", err)
		}
		return res.URL, nil
	}}, nil
}

func (s *Storage) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	path, err := s.sanitizePath(path)
	if err != nil {
		return nil, err
	}

	// The URL to send it to is asked for once it is written: a dump can outlast a URL.
	return &upload{ctx: ctx, storage: s, path: path}, nil
}

// Delete deletes the file at path, and those under it: a streamed checkpoint is a directory.
func (s *Storage) Delete(ctx context.Context, path string) error {
	path, err := s.sanitizePath(path)
	if err != nil {
		return err
	}

	// First, as a caller who may not list may still delete a file
	if err := s.post(ctx, "delete", map[string]any{"path": path}, nil); err != nil {
		return fmt.Errorf("failed to delete: %v", err)
	}
	names, err := s.ReadDir(ctx, PATH_PREFIX+path)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := s.Delete(ctx, PATH_PREFIX+strings.TrimRight(path, "/")+"/"+name); err != nil {
			return err
		}
	}
	return nil
}

func (s *Storage) IsDir(ctx context.Context, path string) (bool, error) {
	path, err := s.directory(path)
	if err != nil {
		return false, err
	}
	// A directory marker can fill the first page without yielding a child name.
	for token := ""; ; {
		names, next, err := s.list(ctx, path, 1, token)
		if err != nil || len(names) > 0 || next == "" {
			return len(names) > 0, err
		}
		token = next
	}
}

func (s *Storage) ReadDir(ctx context.Context, path string) ([]string, error) {
	path, err := s.directory(path)
	if err != nil {
		return nil, err
	}
	var all []string
	for token := ""; ; {
		names, next, err := s.list(ctx, path, LIST_PAGE, token)
		if err != nil {
			return nil, err
		}
		all = append(all, names...)
		if next == "" {
			return all, nil
		}
		token = next
	}
}

// How many names one call lists.
const LIST_PAGE = 1000

// list returns a page of the names directly under path, and the token of the next page; none
// after the last.
func (s *Storage) list(ctx context.Context, path string, size int, token string) ([]string, string, error) {
	var res struct {
		Names []string `json:"names"`
		Next  string   `json:"nextPageToken"`
	}
	query := url.Values{"path": {path}, "pageSize": {strconv.Itoa(size)}}
	if token != "" {
		query.Set("pageToken", token)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, door.URL+"/v1/storage/files?"+query.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	if err := retry(ctx, func() error { return s.do(req, &res) }); err != nil {
		return nil, "", fmt.Errorf("failed to list directory: %v", err)
	}
	return res.Names, res.Next, nil
}

func (s *Storage) IsRemote() bool {
	return true
}

func (s *Storage) CreatePath(ctx context.Context, dir, name string) (path string, cleanup func(cancel bool) error, err error) {
	return "", nil, errors.New("cedana:// storage does not support CreatePath")
}

func (s *Storage) ReadPath(ctx context.Context, path string) (string, func() error, error) {
	return path, nil, nil
}

/////////////
// Helpers //
/////////////

// post calls the action (download, upload, delete, and the multipart ones) on a file. Only
// startMultipart is sent once: sent again, it would leave an upload behind.
func (s *Storage) post(ctx context.Context, action string, in, res any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	send := func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, door.URL+"/v1/storage/files:"+action, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		return s.do(req, res)
	}
	if action == "startMultipart" {
		return send()
	}
	return retry(ctx, send)
}

// do sends req, and decodes a successful response into res (if not nil)
func (s *Storage) do(req *http.Request, res any) error {
	resp, err := apiClient.Do(req)
	if err != nil {
		return transient{err}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return failed(resp, errors.New(utils.HTTPErrorMessage(resp.Status, body)))
	}
	if res == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(res)
}

// directory is the path of a directory: unlike a file's, it may be the whole storage, "cedana://".
func (s *Storage) directory(path string) (string, error) {
	if strings.TrimRight(strings.TrimPrefix(path, PATH_PREFIX), "/") == "" && strings.HasPrefix(path, PATH_PREFIX) {
		return "/", nil
	}
	return s.sanitizePath(path)
}

func (s *Storage) sanitizePath(path string) (string, error) {
	if !strings.HasPrefix(path, PATH_PREFIX) {
		return "", fmt.Errorf("path must start with %s", PATH_PREFIX)
	}

	path = strings.TrimPrefix(path, PATH_PREFIX)
	path = strings.TrimPrefix(path, "/")

	if path == "" {
		return "", fmt.Errorf("path cannot be empty")
	}

	return path, nil
}
