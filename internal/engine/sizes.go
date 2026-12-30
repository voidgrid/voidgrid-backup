package engine

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/kopia/kopia/repo"

	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

// InitResult is what Init did and found.
type InitResult struct {
	Created bool // false: the storage already held a repository
	// KnownHosts is the SFTP host key trusted on first use, "" if it was given.
	KnownHosts string
	// ChunkKiB and PackMiB are the sizes the repository has, whatever was asked
	// for. 0 is a size this program has no name for.
	ChunkKiB, PackMiB int
	// DataClass is the storage class of its data packs, "" for Standard.
	DataClass string
}

// splitterName is Kopia's name for splitting files into chunks that average
// kib KiB.
func splitterName(kib int) string {
	if kib%1024 == 0 {
		return fmt.Sprintf("DYNAMIC-%dM-BUZHASH", kib/1024)
	}
	return fmt.Sprintf("DYNAMIC-%dK-BUZHASH", kib)
}

// repoSizes reads the sizes from the repository itself.
func repoSizes(ctx context.Context, rep repo.Repository) (chunkKiB, packMiB int, err error) {
	dr, ok := rep.(repo.DirectRepository)
	if !ok {
		return 0, 0, nil
	}
	for kib := 128; kib <= 8192; kib *= 2 {
		if dr.ObjectFormat().Splitter == splitterName(kib) {
			chunkKiB = kib
		}
	}
	mp, err := dr.ContentReader().ContentFormat().GetMutableParameters(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("read the repository's format: %w", err)
	}
	if mp.MaxPackSize%(1<<20) == 0 {
		packMiB = mp.MaxPackSize >> 20
	}
	return chunkKiB, packMiB, nil
}

// applySizes puts the sizes a new repository should have in opts.
func applySizes(opts *repo.NewRepositoryOptions, c repocfg.Config) {
	c = c.WithDefaultSizes()
	opts.ObjectFormat.Splitter = splitterName(c.ChunkKiB)
	opts.BlockFormat.MaxPackSize = c.PackMiB << 20
}

// noteSizes remembers the sizes of a repository that was just opened.
func (e *Engine) noteSizes(ctx context.Context, repoID string, rep repo.Repository) {
	chunk, pack, err := repoSizes(ctx, rep)
	if err != nil {
		slog.Warn("read the repository's chunk and pack size", "repo", repoID, "err", err)
		return
	}
	e.sizesMu.Lock()
	defer e.sizesMu.Unlock()
	if e.sizes == nil {
		e.sizes = map[string][2]int{}
	}
	e.sizes[repoID] = [2]int{chunk, pack}
}

// Sizes returns the chunk and pack size a repository had when this engine last
// opened it, 0 for one that is unusual or not known.
func (e *Engine) Sizes(repoID string) (chunkKiB, packMiB int) {
	e.sizesMu.Lock()
	defer e.sizesMu.Unlock()
	s := e.sizes[repoID]
	return s[0], s[1]
}
