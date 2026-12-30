package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/s3"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/minio/minio-go/v7"

	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// classFile is the file beside a repository on S3 that tells Kopia which
// storage class to upload which kind of file to.
const classFile blob.ID = s3.ConfigName

// maintenanceDelays are the safety delays of every maintenance. Tests shorten
// them.
var maintenanceDelays = maintenance.SafetyFull

// never is an age no data reaches.
const never = 100 * 365 * 24 * time.Hour

// classReader is a storage, or a repository's view of it.
type classReader interface {
	GetBlob(ctx context.Context, id blob.ID, offset, length int64, output blob.OutputBuffer) error
}

// dataClass reads which class the data packs of a repository go to, "" for
// Standard. exists says whether there is a class file at all.
func dataClass(ctx context.Context, st classReader) (class string, exists bool, err error) {
	var buf memBuffer
	if err := st.GetBlob(ctx, classFile, 0, -1, &buf); errors.Is(err, blob.ErrBlobNotFound) {
		return "", false, nil
	} else if err != nil {
		return "", false, fmt.Errorf("read %s: %w", classFile, err)
	}
	var cfg s3.StorageConfig
	if err := cfg.Load(&buf.Buffer); err != nil {
		return "", true, fmt.Errorf("read %s: %w", classFile, err)
	}
	for _, o := range cfg.BlobOptions { // the first that fits counts, as in Kopia
		if strings.HasPrefix(string(content.PackBlobIDPrefixRegular), string(o.Prefix)) {
			return repocfg.CleanClass(o.StorageClass), true, nil
		}
	}
	return "", true, nil
}

// memBuffer is a blob.OutputBuffer in memory.
type memBuffer struct{ bytes.Buffer }

func (b *memBuffer) Length() int { return b.Len() }

// blobBytes is a blob.Bytes in memory.
type blobBytes struct{ b []byte }

func (b blobBytes) Length() int { return len(b.b) }

func (b blobBytes) WriteTo(w io.Writer) (int64, error) {
	n, err := w.Write(b.b)
	return int64(n), err
}

func (b blobBytes) Reader() io.ReadSeekCloser {
	return struct {
		io.ReadSeeker
		io.Closer
	}{bytes.NewReader(b.b), io.NopCloser(nil)}
}

// maintenanceSafety is how careful maintenance is. When the data packs are in
// a class of their own it never rewrites them to fill up small ones: that would
// pay for reading them back, and for deleting them early. The storage says
// whether there is a class; the settings count too, in case its file was deleted.
func maintenanceSafety(ctx context.Context, rep repo.DirectRepository, c repocfg.Config) (maintenance.SafetyParameters, error) {
	safety := maintenanceDelays
	if c.Kind != repocfg.KindS3 {
		return safety, nil
	}
	class, _, err := dataClass(ctx, rep.BlobReader())
	if class != "" || c.DataClass() != "" {
		safety.RewriteMinAge = never
	}
	return safety, err
}

// prepareClass makes a new S3 repository use the chosen class. It returns the
// class the data packs will have, whether a repository is there already, which
// keeps its own, and how to undo what was written if creating it fails.
func prepareClass(ctx context.Context, st blob.Storage, c repocfg.S3) (class string, there bool, undo func(), err error) {
	undo = func() {}
	switch _, err := st.GetMetadata(ctx, format.KopiaRepositoryBlobID); {
	case err == nil:
		there = true
	case !errors.Is(err, blob.ErrBlobNotFound):
		return "", false, undo, fmt.Errorf("look for a repository: %w", err)
	}
	class, exists, err := dataClass(ctx, st)
	if err != nil {
		return "", there, undo, err
	}
	if err := repocfg.CheckInstant(class); err != nil {
		return "", there, undo, err
	}
	want := repocfg.CleanClass(c.DataClass)
	switch {
	case there:
		return class, true, undo, nil
	case exists && class != want:
		return "", false, undo, fmt.Errorf("there is a file %s at this location already, which puts data in the class %s; choose that class, or remove the file if nothing uses it",
			classFile, className(class))
	case want == "" || exists:
		return want, false, undo, nil
	}
	if err := repocfg.CheckInstant(want); err != nil {
		return "", false, undo, err
	}
	if err := tryClass(ctx, c, want); err != nil {
		return "", false, undo, err
	}
	var buf bytes.Buffer
	cfg := s3.StorageConfig{BlobOptions: []s3.PrefixAndStorageClass{{Prefix: content.PackBlobIDPrefixRegular, StorageClass: want}}}
	if err := cfg.Save(&buf); err != nil {
		return "", false, undo, err
	}
	undo = func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := st.DeleteBlob(ctx, classFile); err != nil {
			slog.Warn("remove the storage class file of a repository that was not created", "err", err)
		}
	}
	if err := st.PutBlob(ctx, classFile, blobBytes{buf.Bytes()}, blob.PutOptions{}); err != nil {
		undo() // it may have arrived
		return "", false, func() {}, fmt.Errorf("write %s: %w", classFile, err)
	}
	return want, false, undo, nil
}

func className(class string) string {
	if class == "" {
		return "STANDARD"
	}
	return class
}

// tryClass uploads a small file in a class and looks where it ended up. Some
// providers ignore a class they do not have, which would only show on the bill.
// Then it is read back: a class that does not allow that at once is no use for
// a restore, whatever its name is.
func tryClass(ctx context.Context, c repocfg.S3, class string) (err error) {
	cli, err := s3Client(c)
	if err != nil {
		return err
	}
	key := c.Prefix + ".voidgrid-class-test-" + strings.ToLower(rand.Text())
	body := []byte("voidgrid-backup: tests a storage class, can be deleted")
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if rerr := cli.RemoveObject(ctx, c.Bucket, key, minio.RemoveObjectOptions{}); rerr != nil && err == nil {
			err = fmt.Errorf("remove the test file %s: %w", key, rerr)
		}
	}()
	trafficFrom(ctx).add(int64(len(body)), 2, 2)
	if _, err := cli.PutObject(ctx, c.Bucket, key, bytes.NewReader(body), int64(len(body)),
		minio.PutObjectOptions{StorageClass: class, DisableMultipart: true, SendContentMd5: true}); err != nil {
		return fmt.Errorf("the storage refused a test file in the class %s: %w", class, err)
	}
	info, err := cli.StatObject(ctx, c.Bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return fmt.Errorf("look at the test file: %w", err)
	}
	got := info.Metadata.Get("X-Amz-Storage-Class")
	if got == "" {
		for o := range cli.ListObjects(ctx, c.Bucket, minio.ListObjectsOptions{Prefix: key, Recursive: true}) {
			if o.Err != nil {
				return fmt.Errorf("look at the test file: %w", o.Err)
			}
			got = o.StorageClass
		}
	}
	switch got {
	case class:
		return readBack(ctx, cli, c.Bucket, key, class, body)
	case "":
		return fmt.Errorf("the storage does not say which class a file is in, so it probably ignores the class %s; choose Standard", class)
	}
	return fmt.Errorf("the storage put a test file in the class %s instead of %s; choose Standard, or a class it has", got, class)
}

// readBack downloads the test file and compares it.
func readBack(ctx context.Context, cli *minio.Client, bucket, key, class string, want []byte) error {
	var got []byte
	o, err := cli.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err == nil {
		defer tidy.Close(o)
		got, err = io.ReadAll(io.LimitReader(o, int64(len(want))+1))
	}
	switch {
	case minio.ToErrorResponse(err).Code == "InvalidObjectState":
		return repocfg.Archive(class)
	case err != nil:
		return fmt.Errorf("read a test file in the class %s back: %w", class, err)
	case !bytes.Equal(got, want):
		return fmt.Errorf("a test file in the class %s came back different", class)
	}
	return nil
}
