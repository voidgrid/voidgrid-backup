package costs

import (
	"errors"
	"math"
	"time"
)

// Where the space used is taken from.
const (
	FromServer = "server" // what the storage reports, other files included
	FromRepos  = "ours"   // only this app's repositories
)

const (
	// near is how far, in percent, the size a server reports may be from the
	// one entered and still be the same: 10 TB and 10 TiB are 10% apart.
	near = 12
	// rearm is how many points the use must drop below a level before that
	// level can warn again.
	rearm = 2
	// soonDays is when filling up is warned about, and laterDays how far off
	// it must be again before a second warning.
	soonDays, laterDays = 30, 45
	// trendDays is what the estimate looks at, and trendReadings what it needs.
	trendDays, trendReadings = 30, 14
)

// Limits is what an account is watched for. Everything is optional.
type Limits struct {
	SizeGB int64  `json:"size_gb,omitempty"` // 0: the plan's size, or what the storage reports
	Source string `json:"source,omitempty"`  // "" chooses
	Budget *int64 `json:"budget,omitempty"`  // a month
	Warn1  int    `json:"warn1,omitempty"`   // percent, 0 for 80
	Warn2  int    `json:"warn2,omitempty"`   // percent, 0 for 90
}

// Levels is the two percentages to warn at.
func (l Limits) Levels() [2]int {
	out := [2]int{80, 90}
	if l.Warn1 > 0 {
		out[0] = l.Warn1
	}
	if l.Warn2 > 0 {
		out[1] = l.Warn2
	}
	return out
}

// Validate refuses limits that cannot work.
func (l Limits) Validate() error {
	w := l.Levels()
	switch {
	case l.SizeGB < 0 || l.SizeGB > maxGB:
		return errors.New("the size limit is out of range")
	case l.Source != "" && l.Source != FromServer && l.Source != FromRepos:
		return errors.New("choose where the space used comes from")
	case l.Budget != nil && (*l.Budget <= 0 || *l.Budget > maxPrice):
		return errors.New("the budget must be more than 0 and at most 1000000")
	case l.Warn1 < 0 || l.Warn2 < 0 || w[0] >= w[1] || w[1] > 100:
		return errors.New("the first warning must be below the second, and both from 1 to 100 percent")
	}
	return nil
}

// Reading is what was measured of an account once.
type Reading struct {
	At          time.Time
	Total, Used int64 // by the storage, 0 when it says nothing
	Ours        int64 // this app's repositories, 0 when not known
	Note        string
}

// Space is how full an account is.
type Space struct {
	Used, Size int64 // Size is 0 when not known
	Reported   bool  // Used is what the storage reports
	// Differs: the storage reports another size than the one entered, so it
	// is not believed.
	Differs bool
}

// Percent is how full it is, 0 when the size is not known.
func (s Space) Percent() float64 {
	if s.Size <= 0 {
		return 0
	}
	return float64(s.Used) / float64(s.Size) * 100
}

// Space works out how full the account was at a reading.
func (l Limits) Space(p Prices, r Reading) Space {
	entered := p.bytes(l.SizeGB)
	if entered == 0 && p.Kind == Plan {
		entered = p.PlanBytes()
	}
	s := Space{Used: r.Ours, Size: entered}
	if r.Total > 0 && entered > 0 {
		s.Differs = math.Abs(float64(r.Total)-float64(entered))/float64(entered)*100 > near
	}
	s.Reported = r.Total > 0 && (l.Source == FromServer || l.Source == "" && !s.Differs)
	if s.Reported {
		s.Used = r.Used
		if l.SizeGB == 0 {
			s.Size = r.Total // exact, where a plan is rounded
		}
	}
	return s
}

// Growth is how an account fills up.
type Growth struct {
	Known  bool
	PerDay int64   // negative when it shrinks
	Days   float64 // until it is full, 0 when it does not grow or has no size
}

// Growth draws a straight line through the last 30 days of readings.
func (l Limits) Growth(p Prices, readings []Reading, now time.Time) Growth {
	var x, y []float64
	var last Space
	var newest time.Time
	for _, r := range readings {
		s := l.Space(p, r)
		if !s.Reported && r.Ours == 0 || now.Sub(r.At) > trendDays*24*time.Hour {
			continue
		}
		x, y = append(x, r.At.Sub(now).Hours()/24), append(y, float64(s.Used))
		if r.At.After(newest) {
			newest, last = r.At, s
		}
	}
	if len(x) < trendReadings {
		return Growth{}
	}
	var mx, my, sxy, sxx float64
	n := float64(len(x))
	for i := range x {
		mx, my = mx+x[i]/n, my+y[i]/n
	}
	for i := range x {
		sxy, sxx = sxy+(x[i]-mx)*(y[i]-my), sxx+(x[i]-mx)*(x[i]-mx)
	}
	if sxx == 0 {
		return Growth{}
	}
	slope := sxy / sxx
	g := Growth{Known: true, PerDay: int64(slope)}
	if g.PerDay > 0 && last.Size > 0 {
		g.Days = max(float64(last.Size-last.Used), 0) / slope
	}
	return g
}

// Warned is what was already warned about.
type Warned struct {
	Space  int    `json:"space,omitempty"` // the level, 1 or 2
	Full   bool   `json:"full,omitempty"`
	Budget int    `json:"budget,omitempty"`
	Month  string `json:"month,omitempty"` // of Budget
}

// Level is which of the levels a percentage has reached: 0, 1 or 2.
func (l Limits) Level(percent float64) int {
	n := 0
	for _, w := range l.Levels() {
		if percent >= float64(w) {
			n++
		}
	}
	return n
}

// step moves on from the level last warned about, and says whether to warn.
func (l Limits) step(held int, percent float64) (int, bool) {
	now := l.Level(percent)
	if now > held {
		return now, true
	}
	w := l.Levels()
	for held > now && held <= len(w) && percent < float64(w[held-1]-rearm) {
		held--
	}
	return held, false
}

// Warn is what to warn about now, after what was warned about before. budget
// is the percentage of the budget used, negative when that is not known.
func (l Limits) Warn(was Warned, s Space, g Growth, budget float64, month string) (is Warned, space, full, money bool) {
	is = was
	if s.Size > 0 {
		is.Space, space = l.step(was.Space, s.Percent())
	} else {
		is.Space = 0
	}
	switch filling := g.Known && g.Days > 0 && g.Days <= soonDays; {
	case filling && !was.Full:
		is.Full, full = true, true
	case g.Known && (g.PerDay <= 0 || g.Days > laterDays):
		is.Full = false
	}
	if was.Month != month {
		is.Budget, is.Month = 0, month
	}
	if budget >= 0 {
		is.Budget, money = l.step(is.Budget, budget)
	} else {
		is.Budget = 0
	}
	return is, space, full, money
}

// Soon says whether an account is filling up soon.
func (g Growth) Soon() bool { return g.Known && g.Days > 0 && g.Days <= soonDays }
