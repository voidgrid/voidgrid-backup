package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	kfs "github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/format"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

// statInstead is how many packs are looked up one by one rather than by
// listing every folder of the storage.
const statInstead = 2000

// PackInfo is one pack: what the repository's index needs of it and what the
// storage has.
type PackInfo struct {
	ID      string
	Needed  bool  // the index has data in it
	MinSize int64 // it must be at least this long, by the index
	Stored  bool
	Size    int64
	ETag    string // S3 only
	Class   string // the storage class, S3 only; "" when the provider does not say
}

// PackSum is the checksums of a pack as the storage has it now.
type PackSum struct {
	ID          string
	Size        int64
	SHA256, MD5 []byte // MD5 only when the whole pack was read here
	Missing     bool
	Problem     string // why it could not be read, or what in it is damaged
}

// ListPacks returns the packs the repository's index needs, or those of one
// snapshot, and what the storage says about them. Without a snapshot it also
// returns stored packs nothing needs. problems are folder listings that could
// not be read, so that packs may be missing from the answer.
func (e *Engine) ListPacks(ctx context.Context, r Repo, snapshotID string) (packs []PackInfo, problems []string, err error) {
	ctx = e.countTraffic(ctx, r)
	rep, closeRep, err := e.openFresh(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	defer closeRep()

	for attempt := 0; ; attempt++ {
		// The index comes first: a pack written after it was read is not needed
		// by it, whatever a backup running meanwhile does.
		var need map[blob.ID]int64
		if need, problems, err = neededPacks(ctx, rep, snapshotID); err != nil {
			return nil, nil, err
		}
		stored, err := storedPacks(ctx, r, rep, need, snapshotID != "")
		if err != nil {
			return nil, nil, fmt.Errorf("list the storage: %w", err)
		}
		packs = packs[:0]
		missing := false
		for id, size := range need {
			p, ok := stored[id]
			p.ID, p.Needed, p.MinSize, p.Stored = string(id), true, size, ok
			missing = missing || !ok
			packs = append(packs, p)
			delete(stored, id)
		}
		if snapshotID == "" {
			for id, p := range stored {
				p.ID, p.Stored = string(id), true
				packs = append(packs, p)
			}
		}
		// Maintenance may have moved data and deleted its old pack since the
		// index was read, so what is missing is looked up again with a new one.
		if !missing || attempt > 0 {
			return packs, problems, nil
		}
		if err := rep.Refresh(ctx); err != nil {
			return nil, nil, fmt.Errorf("read the index again: %w", err)
		}
	}
}

// neededPacks is every pack with data the repository, or one snapshot, uses,
// and how long each must at least be.
func neededPacks(ctx context.Context, rep repo.DirectRepository, snapshotID string) (map[blob.ID]int64, []string, error) {
	var mu sync.Mutex
	need := map[blob.ID]int64{}
	add := func(i content.Info) {
		mu.Lock()
		defer mu.Unlock()
		need[i.PackBlobID] = max(need[i.PackBlobID], int64(i.PackOffset)+int64(i.PackedLength))
	}
	if snapshotID == "" {
		err := rep.ContentReader().IterateContents(ctx, content.IterateOptions{}, func(i content.Info) error {
			add(i)
			return ctx.Err()
		})
		if err != nil {
			return nil, nil, fmt.Errorf("read the index: %w", err)
		}
		return need, nil, nil
	}
	man, err := snapshot.LoadSnapshot(ctx, rep, manifest.ID(snapshotID))
	if err != nil {
		return nil, nil, fmt.Errorf("load snapshot %s: %w", snapshotID, err)
	}
	var res CheckResult
	err = walkSnapshots(ctx, rep, []*snapshot.Manifest{man}, func(ctx context.Context, _ kfs.Entry, oid object.ID, path string) error {
		return eachContent(ctx, rep, oid, path, add)
	}, &res)
	if err == nil {
		err = ctx.Err()
	}
	return need, res.Errors, err
}

// eachContent calls f with every piece of data an object is made of.
func eachContent(ctx context.Context, rep repo.DirectRepository, oid object.ID, path string, f func(content.Info)) error {
	ids, err := rep.VerifyObject(ctx, oid)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for _, id := range ids {
		info, err := rep.ContentInfo(ctx, id)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		f(info)
	}
	return nil
}

// storedPacks is what the storage has: every pack, or with only set at least
// the needed ones.
func storedPacks(ctx context.Context, r Repo, rep repo.DirectRepository, need map[blob.ID]int64, only bool) (map[blob.ID]PackInfo, error) {
	out := map[blob.ID]PackInfo{}
	if r.Config.Kind == repocfg.KindS3 {
		return out, listS3Packs(ctx, *r.Config.S3, out)
	}
	if only && len(need) <= statInstead {
		ids := make([]blob.ID, 0, len(need))
		for id := range need {
			ids = append(ids, id)
		}
		var mu sync.Mutex
		var first error
		inParallel(ctx, verifyParallelism, ids, func(id blob.ID) {
			bm, err := rep.BlobReader().GetMetadata(ctx, id)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				out[id] = PackInfo{Size: bm.Length}
			case !errors.Is(err, blob.ErrBlobNotFound) && first == nil:
				first = err
			}
		})
		return out, errors.Join(first, ctx.Err())
	}
	for _, prefix := range content.PackBlobIDPrefixes {
		if err := rep.BlobReader().ListBlobs(ctx, prefix, func(bm blob.Metadata) error {
			out[bm.BlobID] = PackInfo{Size: bm.Length}
			return ctx.Err()
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func s3Client(s repocfg.S3) (*minio.Client, error) {
	opt := &minio.Options{Creds: credentials.NewStaticV4(s.AccessKeyID, s.SecretAccessKey, ""), Secure: !s.Insecure, Region: s.Region}
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		opt.Transport = t.Clone() // as Kopia does, so the IPv4-only switch applies
	}
	return minio.New(s.Endpoint, opt)
}

// listS3Packs lists the packs with their ETags, which Kopia's own listing drops.
func listS3Packs(ctx context.Context, s repocfg.S3, out map[blob.ID]PackInfo) error {
	cli, err := s3Client(s)
	if err != nil {
		return err
	}
	for _, prefix := range content.PackBlobIDPrefixes {
		n := 0
		defer func() { trafficFrom(ctx).add(0, listRequests(n), 0) }()
		for o := range cli.ListObjects(ctx, s.Bucket, minio.ListObjectsOptions{Prefix: s.Prefix + string(prefix), Recursive: true}) {
			if o.Err != nil {
				return o.Err
			}
			n++
			// A prefix also matches whatever else starts with it.
			if id := blob.ID(strings.TrimPrefix(o.Key, s.Prefix)); kopiaBlob(id) {
				out[id] = PackInfo{Size: o.Size, ETag: strings.ToLower(strings.Trim(o.ETag, `"`)), Class: o.StorageClass}
			}
		}
	}
	return ctx.Err()
}

// ReadPacks downloads packs whole, hashes them as stored and decrypts every
// piece the index has in them.
func (e *Engine) ReadPacks(ctx context.Context, r Repo, ids []string) ([]PackSum, error) {
	reads := &packReads{}
	rep, closeRep, err := e.openFresh(reads.in(ctx), r)
	if err != nil {
		return nil, err
	}
	defer closeRep()
	c := &packCheck{rep: rep, percent: 100, prog: &checkProgress{start: time.Now()}, packs: map[blob.ID]*packPlan{}}
	packs := make([]blob.ID, 0, len(ids))
	for _, id := range ids {
		if !isPack(blob.ID(id)) {
			return nil, fmt.Errorf("%q is not a pack", id)
		}
		packs = append(packs, blob.ID(id))
		c.packs[blob.ID(id)] = &packPlan{read: true, contents: map[content.ID]string{}}
	}
	if err := rep.ContentReader().IterateContents(ctx, content.IterateOptions{}, func(i content.Info) error {
		if p := c.packs[i.PackBlobID]; p != nil {
			p.contents[i.ContentID] = ""
		}
		return ctx.Err()
	}); err != nil {
		return nil, fmt.Errorf("read the index: %w", err)
	}
	var mu sync.Mutex
	out := make([]PackSum, 0, len(ids))
	unread := false
	inParallel(ctx, packParallelism, packs, func(id blob.ID) {
		problem := c.readPack(ctx, id, c.packs[id])
		sum, ok := reads.get(string(id))
		if !ok {
			sum = readSum(ctx, rep.BlobReader(), id)
		}
		if sum.Problem != "" {
			mu.Lock()
			unread = true
			mu.Unlock()
		}
		if problem != "" && !sum.Missing {
			sum.Problem = problem
		}
		mu.Lock()
		out = append(out, sum)
		mu.Unlock()
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if unread {
		// A storage that cannot be reached says nothing about its packs.
		if sum := readSum(ctx, rep.BlobReader(), format.KopiaRepositoryBlobID); sum.Problem != "" {
			return nil, fmt.Errorf("the storage cannot be read: %s", sum.Problem)
		}
	}
	return out, nil
}

// readSum reads one pack from a storage and hashes it.
func readSum(ctx context.Context, st blob.Reader, id blob.ID) PackSum {
	s := newPackSink()
	switch err := st.GetBlob(ctx, id, 0, -1, s); {
	case errors.Is(err, blob.ErrBlobNotFound):
		return PackSum{ID: string(id), Missing: true}
	case err != nil:
		return PackSum{ID: string(id), Problem: "it cannot be read: " + err.Error()}
	}
	return s.sum(string(id))
}

// inParallel calls f for each item, n at a time, until ctx ends.
func inParallel[T any](ctx context.Context, n int, items []T, f func(T)) {
	work := make(chan T)
	var wg sync.WaitGroup
	for range min(n, len(items)) {
		wg.Go(func() {
			for i := range work {
				f(i)
			}
		})
	}
	for _, i := range items {
		if ctx.Err() != nil {
			break
		}
		work <- i
	}
	close(work)
	wg.Wait()
}

// PackUser is a snapshot with data in one of the packs asked about.
type PackUser struct {
	SnapshotID, Host, Path string
	Start                  time.Time
	Example                string // one file or folder in it that is affected
}

// PackUsers finds the snapshots that use any of the packs. It reads folder
// listings, each distinct folder once however many snapshots have it.
func (e *Engine) PackUsers(ctx context.Context, r Repo, ids []string) ([]PackUser, error) {
	rep, closeRep, err := e.openFresh(ctx, r)
	if err != nil {
		return nil, err
	}
	defer closeRep()
	f := &userFinder{rep: rep, bad: map[blob.ID]bool{}, seen: map[object.ID]string{}}
	for _, id := range ids {
		f.bad[blob.ID(id)] = true
	}
	mids, err := snapshot.ListSnapshotManifests(ctx, rep, nil, nil)
	if err != nil {
		return nil, err
	}
	mans, err := snapshot.LoadSnapshots(ctx, rep, mids)
	if err != nil {
		return nil, err
	}
	var out []PackUser
	for _, m := range mans {
		if m.RootEntry == nil {
			continue
		}
		root, err := snapshotfs.SnapshotRoot(rep, m)
		if err != nil {
			return nil, err
		}
		hit := f.find(ctx, root)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if hit != "" {
			out = append(out, PackUser{SnapshotID: string(m.ID), Host: m.Source.Host, Path: m.Source.Path,
				Start: m.StartTime.ToTime(), Example: hit})
		}
	}
	return out, nil
}

type userFinder struct {
	rep  repo.DirectRepository
	bad  map[blob.ID]bool
	seen map[object.ID]string // the answer for objects looked at before
}

// find returns the first path at or under entry with data in a bad pack,
// relative to entry's parent, or "".
func (f *userFinder) find(ctx context.Context, entry kfs.Entry) string {
	h, ok := entry.(object.HasObjectID)
	if !ok || ctx.Err() != nil {
		return ""
	}
	if hit, ok := f.seen[h.ObjectID()]; ok {
		return under(entry, hit)
	}
	hit := ""
	if err := eachContent(ctx, f.rep, h.ObjectID(), "", func(i content.Info) {
		if f.bad[i.PackBlobID] {
			hit = "."
		}
	}); err != nil {
		hit = "." // it cannot even be looked up
	}
	if dir, ok := entry.(kfs.Directory); ok && hit == "" {
		if err := kfs.IterateEntries(ctx, dir, func(ctx context.Context, e kfs.Entry) error {
			if hit == "" {
				hit = f.find(ctx, e)
			}
			return ctx.Err()
		}); err != nil && hit == "" {
			hit = "."
		}
	}
	f.seen[h.ObjectID()] = hit
	return under(entry, hit)
}

// under puts entry's name in front of a path found in it.
func under(entry kfs.Entry, hit string) string {
	switch hit {
	case "":
		return ""
	case ".":
		return entry.Name()
	}
	return entry.Name() + "/" + hit
}
