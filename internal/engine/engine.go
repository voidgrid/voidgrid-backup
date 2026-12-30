// Package engine is the thin layer over Kopia that agents use to create
// repositories, take snapshots, apply retention, browse and restore.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	kfs "github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/localfs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/blob/s3"
	"github.com/kopia/kopia/repo/blob/sftp"
	"github.com/kopia/kopia/repo/blob/sharded"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/restore"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/snapshotmaintenance"
	"github.com/kopia/kopia/snapshot/upload"

	"github.com/voidgrid/voidgrid-backup/internal/caps"
	"github.com/voidgrid/voidgrid-backup/internal/guard"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// Username is the Kopia user recorded on every snapshot this tool takes.
const Username = "voidgrid-backup"

// readOnly is guard.ReadOnly, swappable in tests.
var readOnly = guard.ReadOnly

// eccOverheadPercent is the Reed-Solomon space overhead when ECC is on.
const eccOverheadPercent = 2

// Repo identifies a repository and carries everything needed to open it.
type Repo struct {
	ID       string
	Config   repocfg.Config
	Password string
}

type Retention struct {
	Latest, Hourly, Daily, Weekly, Monthly, Annual int
}

type PathResult struct {
	Path       string
	SnapshotID string
	Bytes      int64
	Files      int
	Errors     int
	Pruned     int
	PrunedIDs  []string // snapshots retention deleted as part of this backup
	Stopped    []string // containers a LeaveStopped stack backup left stopped
	Start, End int64    // Unix seconds
	Incomplete string   // why the snapshot is incomplete, "" if complete
	Err        error    // the path was not backed up
	Warnings   []string // backed up, but something needs attention
	// CachedFiles were taken unchanged from the previous snapshot. Files counts
	// only the others (new or changed, plus streamed entries such as dumps),
	// while Bytes is the whole source: cached files included.
	CachedFiles int
	// AddedBytes is what the upload wrote to the repository's storage for this
	// snapshot: new data after deduplication and compression, as Kopia counts
	// it while uploading (the final index flush is not included).
	AddedBytes int64
	Timings    Timings
}

// Timings says where a backup spent its time. Open and Maintenance cover the
// whole request, so with several paths they are recorded on the first result.
type Timings struct {
	Open        time.Duration // connecting to the repository, loading its index
	Prepare     time.Duration // policy and previous snapshots
	Upload      time.Duration // reading and writing the source, including any freeze
	Retention   time.Duration // applying the keep rules
	Save        time.Duration // writing the snapshot manifest
	Flush       time.Duration // flushing the last pack blobs and the index to the repository
	Close       time.Duration // closing the repository writer
	Maintenance time.Duration // Kopia maintenance after the backup
}

// Commit is Save, Flush and Close together: everything after the retention step.
func (t Timings) Commit() time.Duration { return t.Save + t.Flush + t.Close }

type Snapshot struct {
	ID         string
	Path       string
	Start, End int64 // unix seconds
	Bytes      int64
	Files      int
	Errors     int
	Incomplete string
}

type DirEntry struct {
	Name    string
	Dir     bool
	Size    int64
	ModUnix int64
	Mode    uint32
}

type RestoreStats struct {
	Bytes                int64
	Files, Dirs, Skipped int
	Warnings             []string
	// OwnershipSkipped is set when the restoring process may not give files to
	// other users (not root, without CAP_CHOWN/CAP_FOWNER): the files are
	// complete, but belong to AsUID:AsGID instead of their original owners. It
	// is a fact about who restored them, not a warning.
	OwnershipSkipped bool
	AsUID, AsGID     int
}

// Engine keeps a Kopia connection config and cache per repository under dir.
type Engine struct {
	dir      string
	hostname string
	// canChown: the process can restore ownership and modes of files it
	// does not own (CAP_CHOWN + CAP_FOWNER, i.e. root in practice).
	canChown bool
	// Recovery mode (the standalone restore tool): never write.
	readOnly bool
	uid, gid int
	cache    CacheConfig

	// Overlapping, when set, says whether other operations are running too.
	Overlapping func() bool
	// connMu guards the first connection to a repository.
	connMu sync.Mutex
	// sizes are the chunk and pack sizes of the repositories opened, by ID.
	sizesMu sync.Mutex
	sizes   map[string][2]int
	// notesMu guards the files of pack checksums (record.go).
	notesMu sync.Mutex
	// traffic is what was downloaded, by repository and month (traffic.go).
	trafficMu sync.Mutex
	traffic   map[[2]string]*Traffic

	// The uploads and checks in progress, by the name in their context, for
	// Progress.
	progMu sync.Mutex
	prog   map[string]*running
	// uploadHook, when set (tests), runs once the upload is registered and
	// before its first byte is read.
	uploadHook func()
}

// CacheConfig is Kopia's local cache for each repository the engine opens.
// Without one every run downloads the repository's index and the previous
// snapshot's directories again, over the network.
type CacheConfig struct {
	// Dir is the base directory: each repository gets a subdirectory of it.
	// Empty keeps the cache under the engine directory, with the repository's
	// connection config.
	Dir string
	// MetadataBytes caps the cache of directories, manifests and metadata packs
	// (what an incremental backup needs).
	MetadataBytes int64
	// ContentBytes caps the cache of file data (restores and checks read it).
	// Zero turns the whole cache off: Kopia ignores its settings then.
	ContentBytes int64
}

// DefaultCache is deliberately small; a host with room says so with SetCache.
func DefaultCache() CacheConfig {
	return CacheConfig{MetadataBytes: 256 << 20, ContentBytes: 64 << 20}
}

// SetCache sets the cache every repository opened from now on gets, and
// creates its base directory. Repositories connected earlier are updated the
// next time they are opened.
func (e *Engine) SetCache(c CacheConfig) error {
	if c.Dir != "" {
		abs, err := filepath.Abs(c.Dir)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(abs, 0o700); err != nil {
			return fmt.Errorf("cache directory: %w", err)
		}
		c.Dir = abs
	}
	e.cache = c
	return nil
}

// Log says where the cache lives and how large each repository's may grow, or
// warns that it is off. root is the directory the engine keeps its repository
// connections in, where the cache goes when Dir is empty.
func (c CacheConfig) Log(root string) {
	if c.ContentBytes <= 0 {
		slog.Warn("kopia cache is off: every run downloads the repository's index and directories again")
		return
	}
	dir := c.Dir
	if dir == "" {
		dir = filepath.Join(root, "<repository>", "cache")
	}
	slog.Info("kopia cache", "dir", dir, "metadata_mb", c.MetadataBytes>>20, "content_mb", c.ContentBytes>>20)
}

// cachingFor is the Kopia caching options for the repository whose connection
// directory is repoDir. The two sizes are also hard limits: Kopia keeps
// entries younger than its sweep age (a day for metadata) past a soft size, so
// without a hard limit the cache could grow well beyond what was asked for.
func (e *Engine) cachingFor(repoDir string) content.CachingOptions {
	if e.cache.ContentBytes <= 0 {
		return content.CachingOptions{} // caching off
	}
	dir := filepath.Join(repoDir, "cache")
	if e.cache.Dir != "" {
		dir = filepath.Join(e.cache.Dir, filepath.Base(repoDir))
	}
	return content.CachingOptions{
		CacheDirectory:              dir,
		ContentCacheSizeBytes:       e.cache.ContentBytes,
		ContentCacheSizeLimitBytes:  e.cache.ContentBytes,
		MetadataCacheSizeBytes:      e.cache.MetadataBytes,
		MetadataCacheSizeLimitBytes: e.cache.MetadataBytes,
	}
}

// syncCaching makes the connection's saved config use want. The config is
// local to this host (nothing is written to the repository), and a repository
// connected before the cache settings existed has an empty one.
func syncCaching(ctx context.Context, cfgFile string, want content.CachingOptions) error {
	cur, err := repo.GetCachingOptions(ctx, cfgFile)
	if err != nil {
		return err
	}
	if cur.CacheDirectory == want.CacheDirectory &&
		cur.ContentCacheSizeBytes == want.ContentCacheSizeBytes &&
		cur.ContentCacheSizeLimitBytes == want.ContentCacheSizeLimitBytes &&
		cur.MetadataCacheSizeBytes == want.MetadataCacheSizeBytes &&
		cur.MetadataCacheSizeLimitBytes == want.MetadataCacheSizeLimitBytes {
		return nil
	}
	return repo.SetCachingOptions(ctx, cfgFile, &want)
}

func New(dir, hostname string) (*Engine, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	e := &Engine{dir: abs, hostname: hostname, uid: os.Geteuid(), gid: os.Getegid(), cache: DefaultCache()}
	if c, err := caps.Current(); err == nil {
		e.canChown = c.Has(caps.Chown) && c.Has(caps.FOwner)
	}
	return e, nil
}

// Init creates the repository if the storage is empty, or connects to the
// one already there. For SFTP without known_hosts it trusts the host key it
// sees and returns it so the server can pin it from then on. The sizes in the
// result are the repository's own: an existing one keeps what it has.
func (e *Engine) Init(ctx context.Context, r Repo) (res InitResult, err error) {
	if err := r.Config.Validate(); err != nil {
		return res, err
	}
	if s := r.Config.SFTP; s != nil && s.KnownHosts == "" {
		if s.KnownHosts, err = FetchHostKey(ctx, s.Host, s.Port); err != nil {
			return res, err
		}
		res.KnownHosts = s.KnownHosts
	}
	ctx = e.countTraffic(ctx, r)
	st, err := storage(ctx, r.Config, true)
	if err != nil {
		return res, err
	}
	defer func() { tidy.CloseCtx(ctx, "storage", st) }()
	if s := r.Config.S3; s != nil {
		class, there, undo, err := prepareClass(ctx, st, *s)
		if err != nil {
			return res, err
		}
		res.DataClass = class
		if !there {
			defer func() {
				if !res.Created {
					undo()
				}
			}()
			// Kopia reads the class file only when it opens a storage.
			again, err := storage(ctx, r.Config, true)
			if err != nil {
				return res, err
			}
			tidy.CloseCtx(ctx, "storage", st)
			st = again
		}
	}

	opts := &repo.NewRepositoryOptions{}
	if r.Config.ECC {
		opts.BlockFormat.ECCOverheadPercent = eccOverheadPercent
	}
	applySizes(opts, r.Config)
	switch err := repo.Initialize(ctx, st, opts, r.Password); {
	case err == nil:
		res.Created = true
	case errors.Is(err, repo.ErrAlreadyInitialized):
	default:
		return res, fmt.Errorf("initialize repository: %w", err)
	}
	rep, err := e.open(ctx, r)
	if err != nil {
		return res, err
	}
	defer tidy.CloseCtx(ctx, "repository", rep)
	if res.Created {
		if err := claimMaintenance(ctx, rep); err != nil {
			return res, fmt.Errorf("set maintenance owner: %w", err)
		}
	}
	if res.ChunkKiB, res.PackMiB, err = repoSizes(ctx, rep); err != nil {
		return res, err
	}
	return res, nil
}

// Backup snapshots each path, applies retention, then runs maintenance if
// this agent owns it. A failing path does not stop the others.
func (e *Engine) Backup(ctx context.Context, r Repo, paths, excludes []string, keep Retention) ([]PathResult, error) {
	t0 := time.Now()
	rep, err := e.open(ctx, r)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseCtx(ctx, "repository", rep)
	opened := time.Since(t0)

	results := make([]PathResult, 0, len(paths))
	for _, p := range paths {
		results = append(results, e.backupOne(ctx, rep, p, excludes, keep))
	}
	if len(results) > 0 {
		results[0].Timings.Open = opened
	}
	t0 = time.Now()
	err = e.maintain(ctx, rep, r.Config)
	if len(results) > 0 {
		results[0].Timings.Maintenance = time.Since(t0)
		if err != nil {
			results[0].Warnings = append(results[0].Warnings, "repository maintenance: "+err.Error())
		}
	}
	return results, nil
}

func (e *Engine) backupOne(ctx context.Context, rep repo.Repository, p string, excludes []string, keep Retention) PathResult {
	res := PathResult{Path: p}
	path, err := guard.SourcePath(p)
	if err != nil {
		res.Err = err
		return res
	}
	res.Path = path
	entry, err := localfs.NewEntry(path)
	if err != nil {
		res.Err = err
		return res
	}
	rules := append([]string(nil), excludes...)
	if rel, ok := relInside(e.dir, path); ok {
		rules = append(rules, "/"+rel+"/") // never our own Kopia cache
	}
	si := snapshot.SourceInfo{Host: e.hostname, UserName: Username, Path: path}
	return e.takeSnapshot(ctx, rep, si, entry, rules, keep, nil, res)
}

// takeSnapshot uploads entry as a snapshot of si, applies retention and
// fills in res. around, if set, wraps just the upload (for quiescing).
func (e *Engine) takeSnapshot(ctx context.Context, rep repo.Repository, si snapshot.SourceInfo, entry kfs.Entry,
	rules []string, keep Retention, around func(func() error) error, res PathResult) PathResult {
	if around == nil {
		around = func(fn func() error) error { return fn() }
	}
	sessionStart := time.Now()
	body := func(ctx context.Context, w repo.RepositoryWriter) error {
		pol := &policy.Policy{
			RetentionPolicy: policy.RetentionPolicy{
				KeepLatest:  optInt(keep.Latest),
				KeepHourly:  optInt(keep.Hourly),
				KeepDaily:   optInt(keep.Daily),
				KeepWeekly:  optInt(keep.Weekly),
				KeepMonthly: optInt(keep.Monthly),
				KeepAnnual:  optInt(keep.Annual),
			},
			FilesPolicy:       policy.FilesPolicy{IgnoreRules: rules},
			CompressionPolicy: policy.CompressionPolicy{CompressorName: "zstd"},
		}
		if err := policy.SetPolicy(ctx, w, si, pol); err != nil {
			return fmt.Errorf("set policy: %w", err)
		}
		tree, err := policy.TreeForSource(ctx, w, si)
		if err != nil {
			return err
		}
		prev, err := snapshot.FindPreviousManifests(ctx, w, si, nil)
		if err != nil {
			return err
		}
		res.Timings.Prepare = time.Since(sessionStart)
		var man *snapshot.Manifest
		uploadStart := time.Now()
		progress := &upload.CountingUploadProgress{}
		err = around(func() error {
			var err error
			stop := logProgress(si.Path, progress)
			defer stop()
			defer e.trackUpload(ctx, si.Path, progress)()
			if e.uploadHook != nil {
				e.uploadHook()
			}
			u := upload.NewUploader(w)
			u.Progress = progress
			man, err = u.Upload(ctx, entry, tree, si, prev...)
			return err
		})
		res.Timings.Upload = time.Since(uploadStart)
		if err != nil {
			return fmt.Errorf("upload: %w", err)
		}
		saveStart := time.Now()
		id, err := snapshot.SaveSnapshot(ctx, w, man)
		res.Timings.Save = time.Since(saveStart)
		if err != nil {
			return fmt.Errorf("save snapshot: %w", err)
		}
		res.SnapshotID = string(id)
		res.Bytes = man.Stats.TotalFileSize
		res.Files = int(man.Stats.TotalFileCount)
		res.CachedFiles = int(man.Stats.CachedFiles)
		res.AddedBytes = progress.Snapshot().TotalUploadedBytes
		res.Errors = int(man.Stats.ErrorCount)
		res.Start, res.End = man.StartTime.ToTime().Unix(), man.EndTime.ToTime().Unix()
		res.Incomplete = man.IncompleteReason
		if man.RootEntry != nil && man.RootEntry.DirSummary != nil {
			failed := man.RootEntry.DirSummary.FailedEntries
			for i, fe := range failed {
				if i == 5 {
					res.Warnings = append(res.Warnings, fmt.Sprintf("... and %d more unreadable entries", res.Errors-5))
					break
				}
				res.Warnings = append(res.Warnings, "could not read "+fe.EntryPath+": "+fe.Error)
			}
		}
		retentionStart := time.Now()
		deleted, err := policy.ApplyRetentionPolicy(ctx, w, si, true)
		res.Timings.Retention = time.Since(retentionStart)
		if err != nil {
			return fmt.Errorf("apply retention: %w", err)
		}
		res.Pruned = len(deleted)
		for _, d := range deleted {
			res.PrunedIDs = append(res.PrunedIDs, string(d))
		}
		return nil
	}
	// This is repo.WriteSession, opened up so the flush and the close are timed
	// apart: flush the writer if the body succeeded, always close it.
	ctx, w, err := rep.NewWriter(ctx, repo.WriteSessionOptions{Purpose: "voidgrid-backup:backup"})
	if err != nil {
		res.Err = fmt.Errorf("unable to create writer: %w", err)
		return res
	}
	res.Err = body(ctx, w)
	if res.Err == nil {
		flushStart := time.Now()
		if err := w.Flush(ctx); err != nil {
			res.Err = fmt.Errorf("error flushing writer: %w", err)
		}
		res.Timings.Flush = time.Since(flushStart)
	}
	closeStart := time.Now()
	if err := w.Close(ctx); err != nil {
		slog.Error("closing the repository writer", "err", err)
	}
	res.Timings.Close = time.Since(closeStart)
	return res
}

// maintain runs Kopia's scheduled maintenance (compaction, garbage
// collection). Only the repository's maintenance owner does it: the agent
// that created the repository, or the first agent to back up to a
// repository that has no owner yet. Other agents skip it.
func (e *Engine) maintain(ctx context.Context, rep repo.Repository, c repocfg.Config) error {
	dr, ok := rep.(repo.DirectRepository)
	if !ok {
		return nil
	}
	if err := claimMaintenance(ctx, rep); err != nil {
		return err
	}
	safety, err := maintenanceSafety(ctx, dr, c)
	if err != nil {
		return err
	}
	err = repo.DirectWriteSession(ctx, dr, repo.WriteSessionOptions{Purpose: "voidgrid-backup:maintenance"},
		func(ctx context.Context, dw repo.DirectRepositoryWriter) error {
			return snapshotmaintenance.Run(ctx, dw, maintenance.ModeAuto, false, safety)
		})
	var notOwner maintenance.NotOwnedError
	if errors.As(err, &notOwner) {
		return nil
	}
	return err
}

// claimMaintenance makes this client the maintenance owner if there is none.
func claimMaintenance(ctx context.Context, rep repo.Repository) error {
	p, err := maintenance.GetParams(ctx, rep)
	if err != nil {
		return err
	}
	if p.Owner != "" {
		return nil
	}
	def := maintenance.DefaultParams()
	def.Owner = rep.ClientOptions().UsernameAtHost()
	return repo.WriteSession(ctx, rep, repo.WriteSessionOptions{Purpose: "voidgrid-backup:claim-maintenance"},
		func(ctx context.Context, w repo.RepositoryWriter) error {
			return maintenance.SetParams(ctx, w, &def)
		})
}

// ListSnapshots returns this host's snapshots of the given paths (all of
// this host's snapshots when paths is empty), newest first.
func (e *Engine) ListSnapshots(ctx context.Context, r Repo, paths []string) ([]Snapshot, error) {
	return e.ListSnapshotsOf(ctx, r, e.hostname, paths)
}

// ListSnapshotsOf lists the snapshots that host made, which is how the server
// lists an agent's snapshots through its own engine when the agent cannot reach
// the repository. The host only selects which snapshots to list; the connection
// is still this engine's own.
func (e *Engine) ListSnapshotsOf(ctx context.Context, r Repo, host string, paths []string) ([]Snapshot, error) {
	rep, err := e.open(ctx, r)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseCtx(ctx, "repository", rep)

	var sources []snapshot.SourceInfo
	if len(paths) == 0 {
		all, err := snapshot.ListSources(ctx, rep)
		if err != nil {
			return nil, err
		}
		for _, s := range all {
			if s.Host == host && s.UserName == Username {
				sources = append(sources, s)
			}
		}
	} else {
		for _, p := range paths {
			path, err := guard.SourcePath(p)
			if err != nil {
				return nil, err
			}
			sources = append(sources, snapshot.SourceInfo{Host: host, UserName: Username, Path: path})
		}
	}

	var out []Snapshot
	for _, si := range sources {
		mans, err := snapshot.ListSnapshots(ctx, rep, si)
		if err != nil {
			return nil, err
		}
		for _, m := range mans {
			out = append(out, Snapshot{
				ID:         string(m.ID),
				Path:       m.Source.Path,
				Start:      m.StartTime.ToTime().Unix(),
				End:        m.EndTime.ToTime().Unix(),
				Bytes:      m.Stats.TotalFileSize,
				Files:      int(m.Stats.TotalFileCount),
				Errors:     int(m.Stats.ErrorCount),
				Incomplete: m.IncompleteReason,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start > out[j].Start })
	return out, nil
}

// ListDirectory lists rel (slash-separated, relative to the snapshot root).
func (e *Engine) ListDirectory(ctx context.Context, r Repo, snapshotID, rel string) ([]DirEntry, error) {
	rep, err := e.open(ctx, r)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseCtx(ctx, "repository", rep)

	entry, err := e.snapshotEntry(ctx, rep, snapshotID, rel)
	if err != nil {
		return nil, err
	}
	dir, ok := entry.(kfs.Directory)
	if !ok {
		return nil, fmt.Errorf("%q is not a directory", rel)
	}
	entries, err := kfs.GetAllEntries(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := make([]DirEntry, 0, len(entries))
	for _, ent := range entries {
		out = append(out, DirEntry{
			Name:    ent.Name(),
			Dir:     ent.IsDir(),
			Size:    ent.Size(),
			ModUnix: ent.ModTime().Unix(),
			Mode:    uint32(ent.Mode()),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Restore writes rel from the snapshot into target on this host. Without
// overwrite the target must be missing or an empty directory, so a restore
// never half-completes over existing data.
func (e *Engine) Restore(ctx context.Context, r Repo, snapshotID, rel, target string, overwrite bool) (RestoreStats, error) {
	target, err := guard.RestoreTarget(target)
	if err != nil {
		return RestoreStats{}, err
	}
	if !overwrite {
		if empty, err := emptyOrMissing(target); err != nil {
			return RestoreStats{}, err
		} else if !empty {
			return RestoreStats{}, fmt.Errorf("restore target %s is not empty; pick an empty directory or enable overwrite", target)
		}
	}
	rep, err := e.open(ctx, r)
	if err != nil {
		return RestoreStats{}, err
	}
	defer tidy.CloseCtx(ctx, "repository", rep)

	entry, err := e.snapshotEntry(ctx, rep, snapshotID, rel)
	if err != nil {
		return RestoreStats{}, err
	}
	return e.restoreTo(ctx, rep, entry, target, overwrite)
}

func (e *Engine) restoreTo(ctx context.Context, rep repo.Repository, entry kfs.Entry, target string, overwrite bool) (RestoreStats, error) {
	if ro, err := readOnly(target); err != nil {
		return RestoreStats{}, fmt.Errorf("restore target %s: %w", target, err)
	} else if ro {
		return RestoreStats{}, fmt.Errorf("%s is mounted read-only in the agent; restore to another directory instead", target)
	}
	out := &restore.FilesystemOutput{
		TargetPath:           target,
		OverwriteDirectories: true,
		OverwriteFiles:       overwrite,
		OverwriteSymlinks:    overwrite,
		// With the capabilities, a failed chown/chmod is a real error. Without
		// them, ownership is skipped on purpose and reported below.
		SkipOwners:             !e.canChown,
		IgnorePermissionErrors: !e.canChown,
		WriteFilesAtomically:   true,
		WriteSparseFiles:       true,
	}
	if err := out.Init(ctx); err != nil {
		return RestoreStats{}, err
	}
	st, err := restore.Entry(ctx, rep, out, entry, restore.Options{
		// 0 would mean a shallow restore (placeholders instead of files).
		RestoreDirEntryAtDepth: math.MaxInt32,
	})
	if err != nil {
		return RestoreStats{}, err
	}
	rs := RestoreStats{
		Bytes:   st.RestoredTotalFileSize,
		Files:   int(st.RestoredFileCount),
		Dirs:    int(st.RestoredDirCount),
		Skipped: int(st.SkippedCount),
	}
	rs.OwnershipSkipped, rs.AsUID, rs.AsGID = !e.canChown, e.uid, e.gid
	return rs, nil
}

// RestoreIdentity says who restored files will belong to, and whether this
// process can restore the ownership recorded in a backup (root, or
// CAP_CHOWN and CAP_FOWNER). When it cannot, they belong to uid:gid.
func (e *Engine) RestoreIdentity() (uid, gid int, canChown bool) {
	return e.uid, e.gid, e.canChown
}

// snapshotEntry opens a snapshot for reading. It does not check which host
// wrote it: reading is harmless, and a restore on another host (the original
// being gone) has to work.
func (e *Engine) snapshotEntry(ctx context.Context, rep repo.Repository, snapshotID, rel string) (kfs.Entry, error) {
	man, err := snapshot.LoadSnapshot(ctx, rep, manifest.ID(snapshotID))
	if err != nil {
		return nil, fmt.Errorf("load snapshot %s: %w", snapshotID, err)
	}
	entry, err := snapshotfs.SnapshotRoot(rep, man)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(strings.Trim(rel, "/"), "/") {
		if part == "" {
			continue
		}
		if part == "." || part == ".." {
			return nil, fmt.Errorf("invalid path %q", rel)
		}
		dir, ok := entry.(kfs.Directory)
		if !ok {
			return nil, fmt.Errorf("%q is not a directory", rel)
		}
		if entry, err = dir.Child(ctx, part); err != nil {
			return nil, fmt.Errorf("%q: %w", rel, err)
		}
	}
	return entry, nil
}

// open opens the repository (see openOnce). When ctx comes from
// WithNetworkRetry it waits and tries again if the network fails.
func (e *Engine) open(ctx context.Context, r Repo) (repo.Repository, error) {
	if ctx.Value(retryKey{}) == nil {
		return e.openOnce(ctx, r)
	}
	var rep repo.Repository
	err := retryTransient(ctx, "open repository "+r.ID, func() (err error) {
		rep, err = e.openOnce(ctx, r)
		return err
	})
	return rep, err
}

// openOnce connects on first use (writing a Kopia config under the engine dir,
// keyed by repository ID and config fingerprint) and opens the repository.
func (e *Engine) openOnce(ctx context.Context, r Repo) (repo.Repository, error) {
	if err := r.Config.Validate(); err != nil {
		return nil, err
	}
	ctx = e.countTraffic(ctx, r)
	cfgFile, dir, err := e.connect(ctx, r)
	if err != nil {
		return nil, err
	}
	rep, err := repo.Open(e.recordPacks(ctx, r.ID), cfgFile, r.Password, &repo.Options{})
	if err != nil {
		return nil, fmt.Errorf("open repository: %w", err)
	}
	recordIdentity(dir, rep)
	e.noteSizes(ctx, r.ID, rep)
	return rep, nil
}

// connect makes sure the repository's Kopia config exists and is up to date,
// one repository at a time.
func (e *Engine) connect(ctx context.Context, r Repo) (cfgFile, dir string, err error) {
	e.connMu.Lock()
	defer e.connMu.Unlock()
	dir = filepath.Join(e.dir, r.ID+"-"+r.Config.Fingerprint())
	cfgFile = filepath.Join(dir, "repository.config")
	if _, err := os.Stat(cfgFile); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", "", err
		}
		st, err := storage(ctx, r.Config, false)
		if err != nil {
			return "", "", err
		}
		err = repo.Connect(ctx, cfgFile, st, r.Password, &repo.ConnectOptions{
			ClientOptions:  repo.ClientOptions{Hostname: e.hostname, Username: Username, ReadOnly: e.readOnly},
			CachingOptions: e.cachingFor(dir),
		})
		tidy.CloseCtx(ctx, "storage", st)
		if err != nil {
			return "", "", fmt.Errorf("connect to repository: %w", err)
		}
		// Not from under an operation that may still be using the old one.
		if e.Overlapping == nil || !e.Overlapping() {
			e.adoptCache(ctx, r, dir, cfgFile)
		}
	} else if err != nil {
		return "", "", err
	}
	if err := syncCaching(ctx, cfgFile, e.cachingFor(dir)); err != nil {
		return "", "", fmt.Errorf("set up the repository cache: %w", err)
	}
	return cfgFile, dir, nil
}

func storage(ctx context.Context, c repocfg.Config, create bool) (blob.Storage, error) {
	return storageListing(ctx, c, create, 0)
}

// storageListing is storage with the number of folders listed at once over
// SFTP; 0 keeps Kopia's default of one.
func storageListing(ctx context.Context, c repocfg.Config, create bool, listParallelism int) (blob.Storage, error) {
	st, err := newStorage(ctx, c, create, listParallelism)
	if err != nil {
		return nil, err
	}
	return counted(ctx, st), nil
}

func newStorage(ctx context.Context, c repocfg.Config, create bool, listParallelism int) (blob.Storage, error) {
	switch c.Kind {
	case repocfg.KindSFTP:
		s := c.SFTP
		host, knownHosts, err := sftpEndpoint(ctx, s.Host, s.Port, s.KnownHosts)
		if err != nil {
			return nil, err
		}
		return sftp.New(ctx, &sftp.Options{
			Path:           s.Path,
			Host:           host,
			Port:           s.Port,
			Username:       s.User,
			Password:       s.Password,
			Keyfile:        s.KeyFile,
			KnownHostsData: knownHosts,
			Options:        sharded.Options{ListParallelism: listParallelism},
		}, create)
	case repocfg.KindS3:
		s := c.S3
		return s3.New(ctx, &s3.Options{
			BucketName:      s.Bucket,
			Prefix:          s.Prefix,
			Endpoint:        s.Endpoint,
			Region:          s.Region,
			AccessKeyID:     s.AccessKeyID,
			SecretAccessKey: s.SecretAccessKey,
			DoNotUseTLS:     s.Insecure,
		}, create)
	case repocfg.KindFilesystem:
		if create {
			if err := os.MkdirAll(c.Filesystem.Path, 0o700); err != nil {
				return nil, err
			}
		}
		return filesystem.New(ctx, &filesystem.Options{Path: c.Filesystem.Path}, create)
	}
	return nil, fmt.Errorf("unknown repository kind %q", c.Kind)
}

func optInt(n int) *policy.OptionalInt {
	v := policy.OptionalInt(n)
	return &v
}
