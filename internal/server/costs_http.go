package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/costs"
)

// costRow is one account on the Costs page.
type costRow struct {
	catalog.StorageAccount
	accountUse
	Space   accountSpace
	Bar     int // percent, at most 100
	Other   int64
	Graph   string // points of a line, 300 by 40
	Repos   []catalog.Repository
	Month   string // storage for a month
	Extra   string // downloads and requests so far this month
	Missing []string
	Left    string // of the free downloads
	Newer   string // the date of newer shipped prices
	NoCount []string
	InClass []classRow
}

// classRow is the part of an account that is in one storage class.
type classRow struct {
	costs.ClassUse
	Name    string
	MinDays int64
}

// classTitle is what the provider the prices are of calls a class.
func classTitle(p costs.Prices, id string) string {
	s, _ := costs.ShippedByID(p.Provider)
	for _, c := range s.Classes {
		if c.ID == id {
			return c.Name
		}
	}
	return id
}

type costsPage struct {
	base
	Rows     []costRow
	Totals   []string
	Unknown  int // accounts not in the totals
	Without  []catalog.Repository
	Accounts []catalog.StorageAccount
	Since    time.Time // counting began this month: it is not complete
	Month    string
}

func (u *ui) costs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := costsPage{base: u.newBase("Storage", "costs", r), Month: thisMonth()}
	fail := func(err error) { http.Error(w, err.Error(), http.StatusInternalServerError) }
	var err error
	if p.Accounts, err = u.c.Catalog.ListStorageAccounts(ctx); err != nil {
		fail(err)
		return
	}
	repos, err := u.c.Catalog.ListRepositories(ctx)
	if err != nil {
		fail(err)
		return
	}
	if v, _ := u.c.Catalog.GetSetting(ctx, trafficSinceKey); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil && t.UTC().Format("2006-01") == p.Month {
			p.Since = t
		}
	}
	totals := map[string]costs.Amount{}
	on := map[string]bool{}
	for _, a := range p.Accounts {
		row, month, err := u.costRow(ctx, a, repos)
		if err != nil {
			fail(err)
			return
		}
		for _, rp := range row.Repos {
			on[rp.ID] = true
		}
		p.Rows = append(p.Rows, row)
		if !month.Known() {
			p.Unknown++
			continue
		}
		t := totals[a.Prices.Currency]
		t.Micros += month.Micros
		totals[a.Prices.Currency] = t
	}
	for cur, t := range totals {
		if t.Micros > 0 {
			p.Totals = append(p.Totals, t.Text(cur))
		}
	}
	slices.Sort(p.Totals)
	for _, rp := range repos {
		if !on[rp.ID] {
			p.Without = append(p.Without, rp)
		}
	}
	u.render(w, http.StatusOK, "costs", p)
}

func (u *ui) costRow(ctx context.Context, a catalog.StorageAccount, repos []catalog.Repository) (costRow, costs.Amount, error) {
	row := costRow{StorageAccount: a}
	var err error
	if row.accountUse, err = u.c.accountUse(ctx, a); err != nil {
		return row, costs.Amount{}, err
	}
	for _, rp := range repos {
		if !slices.Contains(a.Repositories, rp.ID) {
			continue
		}
		row.Repos = append(row.Repos, rp)
		ids, err := u.c.Catalog.RepositoryAgents(ctx, rp.ID)
		if err != nil {
			return row, costs.Amount{}, err
		}
		for _, id := range ids {
			if _, old := u.c.noTraffic.Load(id); !old {
				continue
			}
			if ag, err := u.c.Catalog.Agent(ctx, id); err == nil && !slices.Contains(row.NoCount, ag.Name) {
				row.NoCount = append(row.NoCount, ag.Name)
			}
		}
	}
	month, extra := row.month(a.Prices), row.spent(a.Prices)
	for _, c := range row.Classes {
		row.InClass = append(row.InClass, classRow{ClassUse: c, Name: classTitle(a.Prices, c.Class), MinDays: a.Prices.Classes[c.Class].MinDays})
	}
	row.Month, row.Extra = month.Text(a.Prices.Currency), extra.Text(a.Prices.Currency)
	row.Missing = append(month.Missing, extra.Missing...)
	if month.Known() && a.Prices.Kind == costs.PerGB && len(row.Unmeasured) > 0 && row.Stored == 0 {
		row.Month = "Unknown until measured"
		month.Missing = []string{"what is stored"} // keeps it out of the totals
	}
	switch free := a.Prices.Allowance(row.Stored); {
	case a.Prices.FreeDownloads():
		row.Left = "downloads are free"
	case free > 0:
		row.Left = HumanBytes(max(free-row.Used.Down, 0)) + " of " + HumanBytes(free) + " free left"
	}
	if row.Space, err = u.c.accountSpace(ctx, a); err != nil {
		return row, costs.Amount{}, err
	}
	row.Bar = min(int(row.Space.Percent()+0.5), 100)
	if row.Space.Reported && row.Space.OursKnown {
		row.Other = max(row.Space.Used-row.Stored, 0)
	}
	row.Graph = graph(a, row.Space)
	row.Newer = newerPrices(a.Prices)
	return row, month, nil
}

// graph draws the space used over the last 90 days, "" when there is little to
// draw. Its top is the size, or the most used when that is not known.
func graph(a catalog.StorageAccount, s accountSpace) string {
	if len(s.Readings) < 2 {
		return ""
	}
	top := s.Size
	used := make([]int64, len(s.Readings))
	for i, r := range s.Readings {
		used[i] = a.Limits.Space(a.Prices, r).Used
		if s.Size == 0 {
			top = max(top, used[i])
		}
	}
	if top <= 0 {
		return ""
	}
	end := s.Readings[len(s.Readings)-1].At
	var b strings.Builder
	for i, r := range s.Readings {
		x := 300 - end.Sub(r.At).Hours()/24/graphDays*300
		fmt.Fprintf(&b, "%.1f,%.1f ", max(x, 0), 40-min(float64(used[i])/float64(top), 1)*40)
	}
	return strings.TrimSpace(b.String())
}

// newerPrices is the date of the shipped prices when it is after the saved ones.
func newerPrices(p costs.Prices) string {
	if s, ok := costs.ShippedByID(p.Provider); ok && s.Prices.Checked > p.Checked {
		return s.Prices.Checked
	}
	return ""
}

type costEditPage struct {
	base
	ID     string // "" for a new account
	Repo   catalog.Repository
	Same   *catalog.StorageAccount // the account of a repository with the same login
	Others []catalog.StorageAccount
	Fit    []costs.Shipped // entries for the repository's address
	All    []costs.Shipped
	Self   string // query of this page without the chosen entry
	Form   url.Values
	// Classes are the storage classes to enter prices for: those there are
	// prices for, and those in use.
	Classes []classRow
}

// classesFor fills in Classes. The form remembers which there were.
func (u *ui) classesFor(ctx context.Context, p *costEditPage, repoIDs []string) {
	for _, id := range append(repoIDs, p.Repo.ID) {
		if rp, err := u.c.Catalog.Repository(ctx, id); err == nil && rp.Config.DataClass() != "" && !slices.Contains(p.Form["class"], rp.Config.DataClass()) {
			p.Form.Add("class", rp.Config.DataClass())
		}
	}
	for _, id := range p.Form["class"] {
		p.Classes = append(p.Classes, classRow{ClassUse: costs.ClassUse{Class: id}, Name: classTitle(costs.Prices{Provider: p.Form.Get("provider")}, id)})
	}
}

func (u *ui) editCosts(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	p := costEditPage{base: u.newBase("Prices", "costs", r), All: costs.AllShipped()}
	var a catalog.StorageAccount
	var err error
	if p.ID = q.Get("account"); p.ID != "" {
		a, err = u.c.Catalog.StorageAccount(ctx, p.ID)
		p.Self = "account=" + url.QueryEscape(p.ID)
	} else {
		if p.Repo, err = u.c.Catalog.Repository(ctx, q.Get("repo")); err == nil {
			a.Prices, a.Name, p.Fit = suggestPrices(p.Repo.Config)
			err = u.otherAccounts(ctx, &p)
		}
		p.Self = "repo=" + url.QueryEscape(p.Repo.ID)
	}
	if errors.Is(err, catalog.ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if s, ok := costs.ShippedByID(q.Get("use")); ok {
		warn := a.Prices.WarnAbove
		a.Prices = s.Prices
		a.Prices.WarnAbove = warn
		if p.ID == "" {
			a.Name = s.Name
		}
		p.Notice = "Filled in from " + s.Name + ", read " + s.Prices.Checked + ". Nothing is saved until you press Save."
	}
	p.Form = pricesForm(a.Name, a.Prices)
	limitsForm(p.Form, a.Limits)
	u.classesFor(ctx, &p, a.Repositories)
	u.render(w, http.StatusOK, "costedit", p)
}

func (u *ui) otherAccounts(ctx context.Context, p *costEditPage) error {
	var err error
	if p.Others, err = u.c.Catalog.ListStorageAccounts(ctx); err != nil {
		return err
	}
	same, ok, err := u.c.sameLogin(ctx, p.Repo)
	if ok {
		p.Same = &same
	}
	return err
}

func (u *ui) saveCosts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f := r.PostForm
	p := costEditPage{base: u.newBase("Prices", "costs", r), ID: f.Get("account"), Form: f, All: costs.AllShipped()}
	a := catalog.StorageAccount{ID: p.ID, Name: f.Get("name")}
	var err error
	if p.ID != "" {
		_, err = u.c.Catalog.StorageAccount(ctx, p.ID)
		p.Self = "account=" + url.QueryEscape(p.ID)
	} else {
		p.Repo, err = u.c.Catalog.Repository(ctx, f.Get("repo"))
		p.Self = "repo=" + url.QueryEscape(p.Repo.ID)
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if a.Prices, err = pricesFromForm(f); err == nil {
		a.Limits, err = limitsFromForm(f)
	}
	if err == nil {
		a, err = u.c.saveAccount(ctx, a, false)
	}
	if err == nil && p.ID == "" {
		err = u.c.Catalog.SetRepositoryAccount(ctx, p.Repo.ID, a.ID)
	}
	if err != nil {
		if p.ID == "" {
			_ = u.otherAccounts(ctx, &p) // only offers them
			_, _, p.Fit = suggestPrices(p.Repo.Config)
		}
		u.classesFor(ctx, &p, nil)
		p.Error = "Not saved: " + err.Error()
		u.render(w, http.StatusBadRequest, "costedit", p)
		return
	}
	go func(ctx context.Context) { // sending can take a while
		if last, err := u.c.Catalog.ListReadings(ctx, a.ID, 1); err == nil && len(last) > 0 {
			u.c.warnAccount(ctx, a.ID)
		}
	}(context.WithoutCancel(ctx))
	redirectNotice(w, r, "/costs", "Saved "+a.Name+".")
}

// assignCosts puts a repository on an existing account, or on none.
func (u *ui) assignCosts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rp, err := u.c.Catalog.Repository(ctx, r.FormValue("repo"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	id, to := r.FormValue("account"), "no account"
	if id != "" {
		a, err := u.c.Catalog.StorageAccount(ctx, id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		to = a.Name
	}
	if err := u.c.Catalog.SetRepositoryAccount(ctx, rp.ID, id); err != nil {
		redirectNotice(w, r, "/costs", "Not changed: "+err.Error())
		return
	}
	redirectNotice(w, r, "/costs", rp.Name+" is now on "+to+".")
}

func (u *ui) deleteCosts(w http.ResponseWriter, r *http.Request) {
	a, err := u.c.Catalog.StorageAccount(r.Context(), r.FormValue("account"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := u.c.Catalog.DeleteStorageAccount(r.Context(), a.ID); err != nil {
		redirectNotice(w, r, "/costs", "Not deleted: "+err.Error())
		return
	}
	redirectNotice(w, r, "/costs", "Deleted the prices of "+a.Name+". Its repositories were not touched.")
}

func pricesForm(name string, p costs.Prices) url.Values {
	f := url.Values{}
	f.Set("name", name)
	f.Set("kind", p.Kind)
	f.Set("currency", p.Currency)
	f.Set("gb", "1000")
	if p.GB == costs.BinaryGB {
		f.Set("gb", "1024")
	}
	for k, v := range map[string]*int64{"monthly": p.Monthly, "storage": p.Storage, "download": p.Download,
		"writes": p.Writes, "reads": p.Reads, "warn_above": p.WarnAbove} {
		f.Set(k, costs.MoneyText(v))
	}
	for k, v := range map[string]int64{"plan_gb": p.PlanGB, "free_gb": p.FreeGB, "minimum_gb": p.MinimumGB, "min_days": p.MinDays,
		"free_download_gb": p.FreeDownloadGB, "free_download_times": p.FreeDownloadTimes, "free_writes": p.FreeWrites, "free_reads": p.FreeReads} {
		if v != 0 {
			f.Set(k, strconv.FormatInt(v, 10))
		}
	}
	f["class"] = p.ClassNames()
	for id, c := range p.Classes {
		for k, v := range map[string]*int64{"storage": c.Storage, "retrieval": c.Retrieval, "writes": c.Writes, "reads": c.Reads} {
			f.Set("class_"+k+"_"+id, costs.MoneyText(v))
		}
		if c.MinDays != 0 {
			f.Set("class_min_days_"+id, strconv.FormatInt(c.MinDays, 10))
		}
	}
	f.Set("provider", p.Provider)
	f.Set("url", p.URL)
	f.Set("checked", p.Checked)
	f.Set("notes", p.Notes)
	return f
}

func pricesFromForm(f url.Values) (costs.Prices, error) {
	p := costs.Prices{Kind: f.Get("kind"), Currency: strings.ToUpper(strings.TrimSpace(f.Get("currency"))), GB: costs.DecimalGB,
		URL: strings.TrimSpace(f.Get("url")), Checked: strings.TrimSpace(f.Get("checked")), Notes: strings.TrimSpace(f.Get("notes"))}
	if f.Get("gb") == "1024" {
		p.GB = costs.BinaryGB
	}
	if s, ok := costs.ShippedByID(f.Get("provider")); ok {
		p.Provider = s.ID
	}
	for _, v := range []struct {
		field, what string
		to          **int64
	}{{"monthly", "price per month", &p.Monthly}, {"storage", "storage price", &p.Storage}, {"download", "download price", &p.Download},
		{"writes", "price of list and upload requests", &p.Writes}, {"reads", "price of read requests", &p.Reads}, {"warn_above", "amount to warn at", &p.WarnAbove}} {
		n, err := costs.ParseMoney(f.Get(v.field))
		if err != nil {
			return p, fmt.Errorf("the %s: %w", v.what, err)
		}
		*v.to = n
	}
	for _, v := range []struct {
		field, what string
		to          *int64
	}{{"plan_gb", "plan size", &p.PlanGB}, {"free_gb", "free storage", &p.FreeGB}, {"minimum_gb", "minimum size", &p.MinimumGB},
		{"min_days", "minimum time", &p.MinDays}, {"free_download_gb", "free downloads", &p.FreeDownloadGB},
		{"free_download_times", "free downloads as a multiple", &p.FreeDownloadTimes},
		{"free_writes", "free list and upload requests", &p.FreeWrites}, {"free_reads", "free read requests", &p.FreeReads}} {
		s := strings.TrimSpace(f.Get(v.field))
		if s == "" {
			continue
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return p, fmt.Errorf("the %s must be a whole number", v.what)
		}
		*v.to = n
	}
	var err error
	if p.Classes, err = classesFromForm(f); err != nil {
		return p, err
	}
	return p, p.Validate()
}

// classesFromForm reads the prices of storage classes, without those of which
// nothing was entered.
func classesFromForm(f url.Values) (map[string]costs.ClassPrices, error) {
	var out map[string]costs.ClassPrices
	for _, id := range f["class"] {
		var c costs.ClassPrices
		for _, v := range []struct {
			field, what string
			to          **int64
		}{{"storage", "storage price", &c.Storage}, {"retrieval", "retrieval price", &c.Retrieval},
			{"writes", "price of upload requests", &c.Writes}, {"reads", "price of read requests", &c.Reads}} {
			n, err := costs.ParseMoney(f.Get("class_" + v.field + "_" + id))
			if err != nil {
				return nil, fmt.Errorf("the %s of %s: %w", v.what, id, err)
			}
			*v.to = n
		}
		if s := strings.TrimSpace(f.Get("class_min_days_" + id)); s != "" {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("the minimum time of %s must be a whole number", id)
			}
			c.MinDays = n
		}
		if c == (costs.ClassPrices{}) {
			continue
		}
		if out == nil {
			out = map[string]costs.ClassPrices{}
		}
		out[id] = c
	}
	return out, nil
}

func limitsForm(f url.Values, l costs.Limits) {
	w := l.Levels()
	f.Set("warn1", strconv.Itoa(w[0]))
	f.Set("warn2", strconv.Itoa(w[1]))
	f.Set("source", l.Source)
	f.Set("budget", costs.MoneyText(l.Budget))
	if l.SizeGB != 0 {
		f.Set("size_gb", strconv.FormatInt(l.SizeGB, 10))
	}
}

func limitsFromForm(f url.Values) (costs.Limits, error) {
	l := costs.Limits{Source: f.Get("source")}
	var err error
	if l.Budget, err = costs.ParseMoney(f.Get("budget")); err != nil {
		return l, fmt.Errorf("the budget: %w", err)
	}
	if s := strings.TrimSpace(f.Get("size_gb")); s != "" {
		if l.SizeGB, err = strconv.ParseInt(s, 10, 64); err != nil {
			return l, errors.New("the size limit must be a whole number")
		}
	}
	for field, to := range map[string]*int{"warn1": &l.Warn1, "warn2": &l.Warn2} {
		if s := strings.TrimSpace(f.Get(field)); s != "" {
			if *to, err = strconv.Atoi(s); err != nil || *to < 1 {
				return l, errors.New("the warning levels must be whole percentages from 1 to 100")
			}
		}
	}
	return l, l.Validate()
}

// readAccount measures an account now.
func (u *ui) readAccount(w http.ResponseWriter, r *http.Request) {
	a, err := u.c.Catalog.StorageAccount(r.Context(), r.FormValue("account"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ctx := context.WithoutCancel(r.Context()) // listing a storage can outlive the request
	go func() {
		if err := u.c.ReadAccount(ctx, a.ID); err != nil && !errors.Is(err, ErrRunning) {
			slog.Warn("read how full a storage account is", "account", a.Name, "err", err)
		}
	}()
	redirectNotice(w, r, "/costs", "Measuring "+a.Name+". Reload the page in a moment.")
}

// repoCost is what a repository's card shows about costs.
type repoCost struct {
	Account         *catalog.StorageAccount
	Month           string // its share of the account's month
	Verify, ReadAll costEstimate
}

func (u *ui) repoCost(ctx context.Context, repo catalog.Repository, stats *RepoStats) repoCost {
	p := u.c.pageCost(ctx, repo.ID)
	if !p.hasPrices {
		return repoCost{}
	}
	out := repoCost{Account: &p.Account, Verify: u.c.verifyCost(ctx, repo, p, false), ReadAll: u.c.verifyCost(ctx, repo, p, true)}
	switch month := p.use.month(p.Account.Prices); {
	case p.Account.Prices.Kind == costs.None:
		out.Month = "no provider charge"
	case !month.Known():
		out.Month = "Unknown"
	case stats == nil:
		out.Month = "not measured yet"
	case p.use.Stored > 0:
		month = u.c.repoMonth(ctx, repo, p, *stats)
		out.Month = "about " + month.Text(p.Account.Prices.Currency) + " a month"
	}
	return out
}
