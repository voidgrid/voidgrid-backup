package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/costs"
	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

const (
	trafficFeature  = "traffic"
	trafficSinceKey = "traffic_since"
	// indexShare: a verify downloads the repository's index, taken to be about
	// one byte in this many of what is stored.
	indexShare = 5000
)

// serverEpoch names this start of the server, for the counts of its own engine.
var serverEpoch = rand.Text()

var trafficMonth = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

func thisMonth() string { return time.Now().UTC().Format("2006-01") }

// collectTraffic saves what an agent has downloaded from storages since it
// started. features is what it said it can do.
func (c *Controller) collectTraffic(ctx context.Context, a catalog.Agent, cl agentpb.AgentClient, features []string) {
	if !slices.Contains(features, trafficFeature) {
		c.noTraffic.Store(a.ID, true)
		return
	}
	c.noTraffic.Delete(a.ID)
	resp, err := cl.Traffic(ctx, &agentpb.TrafficRequest{})
	if err != nil {
		slog.Warn("collect download counts; tried again at the next check", "agent", a.Name, "err", err)
		return
	}
	for _, m := range resp.GetMonths() {
		c.saveTraffic(ctx, m.GetRepositoryId(), m.GetMonth(), a.ID, resp.GetEpoch(),
			costs.Traffic{
				Usage: costs.Usage{Down: m.GetDown(), Writes: m.GetWrites(), Reads: m.GetReads()},
				Packs: costs.Usage{Down: m.GetPackDown(), Writes: m.GetPackWrites(), Reads: m.GetPackReads()}})
	}
	c.countingSince(ctx)
}

// collectOwnTraffic saves what the server's own engine has downloaded.
func (c *Controller) collectOwnTraffic(ctx context.Context) {
	if c.Engine == nil {
		return
	}
	for _, m := range c.Engine.Traffic() {
		c.saveTraffic(ctx, m.RepoID, m.Month, ServerHost, serverEpoch, costs.Traffic{
			Usage: costs.Usage{Down: m.Down, Writes: m.Writes, Reads: m.Reads},
			Packs: costs.Usage{Down: m.PackDown, Writes: m.PackWrites, Reads: m.PackReads}})
	}
	c.countingSince(ctx)
}

func (c *Controller) saveTraffic(ctx context.Context, repoID, month, source, epoch string, u costs.Traffic) {
	if !trafficMonth.MatchString(month) || min(u.Down, u.Writes, u.Reads, u.Packs.Down, u.Packs.Writes, u.Packs.Reads) < 0 {
		return
	}
	if err := c.Catalog.SaveTraffic(ctx, repoID, month, source, epoch, u); err != nil && ctx.Err() == nil {
		slog.Warn("save download counts", "repo", repoID, "err", err)
	}
}

// countingSince notes when downloads were first counted, once.
func (c *Controller) countingSince(ctx context.Context) {
	if v, err := c.Catalog.GetSetting(ctx, trafficSinceKey); err != nil || v != "" {
		return
	}
	if err := c.Catalog.SetSetting(ctx, trafficSinceKey, time.Now().UTC().Format(time.RFC3339)); err != nil {
		slog.Warn("note when counting began", "err", err)
	}
}

// accountLogin tells repositories of one storage account apart from others',
// as well as their settings can: "" when they cannot.
func accountLogin(cfg repocfg.Config) string {
	switch {
	case cfg.SFTP != nil:
		host := strings.ToLower(cfg.SFTP.Host)
		if strings.HasSuffix(host, ".your-storagebox.de") {
			return "sftp|" + host // each box has its own address, sub-accounts share it
		}
		return "sftp|" + host + "|" + cfg.SFTP.User
	case cfg.S3 != nil:
		return "s3|" + strings.ToLower(cfg.S3.Endpoint) + "|" + cfg.S3.AccessKeyID
	}
	return ""
}

func storageHost(cfg repocfg.Config) string {
	switch {
	case cfg.SFTP != nil:
		return cfg.SFTP.Host
	case cfg.S3 != nil:
		return cfg.S3.Endpoint
	}
	return ""
}

// sameLogin is the account of another repository with the same login.
func (c *Controller) sameLogin(ctx context.Context, repo catalog.Repository) (catalog.StorageAccount, bool, error) {
	login := accountLogin(repo.Config)
	if login == "" {
		return catalog.StorageAccount{}, false, nil
	}
	accounts, err := c.Catalog.ListStorageAccounts(ctx)
	if err != nil {
		return catalog.StorageAccount{}, false, err
	}
	repos, err := c.Catalog.ListRepositories(ctx)
	if err != nil {
		return catalog.StorageAccount{}, false, err
	}
	for _, r := range repos {
		if r.ID == repo.ID || accountLogin(r.Config) != login {
			continue
		}
		for _, a := range accounts {
			if slices.Contains(a.Repositories, r.ID) {
				return a, true, nil
			}
		}
	}
	return catalog.StorageAccount{}, false, nil
}

// suggestPrices is what the form starts with for a repository without an
// account, and the shipped entries that fit its address.
func suggestPrices(cfg repocfg.Config) (costs.Prices, string, []costs.Shipped) {
	fit := costs.ForHost(storageHost(cfg))
	switch {
	case cfg.Filesystem != nil:
		s, _ := costs.ShippedByID("self-hosted")
		return s.Prices, "Local disk", nil
	case len(fit) == 1:
		return fit[0].Prices, fit[0].Name, fit
	case len(fit) > 1:
		// The address does not say which plan it is, so its size and price
		// stay unknown until one is chosen.
		p := fit[0].Prices
		p.Monthly, p.PlanGB, p.Provider = nil, 0, ""
		name, _, _ := strings.Cut(fit[0].Name, ",")
		return p, name, fit
	}
	return costs.Prices{Kind: costs.PerGB, Currency: "USD", GB: costs.DecimalGB}, storageHost(cfg), nil
}

// accountForNew puts a new repository on the account with the same login, or
// on a new one when its provider is known. Nothing depends on it, so a failure
// is only logged.
func (c *Controller) accountForNew(ctx context.Context, repo catalog.Repository) {
	a, ok, err := c.sameLogin(ctx, repo)
	if err == nil && !ok {
		p, name, fit := suggestPrices(repo.Config)
		if len(fit) == 0 {
			return
		}
		a = catalog.StorageAccount{Name: name, Prices: p}
		a, err = c.saveAccount(ctx, a, true)
	}
	if err == nil {
		err = c.Catalog.SetRepositoryAccount(ctx, repo.ID, a.ID)
	}
	if err != nil {
		slog.Warn("prices for the new repository", "repo", repo.ID, "err", err)
	}
}

// saveAccount checks and saves an account, giving a new one its ID. With
// rename a name that is taken gets a number.
func (c *Controller) saveAccount(ctx context.Context, a catalog.StorageAccount, rename bool) (catalog.StorageAccount, error) {
	if a.Name = strings.TrimSpace(a.Name); a.Name == "" || len(a.Name) > 100 {
		return a, errors.New("enter a name of up to 100 characters")
	}
	if err := a.Prices.Validate(); err != nil {
		return a, err
	}
	all, err := c.Catalog.ListStorageAccounts(ctx)
	if err != nil {
		return a, err
	}
	taken := func(name string) bool {
		return slices.ContainsFunc(all, func(o catalog.StorageAccount) bool { return o.Name == name && o.ID != a.ID })
	}
	for base, n := a.Name, 2; taken(a.Name); n++ {
		if !rename {
			return a, errors.New("another account has that name")
		}
		a.Name = base + " " + strconv.Itoa(n)
	}
	if a.ID == "" {
		if a.ID, err = newAgentID(); err != nil {
			return a, err
		}
	}
	return a, c.Catalog.SaveStorageAccount(ctx, a)
}

// accountUse is how much of an account is used, by what this server knows.
type accountUse struct {
	Stored     int64
	Oldest     time.Time // of the measurements Stored is made of
	Unmeasured []string  // repositories not in Stored
	Used       costs.Usage
	Classes    []costs.ClassUse // the part of both that is in a class
}

// month is what storing it costs in a month, and spent its downloads and
// requests.
func (u accountUse) month(p costs.Prices) costs.Amount { return p.MonthOf(u.Stored, u.Classes) }

func (u accountUse) spent(p costs.Prices) costs.Amount { return p.UsedOf(u.Stored, u.Used, u.Classes) }

func (c *Controller) accountUse(ctx context.Context, a catalog.StorageAccount) (accountUse, error) {
	var u accountUse
	traffic, err := c.Catalog.Traffic(ctx, thisMonth())
	if err != nil {
		return u, err
	}
	for _, id := range a.Repositories {
		repo, err := c.Catalog.Repository(ctx, id)
		if err != nil {
			return u, err
		}
		u.Used = u.Used.Add(traffic[id].Usage)
		in := costs.ClassUse{Class: repo.Config.DataClass(), Used: traffic[id].Packs}
		st, ok, err := c.RepoStats(ctx, id)
		if err != nil {
			return u, err
		}
		if ok && in.Class != "" {
			if in.Stored, err = c.classStored(ctx, id, st); err != nil {
				return u, err
			}
		}
		if in.Class != "" {
			u.Classes = addClassUse(u.Classes, in)
		}
		if !ok {
			u.Unmeasured = append(u.Unmeasured, repo.Name)
			continue
		}
		u.Stored += max(st.StoredBytes, 0)
		if u.Oldest.IsZero() || st.At.Before(u.Oldest) {
			u.Oldest = st.At
		}
	}
	return u, nil
}

// pricing estimates what operations on one repository cost. Its zero value,
// for a repository without prices, estimates nothing.
type pricing struct {
	Account   catalog.StorageAccount
	use       accountUse
	s3        bool
	pack      int64
	chunk     int64
	class     string // of the repository's data packs
	hasPrices bool
}

func (c *Controller) pricing(ctx context.Context, repo catalog.Repository) (pricing, error) {
	a, err := c.Catalog.RepositoryAccount(ctx, repo.ID)
	if errors.Is(err, catalog.ErrNotFound) {
		return pricing{}, nil
	} else if err != nil {
		return pricing{}, err
	}
	p := pricing{Account: a, s3: repo.Config.Kind == repocfg.KindS3, class: repo.Config.DataClass(), hasPrices: true,
		pack: int64(max(repo.Config.PackMiB, 0)) << 20, chunk: int64(max(repo.Config.ChunkKiB, 0)) << 10}
	if p.pack == 0 {
		p.pack = repocfg.DefaultPackMiB << 20
	}
	if p.chunk == 0 {
		p.chunk = repocfg.DefaultChunkKiB << 10
	}
	p.use, err = c.accountUse(ctx, a)
	return p, err
}

// pageCost is pricing for a page, which shows no estimate when it fails.
func (c *Controller) pageCost(ctx context.Context, repoID string) pricing {
	repo, err := c.Catalog.Repository(ctx, repoID)
	if err != nil {
		return pricing{}
	}
	p, err := c.pricing(ctx, repo)
	if err != nil {
		slog.Warn("estimate costs", "repo", repoID, "err", err)
		return pricing{}
	}
	return p
}

// costEstimate is what a page says about the cost of one operation.
type costEstimate struct {
	Show   bool
	Text   string
	Left   string // of the free downloads
	Above  bool   // over the amount to warn at: it has to be confirmed
	Limit  string // that amount
	Micros int64
	Known  bool
}

// estimate is the cost of op, on files in class, "" for Standard.
func (p pricing) estimate(op costs.Usage, class string) costEstimate {
	if !p.hasPrices {
		return costEstimate{}
	}
	if !p.s3 {
		op.Writes, op.Reads = 0, 0
	}
	prices := p.Account.Prices
	a := prices.OperationOf(p.use.Stored, p.use.Used, p.use.Classes, op, class)
	e := costEstimate{Show: true, Micros: a.Micros, Known: a.Known(), Above: prices.Above(a)}
	switch {
	case !a.Known():
		e.Text = "Unknown (not entered: " + strings.Join(a.Missing, ", ") + ")"
	case a.Micros == 0:
		e.Text = "free"
	default:
		e.Text = a.Text(prices.Currency)
	}
	if free := prices.Allowance(p.use.Stored); free > 0 && !prices.FreeDownloads() {
		e.Left = HumanBytes(max(free-p.use.Used.Down, 0)) + " of free downloads left this month"
	}
	if e.Above {
		e.Limit = costs.Amount{Micros: *prices.WarnAbove}.Text(prices.Currency)
	}
	return e
}

// Read estimates downloading that much in whole packs.
func (p pricing) Read(bytes int64) costEstimate {
	return p.estimate(costs.Usage{Down: bytes, Reads: bytes/max(p.pack, 1) + 1}, p.class)
}

// Restore estimates restoring files, which are fetched piece by piece.
func (p pricing) Restore(bytes int64, files int) costEstimate {
	return p.estimate(costs.Usage{Down: bytes, Reads: bytes/max(p.chunk, 1) + int64(files) + 1}, p.class)
}

// verifyCost estimates a verify of a whole repository.
func (c *Controller) verifyCost(ctx context.Context, repo catalog.Repository, p pricing, readAll bool) costEstimate {
	if !p.hasPrices {
		return costEstimate{}
	}
	var size int64
	if st, ok, _ := c.RepoStats(ctx, repo.ID); ok {
		size = st.StoredBytes
	}
	runs, _ := c.Catalog.ListVerifyRuns(ctx, repo.ID, 10)
	if i := slices.IndexFunc(runs, func(r catalog.VerifyRun) bool { return r.Bytes > 0 }); i >= 0 {
		size = runs[i].Bytes
	}
	if size == 0 {
		return costEstimate{Show: true, Text: "Unknown until the repository is measured or verified"}
	}
	if readAll {
		return p.Read(size)
	}
	op := costs.Usage{Down: size / indexShare, Reads: 100, Writes: size/p.pack/1000 + 2}
	if len(runs) > 0 && runs[0].Sampled {
		op.Down += size / 100 * int64(c.VerifyPercent(ctx, repo.ID))
	}
	return p.estimate(op, "") // the index is in Standard
}

// costRefused says why an operation is not started: it costs more than the
// amount to warn at and the form did not confirm that. The form sends what it
// showed, so an estimate that has grown since is asked about again.
func costRefused(r *http.Request, e costEstimate) string {
	if !e.Above {
		return ""
	}
	seen, err := strconv.ParseInt(r.FormValue("cost_ok"), 10, 64)
	if err == nil && seen > 0 && e.Micros-seen <= seen/10 {
		return ""
	}
	return fmt.Sprintf("Not started: it would cost about %s, above your warning of %s. Tick the box next to the button to confirm.", e.Text, e.Limit)
}

// snapshotSize is the source size and number of files of one backup.
func (c *Controller) snapshotSize(ctx context.Context, jobID, snapshotID string) (int64, int, bool) {
	snaps, err := c.Snapshots(ctx, jobID)
	if err != nil {
		return 0, 0, false
	}
	for _, s := range snaps {
		if s.ID == snapshotID {
			return s.Bytes, s.Files, true
		}
	}
	return 0, 0, false
}

// restoreCost estimates restoring a whole backup, the most a restore from it
// can cost.
func (c *Controller) restoreCost(ctx context.Context, job catalog.Job, snapshotID string) costEstimate {
	p := c.pageCost(ctx, job.RepositoryID)
	if !p.hasPrices {
		return costEstimate{}
	}
	size, files, ok := c.snapshotSize(ctx, job.ID, snapshotID)
	if !ok {
		return costEstimate{Show: true, Text: "Unknown (the size of this backup is not known)"}
	}
	return p.Restore(size, files)
}

// repoMonth is one repository's share of its account's month: its own part of
// what is in a class, and by size of the rest. All prices are known.
func (c *Controller) repoMonth(ctx context.Context, repo catalog.Repository, p pricing, st RepoStats) costs.Amount {
	prices := p.Account.Prices
	all, rest, own := p.use.month(prices).Micros, p.use.Stored, st.StoredBytes
	var inClass costs.Amount
	if prices.Kind == costs.PerGB {
		for _, u := range p.use.Classes {
			all, rest = all-prices.ClassMonth(u).Micros, rest-u.Stored
		}
		if p.class != "" {
			n, err := c.classStored(ctx, repo.ID, st)
			if err != nil {
				return costs.Amount{Missing: []string{"what is stored"}}
			}
			own, inClass = own-n, prices.ClassMonth(costs.ClassUse{Class: p.class, Stored: n})
		}
	}
	if rest > 0 {
		inClass.Micros += int64(float64(all) * float64(own) / float64(rest))
	}
	return inClass
}
