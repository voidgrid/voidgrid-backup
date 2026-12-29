package engine

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kfs "github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/object"

	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

const (
	// verifyParallelism is how many objects are looked up at once, and
	// verifyListParallelism how many pack folders are listed at once. Kopia
	// lists one at a time by default, and there can be thousands: over remote
	// storage each costs several round trips.
	verifyParallelism     = 16
	verifyListParallelism = 32
	// packParallelism is how many packs (about 20 MB each) are downloaded and
	// checked at once.
	packParallelism = 4
	// verifyCacheBytes holds the packs being checked. It only has to outlast
	// packParallelism of them.
	verifyCacheBytes = 512 << 20
	// maxVerifyErrors ends a check that has found this many problems.
	maxVerifyErrors = 20
	// staleVerify is older than any check may run, so a directory of that age
	// was left by one that was killed.
	staleVerify = 48 * time.Hour
)

// openFresh opens the repository with an empty cache of its own, so that what
// a check reads comes from storage and not from a copy kept on this host. The
// returned func closes it and removes the cache.
func (e *Engine) openFresh(ctx context.Context, r Repo) (repo.DirectRepository, func(), error) {
	if err := r.Config.Validate(); err != nil {
		return nil, nil, err
	}
	ctx = e.countTraffic(ctx, r)
	cacheRoot := e.cache.Dir
	if cacheRoot == "" {
		cacheRoot = e.dir
	}
	removeStaleVerify(e.dir)
	removeStaleVerify(cacheRoot)
	conn, err := os.MkdirTemp(e.dir, "verify-")
	if err != nil {
		return nil, nil, err
	}
	cache, err := os.MkdirTemp(cacheRoot, "verify-")
	if err != nil {
		tidy.RemoveAll(conn)
		return nil, nil, err
	}
	remove := func() {
		tidy.RemoveAll(conn)
		tidy.RemoveAll(cache)
	}
	if cache, err = filepath.Abs(cache); err != nil {
		remove()
		return nil, nil, err
	}

	metadata := e.cache.MetadataBytes
	if metadata <= 0 {
		metadata = DefaultCache().MetadataBytes
	}
	var rep repo.Repository
	open := func() error {
		st, err := storageListing(ctx, r.Config, false, verifyListParallelism)
		if err != nil {
			return err
		}
		cfgFile := filepath.Join(conn, "repository.config")
		err = repo.Connect(ctx, cfgFile, st, r.Password, &repo.ConnectOptions{
			ClientOptions: repo.ClientOptions{Hostname: e.hostname, Username: Username, ReadOnly: true},
			CachingOptions: content.CachingOptions{
				CacheDirectory:        cache,
				ContentCacheSizeBytes: verifyCacheBytes, ContentCacheSizeLimitBytes: verifyCacheBytes,
				MetadataCacheSizeBytes: metadata, MetadataCacheSizeLimitBytes: metadata,
			},
		})
		tidy.CloseCtx(ctx, "storage", st)
		if err != nil {
			return fmt.Errorf("connect to repository: %w", err)
		}
		if rep, err = repo.Open(ctx, cfgFile, r.Password, &repo.Options{}); err != nil {
			return fmt.Errorf("open repository: %w", err)
		}
		return nil
	}
	if ctx.Value(retryKey{}) == nil {
		err = open()
	} else {
		err = retryTransient(ctx, "open repository "+r.ID, open)
	}
	if err != nil {
		remove()
		return nil, nil, err
	}
	done := func() {
		tidy.CloseCtx(ctx, "repository", rep)
		remove()
	}
	dr, ok := rep.(repo.DirectRepository)
	if !ok {
		done()
		return nil, nil, errors.New("the repository cannot be read directly")
	}
	return dr, done, nil
}

func removeStaleVerify(root string) {
	dirs, _ := filepath.Glob(filepath.Join(root, "verify-*"))
	for _, d := range dirs {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() && time.Since(fi.ModTime()) > staleVerify {
			slog.Info("remove the cache of a check that never finished", "dir", d)
			tidy.RemoveAll(d)
		}
	}
}

// packPlan is one pack the snapshots use.
type packPlan struct {
	read bool
	size int64
	// contents to check once the pack is here, each with a file that uses it.
	// Only filled in when read is set.
	contents map[content.ID]string
}

// packCheck checks file contents a pack at a time. Kopia's own verifier
// fetches each file by itself, which over remote storage costs several round
// trips however small the file is; a pack holds thousands of them.
type packCheck struct {
	rep     repo.DirectRepository
	percent float64
	blobs   map[blob.ID]blob.Metadata // nil when every pack is read anyway
	prog    *checkProgress

	mu    sync.Mutex
	packs map[blob.ID]*packPlan

	objects, files atomic.Int64
}

// visit is the tree walker's callback: it checks that everything the entry
// needs is in the index (and in storage) and notes the packs to read. Folder
// listings live in other packs and are read in full by the walk itself.
func (c *packCheck) visit(ctx context.Context, entry kfs.Entry, oid object.ID, path string) error {
	ids, err := c.rep.VerifyObject(ctx, oid)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	c.objects.Add(1)
	covered := true
	for _, id := range ids {
		info, err := c.rep.ContentInfo(ctx, id)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		read, err := c.add(info, path)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		covered = covered && read
	}
	if !entry.IsDir() {
		c.prog.files.Add(1)
		if covered {
			c.files.Add(1)
		}
	}
	return nil
}

// add notes one content and reports whether its pack will be read.
func (c *packCheck) add(info content.Info, path string) (bool, error) {
	end := int64(info.PackOffset) + int64(info.PackedLength)
	if c.blobs != nil {
		switch b, ok := c.blobs[info.PackBlobID]; {
		case !ok:
			return false, fmt.Errorf("pack %s is missing from storage", info.PackBlobID)
		case end > b.Length:
			return false, fmt.Errorf("pack %s is cut short: %d bytes, at least %d expected", info.PackBlobID, b.Length, end)
		}
	}
	if !strings.HasPrefix(string(info.PackBlobID), string(content.PackBlobIDPrefixRegular)) {
		return true, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.packs[info.PackBlobID]
	if p == nil {
		p = &packPlan{read: chosen(c.percent)}
		if p.read {
			p.contents = map[content.ID]string{}
		}
		c.packs[info.PackBlobID] = p
	}
	p.size = max(p.size, end)
	if p.read {
		if _, ok := p.contents[info.ContentID]; !ok {
			p.contents[info.ContentID] = path
		}
	}
	return p.read, nil
}

// chosen is true for percent of the calls, at random.
func chosen(percent float64) bool {
	if percent >= 100 {
		return true
	}
	if percent <= 0 {
		return false
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return true // read more rather than less
	}
	return float64(binary.LittleEndian.Uint64(b[:]))/math.MaxUint64*100 < percent
}

// readPacks downloads the chosen packs whole and decrypts and hashes every
// content the snapshots use from them. One message is returned per bad pack.
func (c *packCheck) readPacks(ctx context.Context) (packs int, bytes int64, problems []string) {
	var ids []blob.ID
	var total int64
	for id, p := range c.packs {
		if p.read {
			ids = append(ids, id)
			total += p.size
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	c.prog.total.Store(total)

	var mu sync.Mutex
	work := make(chan blob.ID)
	var wg sync.WaitGroup
	for range packParallelism {
		wg.Go(func() {
			for id := range work {
				p := c.packs[id]
				problem := c.readPack(ctx, id, p)
				mu.Lock()
				packs++
				bytes += p.size
				if problem != "" {
					problems = append(problems, problem)
				}
				mu.Unlock()
				c.prog.done.Add(p.size)
			}
		})
	}
	for _, id := range ids {
		mu.Lock()
		stop := len(problems) >= maxVerifyErrors
		mu.Unlock()
		if stop || ctx.Err() != nil {
			break
		}
		work <- id
	}
	close(work)
	wg.Wait()
	return packs, bytes, problems
}

func (c *packCheck) readPack(ctx context.Context, id blob.ID, p *packPlan) string {
	for cid := range p.contents {
		// Any one content brings in the whole pack. A failure is not reported
		// here; reading the contents below runs into it again.
		c.rep.PrefetchContents(ctx, []content.ID{cid}, "blobs")
		break
	}
	bad := 0
	var first error
	files := map[string]bool{}
	for cid, path := range p.contents {
		if ctx.Err() != nil {
			return ""
		}
		_, err := c.rep.ContentReader().GetContent(ctx, cid)
		if err == nil {
			continue
		}
		if errors.Is(err, blob.ErrBlobNotFound) {
			return fmt.Sprintf("pack %s is missing from storage; it is used by %s", id, path)
		}
		bad++
		if first == nil {
			first = err
		}
		if len(files) < 3 && path != "" {
			files[path] = true
		}
	}
	if bad == 0 {
		return ""
	}
	names := make([]string, 0, len(files))
	for f := range files {
		names = append(names, f)
	}
	sort.Strings(names)
	usedBy := ""
	if len(names) > 0 {
		usedBy = ", used by " + strings.Join(names, ", ")
	}
	return fmt.Sprintf("pack %s: %d of %d pieces unreadable%s: %v", id, bad, len(p.contents), usedBy, first)
}

// checkProgress is where the running check is, for Progress.
type checkProgress struct {
	start              time.Time
	files, done, total atomic.Int64
}

func (p *checkProgress) report() UploadProgress {
	return UploadProgress{
		Path: "verify", Started: p.start, Files: p.files.Load(),
		HashedBytes: p.done.Load(), EstimatedBytes: p.total.Load(),
	}
}
