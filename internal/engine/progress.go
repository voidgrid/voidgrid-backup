package engine

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/kopia/kopia/snapshot/upload"
)

// progressEvery is how often a running upload logs where it is.
var progressEvery = 30 * time.Second

// logProgress logs the counters of an upload every progressEvery until the
// returned stop function is called. path names the source in the log lines.
func logProgress(path string, p *upload.CountingUploadProgress) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(progressEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				c := p.Snapshot()
				args := []any{
					"path", path,
					"files", c.TotalHashedFiles + c.TotalCachedFiles,
					"hashed_files", c.TotalHashedFiles,
					"cached_files", c.TotalCachedFiles,
					"hashed_bytes", c.TotalHashedBytes,
					"dir", c.CurrentDirectory,
				}
				// Kopia estimates the source size in the background; until it
				// finishes there is no total to compare against.
				if c.EstimatedBytes > 0 {
					done := c.TotalHashedBytes + c.TotalCachedBytes
					args = append(args, "estimated_bytes", c.EstimatedBytes,
						"percent", fmt.Sprintf("%.0f", 100*float64(done)/float64(c.EstimatedBytes)))
				}
				slog.Info("backup progress", args...)
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// UploadProgress is what the upload running now has done so far.
type UploadProgress struct {
	Path           string
	Started        time.Time
	Files          int64 // hashed and unchanged files seen so far
	HashedFiles    int64
	CachedFiles    int64
	HashedBytes    int64
	CachedBytes    int64
	EstimatedBytes int64 // 0 until Kopia has finished sizing the source
	Dir            string
}

type opKey struct{}

// WithOp names the operation ctx is for, so Progress can be asked about it.
func WithOp(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, opKey{}, name)
}

// running is an upload or check in progress.
type running struct{ report func() UploadProgress }

// track registers what ctx's operation is doing. The returned func ends it.
func (e *Engine) track(ctx context.Context, report func() UploadProgress) (done func()) {
	name, _ := ctx.Value(opKey{}).(string)
	r := &running{report: report}
	e.progMu.Lock()
	if e.prog == nil {
		e.prog = map[string]*running{}
	}
	e.prog[name] = r
	e.progMu.Unlock()
	return func() {
		e.progMu.Lock()
		if e.prog[name] == r {
			delete(e.prog, name)
		}
		e.progMu.Unlock()
	}
}

// trackUpload registers an upload so Progress can report it. The returned
// func ends it.
func (e *Engine) trackUpload(ctx context.Context, path string, p *upload.CountingUploadProgress) (done func()) {
	start := time.Now()
	return e.track(ctx, func() UploadProgress {
		c := p.Snapshot()
		return UploadProgress{
			Path: path, Started: start,
			Files:       int64(c.TotalHashedFiles) + int64(c.TotalCachedFiles),
			HashedFiles: int64(c.TotalHashedFiles), CachedFiles: int64(c.TotalCachedFiles),
			HashedBytes: c.TotalHashedBytes, CachedBytes: c.TotalCachedBytes,
			EstimatedBytes: c.EstimatedBytes, Dir: c.CurrentDirectory,
		}
	})
}

// Progress reports the upload or check of the operation called name (see
// WithOp), or of any one when name is empty; ok is false when there is none.
func (e *Engine) Progress(name string) (UploadProgress, bool) {
	e.progMu.Lock()
	r := e.prog[name]
	if r == nil && name == "" {
		for _, r = range e.prog {
			break
		}
	}
	e.progMu.Unlock()
	if r == nil {
		return UploadProgress{}, false
	}
	return r.report(), true
}
