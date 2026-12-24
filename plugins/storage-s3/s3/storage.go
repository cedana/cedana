package s3

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	cedana_config "github.com/cedana/cedana/pkg/config"
	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/rs/zerolog/log"
)

const PATH_PREFIX = "s3://"

// S3 storage
type Storage struct {
	client *s3.Client
}

func NewStorage(ctx context.Context) (cedana_io.Storage, error) {
	if cedana_config.Global.AWS.Region == "" {
		log.Ctx(ctx).Warn().Str("storage", "S3").Msg("AWS Region is not set in the configuration")
	}

	if cedana_config.Global.AWS.Endpoint != "" {
		log.Ctx(ctx).Info().Str("storage", "S3").Msgf("Using custom S3 endpoint: %s", cedana_config.Global.AWS.Endpoint)
	}

	cfg, err := LoadAWSConfig(ctx, cedana_config.Global.AWS)
	if err != nil {
		return nil, err
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint := cedana_config.Global.AWS.Endpoint; endpoint != "" {
			o.BaseEndpoint = &endpoint
			o.UsePathStyle = true
		}
	})

	storage := &Storage{
		client: client,
	}

	return storage, nil
}

func (s *Storage) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	bucket, key, err := s.sanitizePath(path)
	log.Ctx(ctx).Debug().Str("bucket", bucket).Str("key", key).Msg("using S3 storage path")
	if err != nil {
		return nil, err
	}

	// Sanity check: ensure the bucket exists
	_, err = s.client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: &bucket,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to access bucket %q: %w", bucket, err)
	}

	return NewFile(ctx, s.client, bucket, key), nil
}

func (s *Storage) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	bucket, key, err := s.sanitizePath(path)
	if err != nil {
		return nil, err
	}

	// Sanity check: ensure the bucket exists
	_, err = s.client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: &bucket,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to access bucket %q: %w", bucket, err)
	}

	return NewFile(ctx, s.client, bucket, key), nil
}

// Delete deletes the object at path, and those under it: a streamed checkpoint is a directory.
func (s *Storage) Delete(ctx context.Context, path string) error {
	bucket, key, err := s.sanitizePath(path)
	if err != nil {
		return err
	}
	names, err := s.ReadDir(ctx, path)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := s.Delete(ctx, PATH_PREFIX+bucket+"/"+key+"/"+name); err != nil {
			return err
		}
	}
	if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bucket, Key: &key}); err != nil {
		return fmt.Errorf("failed to delete object %s/%s: %w", bucket, key, err)
	}
	return nil
}

func (s *Storage) IsDir(_ context.Context, path string) (bool, error) {
	_, _, err := s.directory(path)
	if err != nil {
		return false, err
	}

	return true, nil // S3 does not support directories in the same way as local filesystems
}

// ReadDir lists the names directly under path.
func (s *Storage) ReadDir(ctx context.Context, path string) ([]string, error) {
	bucket, prefix, err := s.directory(path)
	if err != nil {
		return nil, err
	}

	query := &s3.ListObjectsV2Input{
		Bucket:    &bucket,
		Prefix:    &prefix,
		Delimiter: aws.String("/"),
	}

	var list []string

	paginator := s3.NewListObjectsV2Paginator(s.client, query)
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list objects in bucket %s: %w", bucket, err)
		}

		for _, dir := range page.CommonPrefixes {
			list = append(list, strings.TrimSuffix(strings.TrimPrefix(aws.ToString(dir.Prefix), prefix), "/"))
		}
		for _, obj := range page.Contents {
			if name := strings.TrimPrefix(aws.ToString(obj.Key), prefix); name != "" { // not the directory's own marker
				list = append(list, name)
			}
		}
	}

	return list, nil
}

func (s *Storage) IsRemote() bool {
	return true
}

func (s *Storage) CreatePath(ctx context.Context, dir, name string) (path string, cleanup func(cancel bool) error, err error) {
	return "", nil, fmt.Errorf("S3 Plugin Does not support CreatePath()")
}

func (s *Storage) ReadPath(ctx context.Context, path string) (string, func() error, error) {
	return path, nil, nil
}

/////////////
// Helpers //
/////////////

// directory is the bucket and the prefix of what is in a directory, which may be the whole bucket.
func (s *Storage) directory(path string) (bucket string, prefix string, err error) {
	if bucket, ok := strings.CutPrefix(strings.TrimRight(path, "/"), PATH_PREFIX); ok && bucket != "" && !strings.Contains(bucket, "/") {
		return bucket, "", nil
	}
	bucket, key, err := s.sanitizePath(path)
	return bucket, key + "/", err // an S3 directory bucket takes only a prefix that ends so
}

// sanitizePath is the bucket and the key of an object. Slashes that a checkpoint directory was given
// after it, or twice, are not in the key: whoever lists the directory looks the object up without them.
func (s *Storage) sanitizePath(p string) (bucket string, key string, err error) {
	if !strings.HasPrefix(p, PATH_PREFIX) {
		return "", "", fmt.Errorf("path must start with %s", PATH_PREFIX)
	}

	bucket, key, _ = strings.Cut(strings.TrimPrefix(strings.TrimPrefix(p, PATH_PREFIX), "/"), "/")
	key = strings.TrimPrefix(path.Clean("/"+key), "/")
	if bucket == "" || key == "" {
		return "", "", fmt.Errorf("path must be of the form %s<bucket>/<key>", PATH_PREFIX)
	}

	return bucket, key, nil
}
