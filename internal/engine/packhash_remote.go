package engine

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"sync"

	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/sharded"
	"github.com/kopia/kopia/repo/format"
	pkgsftp "github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// hashPerCommand keeps a command line short: some storage services limit it.
const hashPerCommand = 50

// hashCommands are tried in this order: Linux, then BSD and rsync.net.
var hashCommands = []string{"sha256sum", "sha256"}

// HashPacks has the storage compute the SHA-256 of packs without downloading
// them: an SFTP server through a command, a local disk by reading it here.
// unsupported says why that cannot be done, and is "" when it was.
func (e *Engine) HashPacks(ctx context.Context, r Repo, ids []string) (sums []PackSum, unsupported string, err error) {
	if err := r.Config.Validate(); err != nil {
		return nil, "", err
	}
	for _, id := range ids {
		if !isPack(blob.ID(id)) || !kopiaBlob(blob.ID(id)) {
			return nil, "", fmt.Errorf("%q is not a pack", id)
		}
	}
	ctx = e.countTraffic(ctx, r)
	switch r.Config.Kind {
	case repocfg.KindSFTP:
		return hashOverSSH(ctx, *r.Config.SFTP, ids)
	case repocfg.KindFilesystem:
		st, err := storage(ctx, r.Config, false)
		if err != nil {
			return nil, "", err
		}
		defer tidy.CloseCtx(ctx, "storage", st)
		var mu sync.Mutex
		inParallel(ctx, packParallelism, ids, func(id string) {
			sum := readSum(ctx, st, blob.ID(id))
			mu.Lock()
			sums = append(sums, sum)
			mu.Unlock()
		})
		return sums, "", ctx.Err()
	}
	return nil, "this kind of storage cannot compute checksums", nil
}

// remoteHasher runs a checksum command on an SFTP server.
type remoteHasher struct {
	cli     *ssh.Client
	sftp    *pkgsftp.Client
	cfg     repocfg.SFTP
	shards  *sharded.Parameters
	command string
}

func hashOverSSH(ctx context.Context, cfg repocfg.SFTP, ids []string) ([]PackSum, string, error) {
	cli, closeSSH, err := dialSSH(ctx, cfg)
	if err != nil {
		return nil, "", err
	}
	defer closeSSH()
	defer context.AfterFunc(ctx, closeSSH)() // a cancelled verify ends the command
	ftp, err := pkgsftp.NewClient(cli)
	if err != nil {
		return nil, "", fmt.Errorf("start sftp: %w", err)
	}
	defer func() { _ = ftp.Close() }()
	h := &remoteHasher{cli: cli, sftp: ftp, cfg: cfg, shards: &sharded.Parameters{}}
	b, err := h.read(sharded.ParametersFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "the storage does not say how its folders are laid out", nil
	}
	if err == nil {
		err = h.shards.Load(bytes.NewReader(b))
	}
	if err != nil {
		return nil, "", fmt.Errorf("read how the storage's folders are laid out: %w", err)
	}
	why, err := h.probe()
	if err != nil || why != "" {
		return nil, why, errors.Join(err, ctx.Err())
	}
	var out []PackSum
	for len(ids) > 0 {
		n := min(hashPerCommand, len(ids))
		sums, err := h.hash(ids[:n])
		if err != nil {
			return nil, "", errors.Join(ctx.Err(), err)
		}
		out, ids = append(out, sums...), ids[n:]
	}
	return out, "", ctx.Err()
}

// read reads a small file at the top of the repository over SFTP.
func (h *remoteHasher) read(name string) ([]byte, error) {
	f, err := h.sftp.Open(path.Join(h.cfg.Path, name))
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	_, err = b.ReadFrom(f)
	return b.Bytes(), errors.Join(err, f.Close())
}

// probe finds a command that gives the right checksum of a small file. The
// answer is compared with the same file read over SFTP, so a server that
// runs commands somewhere else, or not at all, is found out here.
func (h *remoteHasher) probe() (why string, err error) {
	name := string(format.KopiaRepositoryBlobID) + sharded.CompleteBlobSuffix
	b, err := h.read(name)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", name, err)
	}
	s := newPackSink()
	_, _ = s.Write(b) // a hash never fails
	for _, cmd := range hashCommands {
		out, problem, err := h.run(cmd, []string{name})
		if err != nil {
			return "", err
		}
		switch got := sumIn(out, name); {
		case bytes.Equal(got, s.sha.Sum(nil)):
			h.command = cmd
			return "", nil
		case got != nil:
			why = cmd + " on the server gave a wrong checksum for a test file; if commands there see other paths than SFTP does, set the path over SSH"
		case why == "":
			why = "the server does not compute checksums"
			if problem != "" {
				why += " (" + problem + ")"
			}
		}
	}
	return why, nil
}

func (h *remoteHasher) hash(ids []string) ([]PackSum, error) {
	names := make([]string, len(ids))
	for i, id := range ids {
		dir, file := h.shards.GetShardDirectoryAndBlob("", blob.ID(id))
		names[i] = path.Join(dir, string(file)+sharded.CompleteBlobSuffix)
	}
	out, problem, err := h.run(h.command, names)
	if err != nil {
		return nil, err
	}
	sums := make([]PackSum, len(ids))
	for i, id := range ids {
		sums[i] = PackSum{ID: id, SHA256: sumIn(out, names[i])}
		if sums[i].SHA256 != nil {
			continue
		}
		switch _, err := h.sftp.Stat(path.Join(h.cfg.Path, names[i])); {
		case errors.Is(err, fs.ErrNotExist):
			sums[i].Missing = true
		case err != nil:
			return nil, fmt.Errorf("look for pack %s: %w", id, err)
		default:
			sums[i].Problem = "the storage server could not read it"
			if problem != "" {
				sums[i].Problem += ": " + problem
			}
		}
	}
	return sums, nil
}

// run runs a checksum command on files of the repository. problem is what the
// server said when the command failed, which one unreadable file is enough for;
// err is only for a connection that broke.
func (h *remoteHasher) run(cmd string, names []string) (out, problem string, err error) {
	ses, err := h.cli.NewSession()
	if err != nil {
		var refused *ssh.OpenChannelError
		if errors.As(err, &refused) {
			return "", "commands are not allowed", nil
		}
		return "", "", fmt.Errorf("start a command: %w", err)
	}
	defer func() { _ = ses.Close() }()
	root := h.cfg.Path
	if h.cfg.ShellPath != "" {
		root = h.cfg.ShellPath
	}
	line := cmd
	for _, n := range names {
		line += " " + shellQuote(path.Join(root, n))
	}
	var stdout, stderr bytes.Buffer
	ses.Stdout, ses.Stderr = &stdout, &stderr
	err = ses.Run(line)
	if err == nil {
		return stdout.String(), "", nil
	}
	problem, _, _ = strings.Cut(strings.TrimSpace(stderr.String()), "\n")
	var exit *ssh.ExitError
	var noStatus *ssh.ExitMissingError
	switch {
	case errors.As(err, &exit):
	case errors.As(err, &noStatus), strings.Contains(err.Error(), "command "+cmd) && strings.HasSuffix(err.Error(), " failed"):
		// The server closed the command, or refused to start it. When the whole
		// connection is gone instead, nothing more can be asked.
		if _, _, kerr := h.cli.SendRequest("keepalive@openssh.com", true, nil); kerr != nil {
			return "", "", fmt.Errorf("the connection was lost during a command: %w", kerr)
		}
		if problem == "" {
			problem = "commands are not allowed"
		}
	default:
		return "", "", fmt.Errorf("run a command: %w", err)
	}
	if len(problem) > 200 {
		problem = problem[:200]
	}
	return stdout.String(), problem, nil
}

var (
	sum256    = regexp.MustCompile(`(?:^|[^0-9a-f])([0-9a-f]{64})(?:$|[^0-9a-f])`)
	plainPath = regexp.MustCompile(`^[A-Za-z0-9._/@%+=:,][A-Za-z0-9._/@%+=:,-]*$`)
)

// sumIn finds the checksum of the file called name, a path relative to the
// repository, in the output of sha256sum ("<sum>  <path>") or sha256
// ("SHA256 (<path>) = <sum>"). nil when it is not there.
func sumIn(out, name string) []byte {
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if !strings.HasSuffix(line, "/"+name) && !strings.HasSuffix(line, " "+name) && !strings.Contains(line, name+") =") {
			continue
		}
		if m := sum256.FindStringSubmatch(line); m != nil {
			b, _ := hex.DecodeString(m[1]) // the pattern is hex
			return b
		}
	}
	return nil
}

// shellQuote quotes a path for a shell. Plain ones are left alone: a storage
// service's command line may not be a full shell.
func shellQuote(p string) string {
	if strings.HasPrefix(p, "-") {
		p = "./" + p
	}
	if plainPath.MatchString(p) {
		return p
	}
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}
