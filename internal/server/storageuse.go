package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/costs"
	"github.com/voidgrid/voidgrid-backup/internal/engine"
	"github.com/voidgrid/voidgrid-backup/internal/notify"
	"github.com/voidgrid/voidgrid-backup/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

const (
	spaceFeature = "storage-space"
	// readingAgain is the wait after a reading that failed, and readingLate
	// when having none is a problem of its own.
	readingAgain = time.Hour
	readingLate  = 3 * 24 * time.Hour
	// listAfter is how old the last listing of a repository's storage may be.
	listAfter = 7 * 24 * time.Hour
	graphDays = 90
)

func readingKey(accountID string) string { return "reading:" + accountID }

// readingFailure is why an account could not be read, and when to try again.
type readingFailure struct {
	why   string
	again time.Time
}

// startReadings reads how full each storage account is, once a day.
func (c *Controller) startReadings(ctx context.Context, now time.Time) {
	accounts, err := c.Catalog.ListStorageAccounts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("scheduler: list storage accounts", "err", err)
		}
		return
	}
	for _, a := range accounts {
		if f, ok := c.readingFailure(a.ID); len(a.Repositories) == 0 || ok && now.Before(f.again) || c.IsRunning(readingKey(a.ID)) {
			continue
		}
		last, err := c.Catalog.ListReadings(ctx, a.ID, 1)
		if err != nil {
			slog.Error("scheduler: last reading", "account", a.Name, "err", err)
			continue
		}
		if len(last) > 0 && sameDay(last[0].At, now) {
			continue
		}
		go func() {
			if err := c.ReadAccount(context.WithoutCancel(ctx), a.ID); err != nil && !errors.Is(err, ErrRunning) {
				slog.Warn("read how full a storage account is; tried again in an hour", "account", a.Name, "err", err)
			}
		}()
	}
}

func sameDay(a, b time.Time) bool {
	return a.Local().Format(time.DateOnly) == b.Local().Format(time.DateOnly)
}

func (c *Controller) readingFailure(accountID string) (readingFailure, bool) {
	v, ok := c.readingFailures.Load(accountID)
	if !ok {
		return readingFailure{}, false
	}
	return v.(readingFailure), true
}

// ReadAccount measures how full an account is now, saves that, and warns when
// it has to.
func (c *Controller) ReadAccount(ctx context.Context, accountID string) error {
	if !c.inflight.start(readingKey(accountID)) {
		return ErrRunning
	}
	defer c.inflight.done(readingKey(accountID))
	r, err := c.measureAccount(ctx, accountID)
	if err == nil {
		err = c.Catalog.AddReading(ctx, accountID, r)
	}
	if err != nil {
		c.readingFailures.Store(accountID, readingFailure{why: runError(err), again: time.Now().Add(readingAgain)})
		return err
	}
	c.readingFailures.Delete(accountID)
	c.warnAccount(ctx, accountID)
	return nil
}

func (c *Controller) measureAccount(ctx context.Context, accountID string) (costs.Reading, error) {
	r := costs.Reading{At: time.Now()}
	a, err := c.Catalog.StorageAccount(ctx, accountID)
	if err != nil {
		return r, err
	}
	var repos []catalog.Repository
	for _, id := range a.Repositories {
		repo, err := c.Catalog.Repository(ctx, id)
		if err != nil {
			return r, err
		}
		if !repo.InitializedAt.IsZero() {
			repos = append(repos, repo)
		}
	}
	if len(repos) == 0 {
		return r, errors.New("none of its repositories is set up")
	}

	unknown := false
	for _, repo := range repos {
		st, ok, err := c.RepoStats(ctx, repo.ID)
		if err != nil {
			return r, err
		}
		if !ok || time.Since(st.At) > listAfter {
			if fresh, err := c.RefreshRepoStats(ctx, repo.ID); err == nil {
				st, ok = fresh, true
			} else {
				slog.Warn("list a repository's storage for the daily reading", "repo", repo.Name, "err", err)
			}
		}
		unknown = unknown || !ok
		r.Ours += st.StoredBytes
	}
	if unknown {
		r.Ours = 0
	}

	// One answer per login is enough; a second repository only stands in when
	// the first cannot be asked.
	asked := map[string]bool{}
	failed := map[string]error{}
	for _, repo := range repos {
		if repo.Config.Kind == repocfg.KindS3 {
			continue
		}
		key := accountLogin(repo.Config)
		if key == "" {
			key = repo.ID // a directory: its disk is known only once asked
		}
		if asked[key] {
			continue
		}
		total, avail, err := c.storageSpace(ctx, repo)
		if err != nil {
			failed[key] = fmt.Errorf("%s: %w", repo.Name, err)
			continue
		}
		asked[key] = true
		delete(failed, key)
		if total <= 0 {
			continue
		}
		if r.Total != 0 && r.Total != total {
			r.Note = "Its repositories are on storages of different sizes. Put them on separate accounts, or only one of them is watched."
		}
		if r.Total == 0 || float64(avail)/float64(total) < float64(r.Total-r.Used)/float64(r.Total) {
			r.Total, r.Used = total, max(total-avail, 0) // the fuller one
		}
	}
	for _, err := range failed {
		return r, err
	}
	if r.Total == 0 && unknown {
		return r, errors.New("a repository could not be measured")
	}
	return r, nil
}

// storageSpace asks the storage of a repository for its size and free space.
func (c *Controller) storageSpace(ctx context.Context, repo catalog.Repository) (total, avail int64, err error) {
	at, err := c.verifyPlace(ctx, repo)
	if err != nil {
		return 0, 0, err
	}
	release, err := c.storageSlot(ctx, repo)
	if err != nil {
		return 0, 0, err
	}
	defer release()
	if at.ID == ServerHost {
		er, err := serverRepo(repo)
		if err != nil {
			return 0, 0, err
		}
		ctx, cancel := context.WithTimeout(ctx, browseTimeout)
		defer cancel()
		return c.Engine.StorageSpace(ctx, er)
	}
	if err := c.requireFeature(ctx, at, spaceFeature, "tell how full its storage is"); err != nil {
		return 0, 0, err
	}
	resp, err := withAgentFrom(ctx, c, at, browseTimeout, func(ctx context.Context, cl agentpb.AgentClient) (*agentpb.StorageSpaceResponse, error) {
		return cl.StorageSpace(ctx, &agentpb.StorageSpaceRequest{Repository: toProtoRepo(repo, at.ID)})
	})
	return resp.GetTotal(), resp.GetAvail(), err
}

// What a repository stores is its last listing, moved on by the packs recorded
// since: RepoStats.Unrecorded is the part of the listing that has no record,
// and the rest is the sum of the records.

// updateStats changes a repository's saved measurement.
func (c *Controller) updateStats(ctx context.Context, repoID string, change func(st *RepoStats, recorded int64)) error {
	ctx = context.WithoutCancel(ctx)
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	st, _, err := c.savedStats(ctx, repoID)
	if err != nil {
		return err
	}
	recorded, err := c.Catalog.PackBytes(ctx, repoID)
	if err != nil {
		return err
	}
	change(&st, recorded)
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return c.Catalog.SetSetting(ctx, repoStatsKey(repoID), string(b))
}

// storedAfterVerify takes over what a verify of a whole repository listed.
func (c *Controller) storedAfterVerify(ctx context.Context, repoID string, packs []engine.PackInfo) {
	var listed int64
	n := int64(0)
	for _, p := range packs {
		if p.Stored {
			listed, n = listed+p.Size, n+1
		}
	}
	if err := c.updateStats(ctx, repoID, func(st *RepoStats, recorded int64) {
		if st.Blobs == 0 {
			st.Blobs = n
		}
		st.StoredBytes = listed + st.Other
		st.Unrecorded, st.Counted, st.At = st.StoredBytes-recorded, true, time.Now()
	}); err != nil {
		slog.Warn("save what a repository stores", "repo", repoID, "err", err)
	}
}

// packsNowRecorded keeps the total when packs that were there all along get
// their first record.
func (c *Controller) packsNowRecorded(ctx context.Context, repoID string, bytes int64) {
	if _, ok, err := c.savedStats(ctx, repoID); bytes == 0 || !ok || err != nil {
		return
	}
	if err := c.updateStats(ctx, repoID, func(st *RepoStats, _ int64) { st.Unrecorded -= bytes }); err != nil {
		slog.Warn("save what a repository stores", "repo", repoID, "err", err)
	}
}

// accountSpace is how full an account is, for pages and warnings.
type accountSpace struct {
	costs.Space
	Ours      int64
	OursKnown bool
	Last      *costs.Reading // nil before the first
	Readings  []costs.Reading
	Growth    costs.Growth
	Level     int
	Late      bool   // no reading for days
	Failure   string // why the last try failed

	HasBudget     bool
	Budget        costs.Amount // the limit
	Spent         costs.Amount
	BudgetPercent float64 // negative when not known
	BudgetLevel   int
}

func (c *Controller) accountSpace(ctx context.Context, a catalog.StorageAccount) (accountSpace, error) {
	s := accountSpace{BudgetPercent: -1}
	use, err := c.accountUse(ctx, a)
	if err != nil {
		return s, err
	}
	s.Ours, s.OursKnown = use.Stored, len(use.Unmeasured) == 0
	if s.Readings, err = c.Catalog.ListReadings(ctx, a.ID, graphDays); err != nil {
		return s, err
	}
	now := costs.Reading{Ours: use.Stored}
	since := a.CreatedAt
	if n := len(s.Readings); n > 0 {
		s.Last = &s.Readings[n-1]
		since, now.Total, now.Used = s.Last.At, s.Last.Total, s.Last.Used
	}
	s.Space = a.Limits.Space(a.Prices, now)
	s.Growth = a.Limits.Growth(a.Prices, s.Readings, time.Now())
	s.Level = a.Limits.Level(s.Percent())
	s.Late = len(a.Repositories) > 0 && time.Since(since) > readingLate
	if f, ok := c.readingFailure(a.ID); ok {
		s.Failure = f.why
	}
	if a.Limits.Budget != nil {
		s.HasBudget, s.Budget = true, costs.Amount{Micros: *a.Limits.Budget}
		month, used := a.Prices.Month(use.Stored), a.Prices.Used(use.Stored, use.Used)
		s.Spent = costs.Amount{Micros: month.Micros + used.Micros, Missing: append(month.Missing, used.Missing...)}
		if !s.OursKnown && a.Prices.Kind == costs.PerGB {
			s.Spent.Missing = append(s.Spent.Missing, "size of "+strings.Join(use.Unmeasured, ", "))
		}
		if s.Spent.Known() {
			s.BudgetPercent = float64(s.Spent.Micros) / float64(s.Budget.Micros) * 100
			s.BudgetLevel = a.Limits.Level(s.BudgetPercent)
		}
	}
	return s, nil
}

// FullText says when the account will be full, "" when that is not known.
func (s accountSpace) FullText() string {
	switch g := s.Growth; {
	case !g.Known:
		return ""
	case g.PerDay <= 0:
		return "not growing"
	case s.Size <= 0:
		return "growing by " + HumanBytes(g.PerDay) + " a day"
	default:
		return fmt.Sprintf("full in about %s, growing by %s a day", daysText(g.Days), HumanBytes(g.PerDay))
	}
}

func daysText(d float64) string {
	switch {
	case d < 1:
		return "a day"
	case d < 60:
		return plural(int(d+0.5), "day")
	case d < 730:
		return fmt.Sprintf("%d months", int(d/30.4+0.5))
	}
	return fmt.Sprintf("%d years", int(d/365+0.5))
}

// warnAccount sends what has to be said about an account, once.
func (c *Controller) warnAccount(ctx context.Context, accountID string) {
	name, texts, urgent, err := c.newWarnings(ctx, accountID)
	if err != nil {
		slog.Error("check a storage account's limits", "account", accountID, "err", err)
		return
	}
	if len(texts) == 0 {
		return
	}
	status := "warning"
	if urgent {
		status = "critical"
	}
	slog.Warn("storage account", "account", name, "status", status, "text", strings.Join(texts, " "))
	c.sendNotification(ctx, notify.Event{Job: name, Kind: "storage", Status: status, Summary: strings.Join(texts, "\n")})
}

// newWarnings notes and returns the warnings that are due.
func (c *Controller) newWarnings(ctx context.Context, accountID string) (name string, texts []string, urgent bool, err error) {
	c.warnMu.Lock()
	defer c.warnMu.Unlock()
	a, err := c.Catalog.StorageAccount(ctx, accountID)
	if err != nil {
		return "", nil, false, err
	}
	s, err := c.accountSpace(ctx, a)
	if err != nil {
		return "", nil, false, err
	}
	is, space, full, money := a.Limits.Warn(a.Warned, s.Space, s.Growth, s.BudgetPercent, thisMonth())
	if is != a.Warned {
		if err := c.Catalog.SetWarned(ctx, a.ID, is); err != nil {
			return "", nil, false, err // not sent either, or it would be sent each day
		}
	}
	if space {
		texts = append(texts, fmt.Sprintf("%.0f%% full: %s of %s used, %s free.", s.Percent(), HumanBytes(s.Used), HumanBytes(s.Size), HumanBytes(max(s.Size-s.Used, 0))))
		urgent = is.Space > 1
	}
	if full {
		texts = append(texts, "It looks like it is "+s.FullText()+".")
	}
	if money {
		texts = append(texts, fmt.Sprintf("The estimated cost this month is %s, %.0f%% of the budget of %s.", s.Spent.Text(a.Prices.Currency), s.BudgetPercent, s.Budget.Text(a.Prices.Currency)))
		urgent = urgent || is.Budget > 1
	}
	return a.Name, texts, urgent, nil
}

// storageLine is the Status page's line about the storage accounts.
func (c *Controller) storageLine(ctx context.Context) (statusLine, bool) {
	line := statusLine{Label: "Storage", Href: "/costs", Level: "ok"}
	accounts, err := c.Catalog.ListStorageAccounts(ctx)
	if err != nil {
		line.Text, line.Level = "could not be read: "+err.Error(), "bad"
		return line, true
	}
	var parts []string
	for _, a := range accounts {
		if len(a.Repositories) == 0 {
			continue
		}
		s, err := c.accountSpace(ctx, a)
		if err != nil {
			parts, line.Level = append(parts, a.Name+" could not be read: "+err.Error()), "bad"
			continue
		}
		add := func(level, text string) {
			parts, line.Level = append(parts, a.Name+" "+text), worse(line.Level, level)
		}
		levels := []string{"ok", "warn", "bad"}
		if s.Size > 0 {
			add(levels[s.Level], fmt.Sprintf("%.0f%% full", s.Percent()))
		}
		if s.Growth.Soon() {
			add("warn", s.FullText())
		}
		if s.BudgetLevel > 0 {
			add(levels[s.BudgetLevel], fmt.Sprintf("%.0f%% of its budget used", s.BudgetPercent))
		}
		if s.Late {
			text := "not measured for 3 days"
			if s.Failure != "" {
				text += " (" + s.Failure + ")"
			}
			add("warn", text)
		}
		if s.Last != nil && s.Last.Note != "" {
			add("warn", "has storages of different sizes")
		}
	}
	if len(accounts) == 0 {
		return line, false
	}
	if line.Text = strings.Join(parts, " · "); line.Text == "" {
		line.Text = "no size limit or budget set"
		line.Level = "muted"
	}
	return line, true
}
