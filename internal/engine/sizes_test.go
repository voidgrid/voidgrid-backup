package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/kopia/kopia/repo/splitter"

	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

func sizedRepo(dir string, chunk, pack int) Repo {
	return Repo{ID: "r", Password: "pw", Config: repocfg.Config{Kind: repocfg.KindFilesystem, ECC: true,
		Filesystem: &repocfg.Filesystem{Path: dir}, ChunkKiB: chunk, PackMiB: pack}}
}

func TestEveryOfferedChunkSizeHasASplitter(t *testing.T) {
	for _, kib := range repocfg.ChunkSizes {
		if splitter.GetFactory(splitterName(kib)) == nil {
			t.Errorf("Kopia has no splitter %s", splitterName(kib))
		}
	}
}

func TestInitDefaultSizes(t *testing.T) {
	res, err := newEngine(t, "host-a").Init(context.Background(), sizedRepo(filepath.Join(t.TempDir(), "repo"), 0, 0))
	if err != nil || !res.Created || res.ChunkKiB != 4096 || res.PackMiB != 20 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestInitChosenSizes(t *testing.T) {
	ctx := context.Background()
	e, dir := newEngine(t, "host-a"), filepath.Join(t.TempDir(), "repo")
	r := sizedRepo(dir, 512, 40)
	res, err := e.Init(ctx, r)
	if err != nil || !res.Created || res.ChunkKiB != 512 || res.PackMiB != 40 {
		t.Fatalf("create: %+v %v", res, err)
	}

	// It works like any other: back up, verify everything, restore.
	src, out := t.TempDir(), filepath.Join(t.TempDir(), "out")
	data := make([]byte, 5<<20)
	rand.Read(data)
	if err := os.WriteFile(filepath.Join(src, "f.bin"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := e.Backup(ctx, r, []string{src}, nil, keepOne)
	if err != nil || b[0].Err != nil {
		t.Fatalf("backup: %+v %v", b, err)
	}
	if chk, err := e.Check(ctx, r, CheckOptions{VerifyPercent: 100}); err != nil || !chk.OK() || chk.PacksRead == 0 {
		t.Fatalf("check: %+v %v", chk, err)
	}
	if _, err := e.Restore(ctx, r, b[0].SnapshotID, "", out, false); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(out, "f.bin")); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the restored file differs: %v", err)
	}

	// Connecting with another choice reports what the repository really has.
	res, err = newEngine(t, "host-b").Init(ctx, sizedRepo(dir, 4096, 20))
	if err != nil || res.Created || res.ChunkKiB != 512 || res.PackMiB != 40 {
		t.Fatalf("connect: %+v %v", res, err)
	}
}
