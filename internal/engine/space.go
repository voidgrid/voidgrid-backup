package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	pkgsftp "github.com/pkg/sftp"

	"github.com/voidgrid/voidgrid-backup/internal/fsusage"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/safeint"
)

// StorageSpace is the size of the storage a repository is on and what is free
// for its user, other files included. Both are 0 when the storage does not say:
// S3, and some SFTP servers.
func (e *Engine) StorageSpace(ctx context.Context, r Repo) (total, avail int64, err error) {
	if err := r.Config.Validate(); err != nil {
		return 0, 0, err
	}
	switch r.Config.Kind {
	case repocfg.KindFilesystem:
		u, err := fsusage.Measure(ctx, r.Config.Filesystem.Path, false, fsusage.Limits{})
		return u.FSTotal, u.FSAvail, err
	case repocfg.KindSFTP:
		cli, done, err := dialSFTP(ctx, *r.Config.SFTP)
		if err != nil {
			return 0, 0, err
		}
		defer done()
		defer context.AfterFunc(ctx, done)() // a server that never answers
		// Not through Kopia, which takes the wrong one of the two block sizes and
		// counts space only an administrator can use as free.
		st, err := cli.StatVFS(r.Config.SFTP.Path)
		var refused *pkgsftp.StatusError
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return 0, 0, fmt.Errorf("ask for the free space: %w", err)
		case errors.As(err, &refused):
			return 0, 0, nil
		case err != nil:
			return 0, 0, errors.Join(ctx.Err(), fmt.Errorf("ask for the free space: %w", err))
		}
		block := safeint.Int64(st.Frsize)
		if block == 0 {
			block = safeint.Int64(st.Bsize)
		}
		total, avail = safeint.MulBytes(st.Blocks, block), safeint.MulBytes(st.Bavail, block)
		return total, min(avail, total), nil
	}
	return 0, 0, nil
}
