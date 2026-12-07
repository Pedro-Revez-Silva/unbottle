package storage

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Store holds media objects. S3 is the normal backend; Dir keeps objects on the local
// filesystem for tiny self-hosted setups and tests.
type Store interface {
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
	PutFile(ctx context.Context, key, file, contentType string) error
	GetFile(ctx context.Context, key, file string) error
	// Open returns a seekable object, so http.ServeContent can serve Range requests for video seeking.
	Open(ctx context.Context, key string) (Object, Info, error)
	Stat(ctx context.Context, key string) (Info, error)
}

type Object interface {
	io.ReadSeekCloser
}

// Pinger is implemented by stores that can check they're reachable, for /readyz.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Deleter is implemented by stores that can remove objects after failed or deleted uploads.
type Deleter interface {
	Delete(ctx context.Context, key string) error
}

type Info struct {
	Size         int64
	LastModified time.Time
}

// S3 is any S3-compatible object store (MinIO, Garage, SeaweedFS, R2, AWS S3).
type S3 struct {
	c      *minio.Client
	bucket string
}

type Config struct {
	Endpoint  string // host:port
	AccessKey string
	SecretKey string
	Bucket    string
	Region    string
	UseSSL    bool
}

func New(ctx context.Context, cfg Config) (*S3, error) {
	c, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: cfg.UseSSL,
		Region: cfg.Region,
	})
	if err != nil {
		return nil, err
	}
	ok, err := c.BucketExists(ctx, cfg.Bucket)
	if err != nil {
		return nil, fmt.Errorf("s3 %s: %w", cfg.Endpoint, err)
	}
	if !ok {
		if err := c.MakeBucket(ctx, cfg.Bucket, minio.MakeBucketOptions{Region: cfg.Region}); err != nil {
			return nil, fmt.Errorf("create bucket: %w", err)
		}
	}
	return &S3{c: c, bucket: cfg.Bucket}, nil
}

func (s *S3) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	_, err := s.c.PutObject(ctx, s.bucket, key, r, size, minio.PutObjectOptions{ContentType: contentType})
	return err
}

func (s *S3) PutFile(ctx context.Context, key, file, contentType string) error {
	_, err := s.c.FPutObject(ctx, s.bucket, key, file, minio.PutObjectOptions{ContentType: contentType})
	return err
}

func (s *S3) GetFile(ctx context.Context, key, file string) error {
	return s.c.FGetObject(ctx, s.bucket, key, file, minio.GetObjectOptions{})
}

func (s *S3) Open(ctx context.Context, key string) (Object, Info, error) {
	obj, err := s.c.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, Info{}, err
	}
	info, err := obj.Stat()
	if err != nil {
		obj.Close()
		return nil, Info{}, err
	}
	return obj, Info{Size: info.Size, LastModified: info.LastModified}, nil
}

func (s *S3) Stat(ctx context.Context, key string) (Info, error) {
	info, err := s.c.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return Info{}, err
	}
	return Info{Size: info.Size, LastModified: info.LastModified}, nil
}

func (s *S3) Ping(ctx context.Context) error {
	ok, err := s.c.BucketExists(ctx, s.bucket)
	if err == nil && !ok {
		err = fmt.Errorf("bucket %q does not exist", s.bucket)
	}
	return err
}

func (s *S3) Delete(ctx context.Context, key string) error {
	return s.c.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
}
