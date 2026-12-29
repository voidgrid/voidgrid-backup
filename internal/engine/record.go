package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/blob/s3"
	"github.com/kopia/kopia/repo/blob/sftp"

	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// A pack is a file on the storage that holds many pieces of backed up data.
// The engine notes the checksums of every pack it writes, taken from the bytes
// it sends, so that a later check can tell whether the storage still has the
// same. The notes wait in a file per repository until the server has them:
// TakePackRecords hands out a batch and AckPackRecords drops it.

// PackRecord is one pack written to a repository, or deleted from it.
type PackRecord struct {
	ID      string    `json:"id"`
	Deleted bool      `json:"deleted,omitempty"` // the rest is then empty, except At
	Size    int64     `json:"size,omitempty"`
	SHA256  []byte    `json:"sha256,omitempty"`
	MD5     []byte    `json:"md5,omitempty"`
	At      time.Time `json:"at"`
}

const (
	packRecordsDir = "pack-records"
	notesSuffix    = ".notes" // being written
	batchInfix     = ".batch-"
)

// Kopia opens a repository's storage by its type's name. Registering a type
// again replaces it, so these take the place of Kopia's own: the same storage,
// wrapped when the context carries a recorder.
func init() {
	registerRecorded("sftp", sftp.New)
	registerRecorded("s3", s3.New)
	registerRecorded("filesystem", filesystem.New)
}

func registerRecorded[T any](kind string, open func(context.Context, *T, bool) (blob.Storage, error)) {
	var none T
	blob.AddSupportedStorage(kind, none, func(ctx context.Context, opt *T, create bool) (blob.Storage, error) {
		st, err := open(ctx, opt, create)
		if err != nil {
			return nil, err
		}
		st = counted(ctx, st)
		if rec, ok := ctx.Value(recorderKey{}).(*packRecorder); ok {
			return &recordingStorage{Storage: st, rec: rec}, nil
		}
		if reads, ok := ctx.Value(packReadsKey{}).(*packReads); ok {
			return &readHashingStorage{Storage: st, reads: reads}, nil
		}
		return st, nil
	})
}

type recorderKey struct{}

// recordPacks makes storage opened with the returned context note its packs
// for the repository. A read-only engine writes none.
func (e *Engine) recordPacks(ctx context.Context, repoID string) context.Context {
	if e.readOnly {
		return ctx
	}
	return context.WithValue(ctx, recorderKey{}, &packRecorder{e: e, repoID: repoID})
}

// recordingStorage notes the packs written to and deleted from a storage. It is
// below Kopia's encryption and error correction: it sees what is stored.
type recordingStorage struct {
	blob.Storage
	rec *packRecorder
}

// packReads collects the checksums of packs that were read whole.
type packReads struct {
	mu   sync.Mutex
	sums map[string]PackSum
}

type packReadsKey struct{}

// in makes storage opened with the returned context collect into p.
func (p *packReads) in(ctx context.Context) context.Context {
	return context.WithValue(ctx, packReadsKey{}, p)
}

func (p *packReads) get(id string) (PackSum, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.sums[id]
	return s, ok
}

// readHashingStorage hashes the packs read from a storage, as they are stored:
// before error correction, which would hide damage it can undo.
type readHashingStorage struct {
	blob.Storage
	reads *packReads
}

func (s *readHashingStorage) GetBlob(ctx context.Context, id blob.ID, offset, length int64, output blob.OutputBuffer) error {
	if !isPack(id) || offset != 0 || length >= 0 {
		return s.Storage.GetBlob(ctx, id, offset, length, output)
	}
	sink := newPackSink()
	if err := s.Storage.GetBlob(ctx, id, offset, length, teeBuffer{output, sink}); err != nil {
		return err
	}
	s.reads.mu.Lock()
	defer s.reads.mu.Unlock()
	if s.reads.sums == nil {
		s.reads.sums = map[string]PackSum{}
	}
	s.reads.sums[string(id)] = sink.sum(string(id))
	return nil
}

// teeBuffer passes what is written to an output buffer to a sink too.
type teeBuffer struct {
	blob.OutputBuffer
	sink *packSink
}

func (t teeBuffer) Write(b []byte) (int, error) {
	n, err := t.OutputBuffer.Write(b)
	_, _ = t.sink.Write(b[:n]) // a hash never fails
	return n, err
}

func (t teeBuffer) Reset() {
	t.OutputBuffer.Reset()
	t.sink.Reset()
}

func isPack(id blob.ID) bool {
	return strings.HasPrefix(string(id), "p") || strings.HasPrefix(string(id), "q")
}

func (s *recordingStorage) PutBlob(ctx context.Context, id blob.ID, data blob.Bytes, opts blob.PutOptions) error {
	if !isPack(id) {
		return s.Storage.PutBlob(ctx, id, data, opts)
	}
	sha, md, herr := packSums(data)
	if err := s.Storage.PutBlob(ctx, id, data, opts); err != nil {
		return err
	}
	if herr != nil {
		s.rec.failed(herr)
		return nil
	}
	s.rec.note(PackRecord{ID: string(id), Size: int64(data.Length()), SHA256: sha, MD5: md, At: time.Now().UTC()})
	return nil
}

func (s *recordingStorage) DeleteBlob(ctx context.Context, id blob.ID) error {
	if err := s.Storage.DeleteBlob(ctx, id); err != nil {
		return err
	}
	if isPack(id) {
		s.rec.note(PackRecord{ID: string(id), Deleted: true, At: time.Now().UTC()})
	}
	return nil
}

// packRecorder writes the notes of one opening of a repository. Losing notes
// never fails the operation: a pack without one counts as not confirmed.
type packRecorder struct {
	e      *Engine
	repoID string
	warn   sync.Once
}

func (p *packRecorder) note(r PackRecord) {
	if err := p.e.appendPackRecord(p.repoID, r); err != nil {
		p.failed(err)
	}
}

func (p *packRecorder) failed(err error) {
	p.warn.Do(func() {
		slog.Warn("pack checksums could not be noted; the backup itself is not affected", "repo", p.repoID, "err", err)
	})
}

// packNotes opens the directory of the notes. Everything in it is opened
// through the root, so a repository ID cannot lead outside.
func (e *Engine) packNotes() (*os.Root, error) {
	dir := filepath.Join(e.dir, packRecordsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return os.OpenRoot(dir)
}

func (e *Engine) appendPackRecord(repoID string, r PackRecord) error {
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	e.notesMu.Lock()
	defer e.notesMu.Unlock()
	root, err := e.packNotes()
	if err != nil {
		return err
	}
	defer tidy.CloseWarn("pack notes directory", root)
	f, err := root.OpenFile(repoID+notesSuffix, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	// The newline goes first, so a line cut short by a crash spoils only itself.
	_, err = f.Write(append([]byte{'\n'}, line...))
	return errors.Join(err, f.Close())
}

// TakePackRecords returns up to limit notes of a repository from offset (0, then
// the next it returned) of a batch, which stays the same until AckPackRecords.
// An empty batch name means there are none, and next is 0 after the last.
func (e *Engine) TakePackRecords(repoID string, offset int64, limit int) (batch string, recs []PackRecord, next int64, err error) {
	e.notesMu.Lock()
	defer e.notesMu.Unlock()
	root, err := e.packNotes()
	if err != nil {
		return "", nil, 0, err
	}
	defer tidy.CloseWarn("pack notes directory", root)
	if batch, err = currentBatch(root, repoID); err != nil {
		return "", nil, 0, err
	}
	if batch == "" {
		batch = repoID + batchInfix + strconv.FormatInt(time.Now().UnixNano(), 36)
		if err := root.Rename(repoID+notesSuffix, batch); errors.Is(err, fs.ErrNotExist) {
			return "", nil, 0, nil
		} else if err != nil {
			return "", nil, 0, err
		}
	}
	f, err := root.Open(batch)
	if err != nil {
		return "", nil, 0, err
	}
	defer tidy.CloseWarn("pack notes", f)
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", nil, 0, err
	}
	in := bufio.NewReader(f)
	for len(recs) < limit {
		line, err := in.ReadBytes('\n')
		offset += int64(len(line))
		var r PackRecord
		if json.Unmarshal(line, &r) == nil && r.ID != "" {
			recs = append(recs, r)
		}
		if errors.Is(err, io.EOF) {
			return batch, recs, 0, nil
		}
		if err != nil {
			return "", nil, 0, err
		}
	}
	return batch, recs, offset, nil
}

// AckPackRecords drops a batch that has been saved elsewhere.
func (e *Engine) AckPackRecords(repoID, batch string) error {
	e.notesMu.Lock()
	defer e.notesMu.Unlock()
	root, err := e.packNotes()
	if err != nil {
		return err
	}
	defer tidy.CloseWarn("pack notes directory", root)
	switch cur, err := currentBatch(root, repoID); {
	case err != nil:
		return err
	case cur != batch || batch == "":
		return fmt.Errorf("%q is not the batch of pack checksums waiting", batch)
	}
	return root.Remove(batch)
}

// currentBatch is the name of the batch handed out and not acknowledged yet.
func currentBatch(root *os.Root, repoID string) (string, error) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return "", err
	}
	for _, d := range entries {
		if strings.HasPrefix(d.Name(), repoID+batchInfix) {
			return d.Name(), nil
		}
	}
	return "", nil
}

// dropPackRecords forgets the notes of a repository that was wiped.
func (e *Engine) dropPackRecords(repoID string) {
	e.notesMu.Lock()
	defer e.notesMu.Unlock()
	root, err := e.packNotes()
	if err != nil {
		slog.Warn("remove pack checksums", "repo", repoID, "err", err)
		return
	}
	defer tidy.CloseWarn("pack notes directory", root)
	batch, err := currentBatch(root, repoID)
	if err == nil && batch != "" {
		err = root.Remove(batch)
	}
	if rerr := root.Remove(repoID + notesSuffix); !errors.Is(rerr, fs.ErrNotExist) {
		err = errors.Join(err, rerr)
	}
	if err != nil {
		slog.Warn("remove pack checksums", "repo", repoID, "err", err)
	}
}
