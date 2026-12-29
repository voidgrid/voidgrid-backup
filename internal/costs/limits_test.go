package costs

import (
	"testing"
	"time"
)

const tib = 1 << 40

func TestSpace(t *testing.T) {
	box, _ := ShippedByID("hetzner-box-10")
	for name, tc := range map[string]struct {
		l    Limits
		p    Prices
		r    Reading
		want Space
	}{
		"the plan size":           {Limits{}, box.Prices, Reading{Total: 10 * tib, Used: 3, Ours: 2}, Space{3, 10 * tib, true, false}},
		"10 TB meaning 10^13":     {Limits{}, Prices{Kind: Plan, PlanGB: 10_000}, Reading{Total: 10 * tib, Used: 3, Ours: 2}, Space{3, 10 * tib, true, false}},
		"the whole machine":       {Limits{}, box.Prices, Reading{Total: 500 * tib, Used: 400 * tib, Ours: 2}, Space{2, 10 * tib, false, true}},
		"the machine, on purpose": {Limits{Source: FromServer, SizeGB: 1}, box.Prices, Reading{Total: 500 * tib, Used: 4, Ours: 2}, Space{4, BinaryGB, true, true}},
		"nothing reported":        {Limits{}, box.Prices, Reading{Ours: 2}, Space{2, 10 * tib, false, false}},
		"a disk, nothing entered": {Limits{}, Prices{Kind: None}, Reading{Total: tib, Used: 9, Ours: 2}, Space{9, tib, true, false}},
		"only ours":               {Limits{Source: FromRepos}, Prices{Kind: None}, Reading{Total: tib, Used: 9, Ours: 2}, Space{2, 0, false, false}},
		"yours wins":              {Limits{SizeGB: 1000}, Prices{Kind: None, GB: DecimalGB}, Reading{Total: tib, Used: 9}, Space{9, tb, true, false}},
		"S3":                      {Limits{}, Prices{Kind: PerGB}, Reading{Ours: 2}, Space{2, 0, false, false}},
	} {
		if got := tc.l.Space(tc.p, tc.r); got != tc.want {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestWarnOncePerLevel(t *testing.T) {
	var l Limits
	var w Warned
	for i, step := range []struct {
		percent float64
		warn    bool
		held    int
	}{{79.9, false, 0}, {80, true, 1}, {81, false, 1}, {79, false, 1}, {80.5, false, 1}, {77.9, false, 0}, {80, true, 1},
		{90, true, 2}, {89, false, 2}, {90, false, 2}, {87.9, false, 1}, {90, true, 2}, {10, false, 0}, {95, true, 2}, {120, false, 2}} {
		var space bool
		if w, space, _, _ = l.Warn(w, Space{Used: int64(step.percent * 10), Size: 1000}, Growth{}, -1, "m"); space != step.warn || w.Space != step.held {
			t.Errorf("step %d, %.1f%%: warned %t, held %d", i, step.percent, space, w.Space)
		}
	}
	if w, _, _, _ = l.Warn(w, Space{Used: 1000}, Growth{}, -1, "m"); w.Space != 0 {
		t.Error("a level without a size")
	}
}

func TestBudgetStartsAgainEachMonth(t *testing.T) {
	var l Limits
	w, _, _, money := l.Warn(Warned{}, Space{}, Growth{}, 85, "2026-11")
	if !money || w.Budget != 1 {
		t.Fatalf("%+v", w)
	}
	if _, _, _, money = l.Warn(w, Space{}, Growth{}, 85, "2026-11"); money {
		t.Error("warned twice in a month")
	}
	if _, _, _, money = l.Warn(w, Space{}, Growth{}, 85, "2026-12"); !money {
		t.Error("the new month does not warn")
	}
	if _, _, _, money = l.Warn(Warned{}, Space{}, Growth{}, -1, "2026-12"); money {
		t.Error("an unknown price warns")
	}
}

func TestGrowth(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	p := Prices{Kind: None}
	series := func(days, skip int, used func(day int) int64) (out []Reading) {
		for d := range days {
			if skip > 0 && d%skip == skip-1 {
				continue
			}
			out = append(out, Reading{At: now.AddDate(0, 0, d-days+1), Total: 1000 * BinaryGB, Used: used(d) * BinaryGB})
		}
		return out
	}
	up := func(d int) int64 { return 500 + int64(d)*10 }
	var l Limits
	if g := l.Growth(p, series(13, 0, up), now); g.Known {
		t.Errorf("13 days: %+v", g)
	}
	// 14 readings end at 630 of 1000 GB, 10 a day.
	if g := l.Growth(p, series(14, 0, up), now); !g.Known || g.Days < 36.9 || g.Days > 37.1 || g.Soon() {
		t.Errorf("14 days: %+v", g)
	}
	if g := l.Growth(p, series(28, 3, up), now); !g.Known || g.PerDay < 10*BinaryGB-9 || g.PerDay > 10*BinaryGB+9 || !g.Soon() {
		t.Errorf("with gaps: %+v", g)
	}
	// Only the last 30 days count.
	if g := l.Growth(p, series(90, 0, func(d int) int64 { return max(int64(59-d), 0)*10 + 5 }), now); !g.Known || g.PerDay != 0 || g.Days != 0 {
		t.Errorf("flat: %+v", g)
	}
	if g := l.Growth(p, series(20, 0, func(d int) int64 { return 500 - int64(d) }), now); g.PerDay >= 0 || g.Days != 0 {
		t.Errorf("shrinking: %+v", g)
	}
	w, _, full, _ := l.Warn(Warned{}, Space{}, Growth{Known: true, PerDay: 1, Days: 29}, -1, "")
	if !full || !w.Full {
		t.Error("not warned about filling up")
	}
	for days, held := range map[float64]bool{29: true, 40: true, 46: false} {
		if got, _, again, _ := l.Warn(w, Space{}, Growth{Known: true, PerDay: 1, Days: days}, -1, ""); again || got.Full != held {
			t.Errorf("%v days: %t %+v", days, again, got)
		}
	}
	if got, _, again, _ := l.Warn(w, Space{}, Growth{}, -1, ""); again || !got.Full {
		t.Error("a missing estimate forgets the warning")
	}
}

func TestLimitsValidate(t *testing.T) {
	zero := int64(0)
	for name, l := range map[string]Limits{"size": {SizeGB: -1}, "huge": {SizeGB: maxGB + 1}, "source": {Source: "x"}, "budget": {Budget: &zero},
		"order": {Warn1: 95}, "same": {Warn1: 50, Warn2: 50}, "over": {Warn2: 101}, "negative": {Warn1: -5}} {
		if l.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := (Limits{Warn1: 50, Warn2: 100}).Validate(); err != nil {
		t.Error(err)
	}
}
