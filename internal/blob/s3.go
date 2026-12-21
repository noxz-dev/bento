package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"bento/internal/config"
	"bento/internal/core"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const maxRetries = 4 // callers retry too

type s3Store struct {
	client *minio.Client
	bucket string
	prefix string // "" or ends with "/"
}

// NewS3 does not contact the bucket, so a wrong setting shows at the first call.
// Endpoint is a host with an optional port; a leading https:// is accepted.
func NewS3(cfg config.Blob) (core.BlobStore, error) {
	if cfg.Bucket == "" || cfg.Endpoint == "" {
		return nil, errors.New("blob: endpoint and bucket are required")
	}
	host, plain := strings.CutPrefix(cfg.Endpoint, "http://")
	if plain && !cfg.Insecure {
		return nil, fmt.Errorf("blob: endpoint %s is not encrypted; set blob.insecure to use it", cfg.Endpoint)
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "https://"), "/")
	key, err := secretKey(cfg)
	if err != nil {
		return nil, err
	}
	client, err := minio.New(host, &minio.Options{
		Creds:      credentials.NewStaticV4(cfg.AccessKey, key, ""),
		Secure:     !cfg.Insecure,
		Region:     cfg.Region,
		MaxRetries: maxRetries,
	})
	if err != nil {
		return nil, fmt.Errorf("blob: %w", err)
	}
	prefix := strings.Trim(cfg.Prefix, "/")
	if prefix != "" {
		if err := checkKey(prefix); err != nil {
			return nil, fmt.Errorf("blob: prefix: %w", err)
		}
		prefix += "/"
	}
	return &s3Store{client: client, bucket: cfg.Bucket, prefix: prefix}, nil
}

func secretKey(cfg config.Blob) (string, error) {
	var key string
	switch {
	case cfg.SecretKeyFile != "":
		b, err := os.ReadFile(cfg.SecretKeyFile)
		if err != nil {
			return "", fmt.Errorf("blob: secret key: %w", err)
		}
		key = strings.TrimSpace(string(b))
	case cfg.SecretKeyEnv != "":
		key = strings.TrimSpace(os.Getenv(cfg.SecretKeyEnv))
	}
	// Without a key minio-go would send anonymous requests, which fail later with a less helpful message.
	if key == "" || cfg.AccessKey == "" {
		return "", errors.New("blob: access_key and a secret key from secret_key_file or secret_key_env are required")
	}
	return key, nil
}

// Put accepts size -1 for an unknown size.
func (s *s3Store) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if err := checkKey(key); err != nil {
		return err
	}
	body, n, cleanup, err := measure(ctx, r)
	if err != nil {
		return fmt.Errorf("put blob %s: %w", key, err)
	}
	defer cleanup()
	if size >= 0 && n != size {
		return fmt.Errorf("put blob %s: got %d bytes, want %d", key, n, size)
	}
	if _, err := s.client.PutObject(ctx, s.bucket, s.prefix+key, body, n, minio.PutObjectOptions{ContentType: "application/octet-stream"}); err != nil {
		return fmt.Errorf("put blob %s: %w", key, err)
	}
	return nil
}

type seekable interface {
	io.ReadSeeker
	io.ReaderAt
}

// measure returns the rest of r and its length. minio-go stops reading at the
// size it is told, so a longer input would be cut off silently, and it can only
// retry a body that seeks. Anything else goes through a temporary file.
func measure(ctx context.Context, r io.Reader) (body io.Reader, n int64, cleanup func(), err error) {
	if s, ok := r.(seekable); ok {
		if at, err := s.Seek(0, io.SeekCurrent); err == nil {
			end, err := s.Seek(0, io.SeekEnd)
			if err != nil {
				return nil, 0, nil, err
			}
			if _, err := s.Seek(at, io.SeekStart); err != nil {
				return nil, 0, nil, err
			}
			return s, end - at, func() {}, nil
		}
	}
	f, err := os.CreateTemp("", "bento-upload-*")
	if err != nil {
		return nil, 0, nil, err
	}
	cleanup = func() {
		f.Close()
		os.Remove(f.Name())
	}
	n, err = io.Copy(f, contextReader{ctx, r})
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		cleanup()
		return nil, 0, nil, err
	}
	return f, n, cleanup, nil
}

func (s *s3Store) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	// The Core call is one request. Client.GetObject sends a second one when the
	// first byte is read, which fails if the blob was replaced in between.
	body, _, _, err := minio.Core{Client: s.client}.GetObject(ctx, s.bucket, s.prefix+key, minio.GetObjectOptions{})
	if err != nil {
		// A missing bucket has a different code and must not look like a missing blob.
		if minio.ToErrorResponse(err).Code == minio.NoSuchKey {
			return nil, notFound(key)
		}
		return nil, fmt.Errorf("get blob %s: %w", key, err)
	}
	return body, nil
}

func (s *s3Store) List(ctx context.Context, prefix string) ([]core.BlobInfo, error) {
	ctx, cancel := context.WithCancel(ctx) // ends the lister when an error stops the loop
	defer cancel()
	out := []core.BlobInfo{}
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: s.prefix + prefix, Recursive: true}) {
		if obj.Err != nil {
			return nil, fmt.Errorf("list blobs: %w", obj.Err)
		}
		if strings.HasSuffix(obj.Key, "/") { // folder markers that web consoles create
			continue
		}
		out = append(out, core.BlobInfo{Key: strings.TrimPrefix(obj.Key, s.prefix), Size: obj.Size, ModTime: obj.LastModified})
	}
	if err := ctx.Err(); err != nil { // the channel also closes on a cancelled context
		return nil, fmt.Errorf("list blobs: %w", err)
	}
	sortByKey(out)
	return out, nil
}

func (s *s3Store) Delete(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if err := s.client.RemoveObject(ctx, s.bucket, s.prefix+key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("delete blob %s: %w", key, err)
	}
	return nil
}
