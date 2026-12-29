package engine

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kopia/kopia/repo/blob"

	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/sftptest"
)

// packsOnDisk reads the packs of a repository in a directory, by blob ID.
func packsOnDisk(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		id, whole := strings.CutSuffix(strings.ReplaceAll(rel, string(filepath.Separator), ""), ".f")
		if !whole || !isPack(blob.ID(id)) {
			return nil
		}
		b, err := os.ReadFile(p)
		out[id] = b
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// takeAll reads the whole waiting batch in small parts and acknowledges it.
func takeAll(t *testing.T, e *Engine, repoID string) []PackRecord {
	t.Helper()
	var all []PackRecord
	for offset := int64(0); ; {
		batch, recs, next, err := e.TakePackRecords(repoID, offset, 2)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, recs...)
		if next == 0 {
			if batch != "" {
				if err := e.AckPackRecords(repoID, batch); err != nil {
					t.Fatal(err)
				}
			}
			return all
		}
		offset = next
	}
}

func checkRecord(t *testing.T, r PackRecord, stored []byte) {
	t.Helper()
	sha, md := sha256.Sum256(stored), md5.Sum(stored)
	if r.Deleted || r.Size != int64(len(stored)) || !bytes.Equal(r.SHA256, sha[:]) || !bytes.Equal(r.MD5, md[:]) || r.At.IsZero() {
		t.Errorf("the record of %s does not match the stored file: %+v", r.ID, r)
	}
}

func randomFile(t *testing.T, path string, size int) {
	t.Helper()
	b := make([]byte, size)
	rand.Read(b)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBackupNotesEveryPack(t *testing.T) {
	ctx := context.Background()
	port, keyFile := sftptest.Start(t)
	for _, tc := range []struct {
		name string
		cfg  func(dir string) repocfg.Config
	}{
		{"plain", fsConfig},
		{"ecc", func(dir string) repocfg.Config { c := fsConfig(dir); c.ECC = true; return c }},
		{"sftp", func(dir string) repocfg.Config {
			return repocfg.Config{Kind: repocfg.KindSFTP, ECC: true,
				SFTP: &repocfg.SFTP{Host: "127.0.0.1", Port: port, User: "u", Path: dir, KeyFile: keyFile}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, src := filepath.Join(t.TempDir(), "repo"), t.TempDir()
			e, r := newEngine(t, "host-a"), Repo{ID: "r", Password: "pw", Config: tc.cfg(dir)}
			res, err := e.Init(ctx, r)
			if err != nil {
				t.Fatal(err)
			}
			if r.Config.SFTP != nil {
				r.Config.SFTP.KnownHosts = res.KnownHosts
			}
			got := map[string]PackRecord{}
			for i := range 2 {
				randomFile(t, filepath.Join(src, "f"+string(rune('0'+i))), 25<<20)
				b, err := e.Backup(ctx, r, []string{src}, nil, Retention{Latest: 5})
				if err != nil || b[0].Err != nil {
					t.Fatalf("%+v %v", b, err)
				}
				if ran, _, err := e.Maintain(ctx, r); err != nil || !ran {
					t.Fatalf("maintenance: %v %v", ran, err)
				}
				for _, p := range takeAll(t, e, "r") {
					if p.Deleted {
						delete(got, p.ID)
					} else {
						got[p.ID] = p
					}
				}
			}
			stored := packsOnDisk(t, dir)
			if len(stored) < 3 || len(got) != len(stored) {
				t.Fatalf("%d packs noted, %d stored", len(got), len(stored))
			}
			for id, b := range stored {
				checkRecord(t, got[id], b)
			}
			if again := takeAll(t, e, "r"); len(again) != 0 {
				t.Errorf("%d notes after the last were acknowledged", len(again))
			}
		})
	}
}

func TestOverlappingBackupsNoteEveryPack(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "repo")
	e, r := newEngine(t, "host-a"), Repo{ID: "r", Password: "pw", Config: fsConfig(dir)}
	if _, err := e.Init(ctx, r); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		src := t.TempDir()
		randomFile(t, filepath.Join(src, "f"), 25<<20)
		wg.Go(func() {
			if b, err := e.Backup(ctx, r, []string{src}, nil, keepOne); err != nil || b[0].Err != nil {
				t.Errorf("%+v %v", b, err)
			}
		})
	}
	wg.Wait()
	stored, recs := packsOnDisk(t, dir), takeAll(t, e, "r")
	if len(recs) != len(stored) {
		t.Fatalf("%d packs noted, %d stored", len(recs), len(stored))
	}
	for _, p := range recs {
		checkRecord(t, p, stored[p.ID])
	}
}

func TestCancelledBackupKeepsItsNotes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir, src := filepath.Join(t.TempDir(), "repo"), t.TempDir()
	e, r := newEngine(t, "host-a"), Repo{ID: "r", Password: "pw", Config: fsConfig(dir)}
	if _, err := e.Init(ctx, r); err != nil {
		t.Fatal(err)
	}
	takeAll(t, e, "r")
	randomFile(t, filepath.Join(src, "f"), 300<<20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.Backup(ctx, r, []string{src}, nil, keepOne) // cancelled: only its notes matter
	}()
	notes := filepath.Join(e.dir, packRecordsDir, "r"+notesSuffix)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(notes); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing was uploaded")
		}
	}
	cancel()
	<-done
	stored, recs := packsOnDisk(t, dir), takeAll(t, e, "r")
	if len(recs) == 0 {
		t.Fatal("the cancelled backup's notes are gone")
	}
	for _, p := range recs {
		checkRecord(t, p, stored[p.ID])
	}
}

func TestUnwritableNotesDoNotFailABackup(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "f"), "data")
	e, r := newEngine(t, "host-a"), Repo{ID: "r", Password: "pw", Config: fsConfig(filepath.Join(t.TempDir(), "repo"))}
	writeFile(t, filepath.Join(e.dir, packRecordsDir), "a file where the directory should be")
	if _, err := e.Init(ctx, r); err != nil {
		t.Fatal(err)
	}
	if b, err := e.Backup(ctx, r, []string{src}, nil, keepOne); err != nil || b[0].Err != nil {
		t.Fatalf("%+v %v", b, err)
	}
	if _, _, _, err := e.TakePackRecords("r", 0, 10); err == nil {
		t.Error("the notes that could not be written were reported as none")
	}
}

type fakeStorage struct {
	blob.Storage
	err error
}

func (f fakeStorage) PutBlob(context.Context, blob.ID, blob.Bytes, blob.PutOptions) error {
	return f.err
}
func (f fakeStorage) DeleteBlob(context.Context, blob.ID) error { return f.err }

type fakeBytes string

func (b fakeBytes) Length() int { return len(b) }
func (b fakeBytes) WriteTo(w io.Writer) (int64, error) {
	n, err := io.WriteString(w, string(b))
	return int64(n), err
}
func (b fakeBytes) Reader() io.ReadSeekCloser { return nil } // not used here

func TestOnlyPacksThatWereStoredAreNoted(t *testing.T) {
	ctx := context.Background()
	e := newEngine(t, "host-a")
	data := func() blob.Bytes { return fakeBytes("stored data") }
	st := func(err error) *recordingStorage {
		return &recordingStorage{Storage: fakeStorage{err: err}, rec: &packRecorder{e: e, repoID: "r"}}
	}
	broken := errors.New("connection lost")
	if err := st(broken).PutBlob(ctx, "p1", data(), blob.PutOptions{}); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	if err := st(broken).DeleteBlob(ctx, "p1"); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	for _, id := range []blob.ID{"p2", "q3", "xn0_1", "kopia.repository"} {
		if err := st(nil).PutBlob(ctx, id, data(), blob.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []blob.ID{"p2", "xn0_1"} {
		if err := st(nil).DeleteBlob(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	recs := takeAll(t, e, "r")
	if len(recs) != 3 || recs[0].ID != "p2" || recs[1].ID != "q3" || recs[2].ID != "p2" || !recs[2].Deleted {
		t.Fatalf("%+v", recs)
	}
	checkRecord(t, recs[1], []byte("stored data"))
}

func TestPackNotesStayUntilAcknowledged(t *testing.T) {
	e := newEngine(t, "host-a")
	add := func(id string) {
		t.Helper()
		if err := e.appendPackRecord("r", PackRecord{ID: id, Size: 1, At: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if batch, recs, _, err := e.TakePackRecords("r", 0, 10); err != nil || batch != "" || len(recs) != 0 {
		t.Fatalf("%q %v %v", batch, recs, err)
	}
	add("p1")
	// A line cut short by a crash spoils only itself.
	notes := filepath.Join(e.dir, packRecordsDir, "r"+notesSuffix)
	b, err := os.ReadFile(notes)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notes, append(b, "\n{\"id\":\"pto"...), 0o600); err != nil {
		t.Fatal(err)
	}
	add("p2")

	first, recs, next, err := e.TakePackRecords("r", 0, 10)
	if err != nil || len(recs) != 2 || recs[0].ID != "p1" || recs[1].ID != "p2" || next != 0 {
		t.Fatalf("%+v %d %v", recs, next, err)
	}
	// Not acknowledged: the same batch again, without what came later.
	add("p3")
	if batch, recs, _, err := e.TakePackRecords("r", 0, 10); err != nil || batch != first || len(recs) != 2 {
		t.Fatalf("%q %+v %v", batch, recs, err)
	}
	if err := e.AckPackRecords("r", "r.batch-other"); err == nil {
		t.Error("an unknown batch was acknowledged")
	}
	if err := e.AckPackRecords("r", first); err != nil {
		t.Fatal(err)
	}
	if recs := takeAll(t, e, "r"); len(recs) != 1 || recs[0].ID != "p3" {
		t.Fatalf("%+v", recs)
	}
	if err := e.appendPackRecord("../../outside", PackRecord{ID: "p"}); err == nil {
		t.Error("a repository ID led outside the engine's directory")
	}
	add("p4")
	e.dropPackRecords("r")
	if recs := takeAll(t, e, "r"); len(recs) != 0 {
		t.Errorf("notes of a wiped repository are left: %+v", recs)
	}
}
