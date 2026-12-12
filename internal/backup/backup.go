// Package backup stores compressed dumps on local disk and, optionally, in
// an S3-compatible bucket.
package backup

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/mythicalltd/feathernest/internal/config"
)

// Store writes and reads backup archives.
type Store struct {
	dir   string
	level int
	s3cfg config.S3Config
	s3    *minio.Client
}

// New creates a backup store.
func New(cfg *config.Configuration) (*Store, error) {
	if err := os.MkdirAll(cfg.System.BackupDirectory, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: cfg.System.BackupDirectory, level: cfg.Backups.CompressionLevel, s3cfg: cfg.Backups.S3}
	if cfg.Backups.S3.Enabled {
		c, err := minio.New(cfg.Backups.S3.Endpoint, &minio.Options{
			Creds:  credentials.NewStaticV4(cfg.Backups.S3.AccessKey, cfg.Backups.S3.SecretKey, ""),
			Secure: cfg.Backups.S3.UseSSL,
			Region: cfg.Backups.S3.Region,
		})
		if err != nil {
			return nil, fmt.Errorf("s3 client: %w", err)
		}
		s.s3 = c
	}
	return s, nil
}

// RemoteEnabled reports whether backups are copied to S3.
func (s *Store) RemoteEnabled() bool { return s.s3 != nil }

// Path is the local file for a backup.
func (s *Store) Path(instanceID, backupID, ext string) string {
	return filepath.Join(s.dir, instanceID, backupID+"."+ext)
}

func (s *Store) key(instanceID, backupID, ext string) string {
	return path.Join(strings.Trim(s.s3cfg.Prefix, "/"), instanceID, backupID+"."+ext)
}

// Result describes a written backup.
type Result struct {
	Size     int64
	Checksum string
	Location string
}

// Write compresses everything produce writes into a new local archive,
// uploads it when S3 is enabled and returns its size and SHA-256.
func (s *Store) Write(ctx context.Context, instanceID, backupID, ext string, produce func(io.Writer) error) (*Result, error) {
	p := s.Path(instanceID, backupID, ext)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	tmp := p + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	hash := sha256.New()
	counter := &countingWriter{}
	gz, err := gzip.NewWriterLevel(io.MultiWriter(f, hash, counter), s.level)
	if err != nil {
		f.Close()
		return nil, err
	}
	perr := produce(gz)
	cerr := gz.Close()
	ferr := f.Close()
	if err := errors.Join(perr, cerr, ferr); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	if counter.n < 32 {
		os.Remove(tmp)
		return nil, errors.New("the dump was empty")
	}
	if err := os.Rename(tmp, p); err != nil {
		return nil, err
	}
	res := &Result{Size: counter.n, Checksum: hex.EncodeToString(hash.Sum(nil)), Location: "local"}
	if s.s3 != nil {
		if err := s.upload(ctx, p, s.key(instanceID, backupID, ext), res.Size); err != nil {
			return res, fmt.Errorf("backup kept locally, S3 upload failed: %w", err)
		}
		res.Location = "s3"
		if s.s3cfg.KeepLocal {
			res.Location = "both"
		} else {
			_ = os.Remove(p)
		}
	}
	return res, nil
}

func (s *Store) upload(ctx context.Context, file, key string, size int64) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = s.s3.PutObject(ctx, s.s3cfg.Bucket, key, f, size, minio.PutObjectOptions{ContentType: "application/gzip"})
	return err
}

// Open returns a reader of the decompressed backup, from local disk when
// present and from S3 otherwise. When checksum is set it is verified as the
// stream is read; a mismatch surfaces as an error from Read at EOF.
func (s *Store) Open(ctx context.Context, instanceID, backupID, ext, checksum string) (io.ReadCloser, error) {
	var raw io.ReadCloser
	p := s.Path(instanceID, backupID, ext)
	if f, err := os.Open(p); err == nil {
		raw = f
	} else if errors.Is(err, fs.ErrNotExist) && s.s3 != nil {
		obj, err := s.s3.GetObject(ctx, s.s3cfg.Bucket, s.key(instanceID, backupID, ext), minio.GetObjectOptions{})
		if err != nil {
			return nil, err
		}
		raw = obj
	} else {
		return nil, fmt.Errorf("backup file not found: %w", err)
	}
	return Decompress(raw, checksum)
}

// Decompress wraps a gzip stream, verifying its SHA-256 when checksum is set.
func Decompress(raw io.ReadCloser, checksum string) (io.ReadCloser, error) {
	hash := sha256.New()
	tee := io.TeeReader(raw, hash)
	gz, err := gzip.NewReader(tee)
	if err != nil {
		raw.Close()
		return nil, fmt.Errorf("the backup is not a gzip archive: %w", err)
	}
	return &verifyingReader{gz: gz, raw: raw, rest: tee, hash: func() string { return hex.EncodeToString(hash.Sum(nil)) }, want: checksum}, nil
}

// VerifyLocal hashes a local archive and compares it to checksum. It returns
// nil when the file is not local (S3 streams are verified while reading).
func (s *Store) VerifyLocal(instanceID, backupID, ext, checksum string) error {
	if checksum == "" {
		return nil
	}
	f, err := os.Open(s.Path(instanceID, backupID, ext))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != checksum {
		return fmt.Errorf("backup checksum mismatch: expected %s, got %s", checksum, got)
	}
	return nil
}

// Delete removes a backup everywhere it is stored.
func (s *Store) Delete(ctx context.Context, instanceID, backupID, ext string) error {
	err := os.Remove(s.Path(instanceID, backupID, ext))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if s.s3 != nil {
		if err := s.s3.RemoveObject(ctx, s.s3cfg.Bucket, s.key(instanceID, backupID, ext), minio.RemoveObjectOptions{}); err != nil {
			return err
		}
	}
	return nil
}

// DeleteAll removes every local backup of an instance and its S3 objects.
func (s *Store) DeleteAll(ctx context.Context, instanceID string) error {
	if err := os.RemoveAll(filepath.Join(s.dir, instanceID)); err != nil {
		return err
	}
	if s.s3 != nil {
		prefix := path.Join(strings.Trim(s.s3cfg.Prefix, "/"), instanceID) + "/"
		for obj := range s.s3.ListObjects(ctx, s.s3cfg.Bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
			if obj.Err != nil {
				return obj.Err
			}
			if err := s.s3.RemoveObject(ctx, s.s3cfg.Bucket, obj.Key, minio.RemoveObjectOptions{}); err != nil {
				return err
			}
		}
	}
	return nil
}

type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

type verifyingReader struct {
	gz   *gzip.Reader
	raw  io.ReadCloser
	rest io.Reader
	hash func() string
	want string
}

func (v *verifyingReader) Read(p []byte) (int, error) {
	n, err := v.gz.Read(p)
	if errors.Is(err, io.EOF) && v.want != "" {
		// Drain anything after the gzip trailer so the hash covers the file.
		_, _ = io.Copy(io.Discard, v.rest)
		if got := v.hash(); got != v.want {
			return n, fmt.Errorf("backup checksum mismatch: expected %s, got %s", v.want, got)
		}
	}
	return n, err
}

func (v *verifyingReader) Close() error {
	return errors.Join(v.gz.Close(), v.raw.Close())
}
