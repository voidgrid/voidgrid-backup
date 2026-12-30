package server

import (
	"context"
	"fmt"
	"slices"

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/costs"
	"github.com/voidgrid/voidgrid-backup/internal/engine"
	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
)

const storageClassFeature = "storage-class"

// checkClass refuses a class for a new repository that its provider does not
// have, or whose files cannot be read at once.
func checkClass(cfg repocfg.Config) error {
	if err := repocfg.CheckInstant(cfg.DataClass()); err != nil {
		return err
	}
	return costs.CheckClass(storageHost(cfg), cfg.DataClass())
}

// requireClasses fails when the agent would treat a repository with a storage
// class like any other: its maintenance would read back and rewrite packs, which
// costs money. Other repositories are not looked at.
func (c *Controller) requireClasses(ctx context.Context, agent catalog.Agent, cfg repocfg.Config) error {
	if cfg.DataClass() == "" || agent.ID == ServerHost {
		return nil
	}
	return c.requireFeature(ctx, agent, storageClassFeature, "use a repository with a storage class")
}

// classLabel names a repository's class for a page, "" for Standard.
func classLabel(cfg repocfg.Config) string {
	return costs.ClassName(storageHost(cfg), cfg.DataClass())
}

// classStored is how much of a repository is in its class: the recorded data
// packs, and what else a listing found that is not known to be something else.
func (c *Controller) classStored(ctx context.Context, repoID string, st RepoStats) (int64, error) {
	n, err := c.Catalog.DataPackBytes(ctx, repoID)
	if st.Counted {
		n += max(st.Unrecorded-st.Other, 0)
	}
	return min(n, max(st.StoredBytes, 0)), err
}

// addClassUse adds what one repository has in a class.
func addClassUse(all []costs.ClassUse, u costs.ClassUse) []costs.ClassUse {
	for i := range all {
		if all[i].Class == u.Class {
			all[i].Stored += u.Stored
			all[i].Used = all[i].Used.Add(u.Used)
			return all
		}
	}
	return append(all, u)
}

// noteClasses says how many data packs are not in the class they should be in.
// That is no danger to the data, only to the bill.
func (v *verifier) noteClasses(packs []engine.PackInfo) {
	want := v.repo.Config.DataClass()
	if want == "" {
		return
	}
	n, other := 0, map[string]bool{}
	for _, p := range packs {
		if p.Stored && p.ID[:1] == "p" && p.Class != "" && p.Class != want {
			n++
			other[p.Class] = true
		}
	}
	if n == 0 {
		return
	}
	is := "packs are"
	if n == 1 {
		is = "pack is"
	}
	names := make([]string, 0, len(other))
	for c := range other {
		names = append(names, c)
	}
	slices.Sort(names)
	v.method = append(v.method, fmt.Sprintf("%d data %s not in the class %s but in %v: the data is safe, but charged differently", n, is, want, names))
}

// earlyDeletion says that a job's backups can be deleted sooner than its
// repository's class charges for, "" when they are not.
func earlyDeletion(keep catalog.Retention, cfg repocfg.Config, p costs.Prices) string {
	class := cfg.DataClass()
	if class == "" {
		return ""
	}
	least := p.Classes[class].MinDays
	if least == 0 {
		for _, s := range costs.ForHost(storageHost(cfg)) {
			least = s.Prices.Classes[class].MinDays
		}
	}
	days := int64(max(keep.Latest, keep.Daily, keep.Hourly/24))
	if days >= least {
		return ""
	}
	return fmt.Sprintf("With one backup a day, retention starts to delete backups after about %d days, and %s charges for at least %d. "+
		"What only a deleted backup used is still paid for until then. Keeping %d daily backups avoids that, and adds little if the data hardly changes.",
		days, classLabel(cfg), least, least)
}
