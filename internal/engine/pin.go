package engine

import (
	"context"
	"fmt"

	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"

	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// archivePin marks a snapshot retention must keep: an archived stack's.
const archivePin = "voidgrid-archive"

// PinSnapshot pins or releases one of this host's snapshots and returns its ID
// afterwards: Kopia rewrites the manifest, so the ID changes.
func (e *Engine) PinSnapshot(ctx context.Context, r Repo, snapshotID string, pinned bool) (string, error) {
	rep, err := e.open(ctx, r)
	if err != nil {
		return "", err
	}
	defer tidy.CloseCtx(ctx, "repository", rep)

	man, err := snapshot.LoadSnapshot(ctx, rep, manifest.ID(snapshotID))
	if err != nil {
		return "", fmt.Errorf("load snapshot %s: %w", snapshotID, err)
	}
	if man.Source.Host != e.hostname || man.Source.UserName != Username {
		return "", fmt.Errorf("snapshot %s belongs to %s@%s, not to this agent", snapshotID, man.Source.UserName, man.Source.Host)
	}
	add, remove := []string{archivePin}, []string(nil)
	if !pinned {
		add, remove = remove, add
	}
	if !man.UpdatePins(add, remove) {
		return snapshotID, nil
	}
	err = repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "voidgrid-backup:pin-snapshot"},
		func(ctx context.Context, w repo.RepositoryWriter) error {
			return snapshot.UpdateSnapshot(ctx, w, man)
		})
	if err != nil {
		return "", err
	}
	return string(man.ID), nil
}
