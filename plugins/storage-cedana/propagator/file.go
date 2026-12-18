package propagator

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// A file read from cedana:// storage.
type File struct {
	ctx context.Context
	url func() (string, error) // to download it from

	reader io.ReadCloser
}

func (c *File) Read(p []byte) (int, error) {
	if c.reader == nil {
		url, err := c.url()
		if err != nil {
			return 0, err
		}
		// Sent again while nothing has been read: after, the reader would see bytes twice.
		err = retry(c.ctx, func() error {
			req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, url, nil)
			if err != nil {
				return err
			}
			resp, err := dataClient.Do(req)
			if err != nil {
				return transient{err}
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				return failed(resp, fmt.Errorf("failed to download: %s", resp.Status))
			}
			c.reader = resp.Body
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return c.reader.Read(p)
}

func (c *File) Close() error {
	if c.reader != nil {
		return c.reader.Close()
	}
	return nil
}

// PartSize is how much of a file is spooled to disk before it is sent: a file up to this size goes
// in one PUT, and a larger one in parts of this size. S3 takes up to 10,000 parts, so a file may be
// up to about 1.25 TiB.
var PartSize int64 = 128 << 20

// upload is a file being written to cedana:// storage, spooled to disk one part at a time: a
// presigned PUT needs a Content-Length, which a streamed (chunked) body cannot give.
type upload struct {
	ctx     context.Context
	storage *Storage
	path    string

	spool    *os.File
	size     int64  // bytes in the spool
	uploadID string // once the first part is sent
	parts    []part
	err      error // the first failure; nothing more is sent after it
}

type part struct {
	Number int32  `json:"number"`
	ETag   string `json:"etag"`
}

func (u *upload) Write(p []byte) (int, error) {
	if u.err != nil {
		return 0, u.err
	}
	written := 0
	for len(p) > 0 {
		if u.spool == nil {
			if u.spool, u.err = os.CreateTemp("", "cedana-upload-*"); u.err != nil {
				return written, fmt.Errorf("failed to create upload spool: %w", u.err)
			}
		}
		n, err := u.spool.Write(p[:min(int64(len(p)), PartSize-u.size)])
		written, u.size, p = written+n, u.size+int64(n), p[n:]
		if err == nil && u.size == PartSize {
			err = u.sendPart()
		}
		if err != nil {
			u.err = err
			return written, err
		}
	}
	return written, nil
}

// Close sends what is left: in one PUT if no part was sent, else as the last part, and then
// completes the upload. A multipart upload that fails is aborted.
func (u *upload) Close() error {
	defer func() {
		if u.spool != nil {
			u.spool.Close()
			os.Remove(u.spool.Name())
		}
	}()
	if u.err == nil && u.uploadID == "" {
		var res struct {
			URL string `json:"url"`
		}
		if err := u.storage.post(u.ctx, "upload", map[string]any{"path": u.path}, &res); err != nil {
			return fmt.Errorf("failed to get upload URL: %w", err)
		}
		_, err := u.put(res.URL)
		return err
	}
	if u.err == nil && u.size > 0 {
		u.err = u.sendPart()
	}
	if u.err == nil {
		u.err = u.storage.post(u.ctx, "completeMultipart", map[string]any{"path": u.path, "uploadId": u.uploadID, "parts": u.parts}, nil)
	}
	if u.err != nil && u.uploadID != "" {
		// Its parts would otherwise be kept, and paid for, until the bucket's lifecycle drops them.
		// Asked even when the upload was cancelled, but not waited on for long.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(u.ctx), abortTimeout)
		_ = u.storage.post(ctx, "abortMultipart", map[string]any{"path": u.path, "uploadId": u.uploadID}, nil)
		cancel()
	}
	return u.err
}

// abortTimeout is how long a failed upload waits for its parts to be dropped.
const abortTimeout = 30 * time.Second

// sendPart sends the spool as the next part, starting the multipart upload with the first.
func (u *upload) sendPart() error {
	if u.uploadID == "" {
		var res struct {
			UploadID string `json:"uploadId"`
		}
		if err := u.storage.post(u.ctx, "startMultipart", map[string]any{"path": u.path}, &res); err != nil {
			return fmt.Errorf("failed to start the upload: %w", err)
		}
		u.uploadID = res.UploadID
	}
	number := int32(len(u.parts) + 1)
	var res struct {
		URL string `json:"url"`
	}
	if err := u.storage.post(u.ctx, "uploadPart", map[string]any{"path": u.path, "uploadId": u.uploadID, "partNumber": number}, &res); err != nil {
		return fmt.Errorf("failed to get the URL of part %d: %w", number, err)
	}
	etag, err := u.put(res.URL)
	if err != nil {
		return fmt.Errorf("part %d: %w", number, err)
	}
	u.parts = append(u.parts, part{Number: number, ETag: etag})
	u.size = 0
	if err := u.spool.Truncate(0); err != nil {
		return err
	}
	_, err = u.spool.Seek(0, io.SeekStart)
	return err
}

// put sends the spool (nothing, if none) to url with its Content-Length, and returns its ETag. The
// spool is still there, so a send that failed on the way is sent again.
func (u *upload) put(url string) (etag string, err error) {
	err = retry(u.ctx, func() error {
		var body io.Reader = http.NoBody
		if u.spool != nil {
			if _, err := u.spool.Seek(0, io.SeekStart); err != nil {
				return err
			}
			body = io.LimitReader(u.spool, u.size)
		}
		req, err := http.NewRequestWithContext(u.ctx, http.MethodPut, url, body)
		if err != nil {
			return err
		}
		req.ContentLength = u.size
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := dataClient.Do(req)
		if err != nil {
			return transient{fmt.Errorf("upload failed: %w", err)}
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return failed(resp, fmt.Errorf("upload failed with status: %s", resp.Status))
		}
		etag = resp.Header.Get("ETag")
		return nil
	})
	return etag, err
}
