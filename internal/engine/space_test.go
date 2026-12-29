package engine

import (
	"context"
	"path/filepath"
	"testing"

	pkgsftp "github.com/pkg/sftp"

	"github.com/voidgrid/voidgrid-backup/internal/fsusage"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/sftptest"
)

func TestStorageSpace(t *testing.T) {
	ctx := context.Background()
	e, err := New(t.TempDir(), "host")
	if err != nil {
		t.Fatal(err)
	}
	ask := func(port int, key, path string) (int64, int64, error) {
		known, _ := FetchHostKey(ctx, "127.0.0.1", port) // fails below, where nobody listens
		return e.StorageSpace(ctx, Repo{ID: "r", Config: repocfg.Config{Kind: repocfg.KindSFTP,
			SFTP: &repocfg.SFTP{Host: "127.0.0.1", Port: port, User: "u", Path: path, KeyFile: key, KnownHosts: known}}})
	}
	// The two block sizes differ on ZFS, for example, and some space is kept
	// for the administrator.
	port, key := sftptest.StartSpace(t, &pkgsftp.StatVFS{Bsize: 131072, Frsize: 512, Blocks: 1000, Bfree: 500, Bavail: 400})
	if total, avail, err := ask(port, key, "/"); err != nil || total != 512_000 || avail != 204_800 {
		t.Errorf("%d %d %v", total, avail, err)
	}
	port, key = sftptest.StartSpace(t, nil)
	if total, avail, err := ask(port, key, "/"); err != nil || total != 0 || avail != 0 {
		t.Errorf("a server that does not say: %d %d %v", total, avail, err)
	}
	dir := t.TempDir()
	port, key = sftptest.Start(t)
	total, avail, err := ask(port, key, dir)
	u, uerr := fsusage.Measure(ctx, dir, false, fsusage.Limits{})
	if err != nil || uerr != nil || total != u.FSTotal || avail <= 0 {
		t.Errorf("%d %d %v, the disk has %+v %v", total, avail, err, u, uerr)
	}
	if _, _, err := ask(port, key, filepath.Join(dir, "gone")); err == nil {
		t.Error("a path that is not there has a size")
	}
	if _, _, err := ask(1, key, dir); err == nil {
		t.Error("a server that is not there has a size")
	}
}
