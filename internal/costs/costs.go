// Package costs estimates what a storage provider charges, from prices the
// operator entered. Money is in whole millionths of a currency unit.
package costs

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"
)

// The kinds of account.
const (
	PerGB = "gb"   // pay for what is stored and downloaded
	Plan  = "plan" // a fixed size at a fixed price
	None  = "none" // self-hosted: no provider charges for it
)

// What a provider may mean by a GB.
const (
	DecimalGB = 1_000_000_000
	BinaryGB  = 1 << 30
)

const (
	unit      = 1_000_000                 // millionths in one
	maxPrice  = 1_000_000 * unit          // of one GB, one month or a million requests
	maxAmount = math.MaxInt64 / (1 << 10) // so that sums cannot overflow
	maxGB     = 1_000_000_000
)

// Prices is what an account is charged. A nil price is not known, which is
// not the same as free. An allowance or a minimum left at 0 is none.
type Prices struct {
	Kind     string `json:"kind"`
	Currency string `json:"currency"`
	GB       int64  `json:"gb"` // bytes in a GB, as this provider bills

	// Monthly is the price of a plan. Per GB it is charged on top, usually 0.
	Monthly *int64 `json:"monthly,omitempty"`
	PlanGB  int64  `json:"plan_gb,omitempty"`

	Storage   *int64 `json:"storage,omitempty"` // a GB for a month
	FreeGB    int64  `json:"free_gb,omitempty"`
	MinimumGB int64  `json:"minimum_gb,omitempty"`
	MinDays   int64  `json:"min_days,omitempty"` // shown, not calculated

	Download          *int64 `json:"download,omitempty"` // a GB
	FreeDownloadGB    int64  `json:"free_download_gb,omitempty"`
	FreeDownloadTimes int64  `json:"free_download_times,omitempty"` // of what is stored

	// Per million requests. Writes are listings and uploads.
	Writes     *int64 `json:"writes,omitempty"`
	FreeWrites int64  `json:"free_writes,omitempty"`
	Reads      *int64 `json:"reads,omitempty"`
	FreeReads  int64  `json:"free_reads,omitempty"`

	// Classes are the prices of storage classes besides Standard, by the name
	// the provider's S3 interface has for them.
	Classes map[string]ClassPrices `json:"classes,omitempty"`

	WarnAbove *int64 `json:"warn_above,omitempty"` // nil: never
	Provider  string `json:"provider,omitempty"`   // the shipped entry it came from
	URL       string `json:"url,omitempty"`
	Checked   string `json:"checked,omitempty"` // 2026-12-29
	Notes     string `json:"notes,omitempty"`
}

// Usage is what was, or would be, downloaded and requested.
type Usage struct {
	Down, Writes, Reads int64
}

// Traffic is what was used of a repository, and the part of it that was data
// packs.
type Traffic struct {
	Usage
	Packs Usage
}

// Add is both together.
func (t Traffic) Add(o Traffic) Traffic {
	return Traffic{Usage: t.Usage.Add(o.Usage), Packs: t.Packs.Add(o.Packs)}
}

// Add is both together.
func (u Usage) Add(o Usage) Usage {
	return Usage{Down: add(u.Down, o.Down), Writes: add(u.Writes, o.Writes), Reads: add(u.Reads, o.Reads)}
}

// Amount is an estimate. When Missing names prices, it is not known.
type Amount struct {
	Micros  int64
	Missing []string
}

// Known says whether every price it needs is there.
func (a Amount) Known() bool { return len(a.Missing) == 0 }

func (a Amount) plus(b Amount) Amount {
	return Amount{Micros: add(a.Micros, b.Micros), Missing: append(append([]string(nil), a.Missing...), b.Missing...)}
}

func price(p *int64, what string, f func(int64) int64) Amount {
	if p == nil {
		return Amount{Missing: []string{what}}
	}
	return Amount{Micros: f(*p)}
}

// Month is what a month of storing that much costs, without downloads.
func (p Prices) Month(stored int64) Amount {
	switch p.Kind {
	case None:
		return Amount{}
	case Plan:
		return price(p.Monthly, "price per month", func(v int64) int64 { return v })
	}
	billed := max(max(stored, p.bytes(p.MinimumGB))-p.bytes(p.FreeGB), 0)
	var out Amount
	if billed > 0 || p.Storage == nil && stored == 0 {
		out = price(p.Storage, "storage price", func(v int64) int64 { return mulDiv(billed, v, p.gb()) })
	}
	if p.Monthly != nil {
		out.Micros = add(out.Micros, *p.Monthly)
	}
	return out
}

// Allowance is how many bytes can be downloaded in a month at no charge.
func (p Prices) Allowance(stored int64) int64 {
	return add(p.bytes(p.FreeDownloadGB), mulDiv(stored, p.FreeDownloadTimes, 1))
}

// FreeDownloads says whether downloads never cost anything.
func (p Prices) FreeDownloads() bool {
	return p.Kind == None || p.Download != nil && *p.Download == 0
}

// Used is what a month's downloads and requests cost.
func (p Prices) Used(stored int64, u Usage) Amount {
	if p.Kind == None {
		return Amount{}
	}
	var out Amount
	if over := u.Down - p.Allowance(stored); over > 0 {
		out = price(p.Download, "download price", func(v int64) int64 { return mulDiv(over, v, p.gb()) })
	}
	if p.Kind == Plan {
		return out
	}
	if over := u.Writes - p.FreeWrites; over > 0 {
		out = out.plus(price(p.Writes, "price of list and upload requests", func(v int64) int64 { return mulDiv(over, v, unit) }))
	}
	if over := u.Reads - p.FreeReads; over > 0 {
		out = out.plus(price(p.Reads, "price of read requests", func(v int64) int64 { return mulDiv(over, v, unit) }))
	}
	return out
}

// Operation is what op adds to a month in which used was already used.
func (p Prices) Operation(stored int64, used, op Usage) Amount {
	after := p.Used(stored, used.Add(op))
	if !after.Known() {
		return after
	}
	return Amount{Micros: max(after.Micros-p.Used(stored, used).Micros, 0)}
}

// Above says whether an amount is over the one to warn at.
func (p Prices) Above(a Amount) bool {
	return a.Known() && p.WarnAbove != nil && a.Micros > *p.WarnAbove
}

var (
	currency = regexp.MustCompile(`^[A-Z]{3}$`)
	day      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	decimal  = regexp.MustCompile(`^\d{1,7}(\.\d{1,6})?$`)
)

// Validate refuses what the calculation cannot use.
func (p Prices) Validate() error {
	if p.Kind != PerGB && p.Kind != Plan && p.Kind != None {
		return errors.New("choose how the storage is charged")
	}
	if !currency.MatchString(p.Currency) {
		return errors.New("the currency must be three capital letters, such as EUR")
	}
	if p.GB != DecimalGB && p.GB != BinaryGB {
		return errors.New("choose how many bytes a GB has")
	}
	for _, v := range []*int64{p.Monthly, p.Storage, p.Download, p.Writes, p.Reads, p.WarnAbove} {
		if v != nil && (*v < 0 || *v > maxPrice) {
			return errors.New("a price must be from 0 to 1000000")
		}
	}
	for _, v := range []int64{p.PlanGB, p.FreeGB, p.MinimumGB, p.FreeDownloadGB} {
		if v < 0 || v > maxGB {
			return fmt.Errorf("a size must be from 0 to %d GB", maxGB)
		}
	}
	if p.FreeDownloadTimes < 0 || p.FreeDownloadTimes > 1000 || p.MinDays < 0 || p.MinDays > 3650 {
		return errors.New("the free downloads must be up to 1000 times what is stored, and the minimum time up to 3650 days")
	}
	if p.FreeWrites < 0 || p.FreeReads < 0 || p.FreeWrites > maxAmount || p.FreeReads > maxAmount {
		return errors.New("the number of free requests is out of range")
	}
	if p.URL != "" && !strings.HasPrefix(p.URL, "https://") && !strings.HasPrefix(p.URL, "http://") {
		return errors.New("the price page must start with https:// or http://")
	}
	if p.Checked != "" && !day.MatchString(p.Checked) {
		return errors.New("the date must look like 2026-12-29")
	}
	if err := p.validateClasses(); err != nil {
		return err
	}
	if len(p.Notes) > 4000 || len(p.URL) > 1000 {
		return errors.New("the notes or the price page are too long")
	}
	return nil
}

// ParseMoney reads a price such as 0.00695. "" is nil: not known.
func ParseMoney(s string) (*int64, error) {
	if s = strings.TrimSpace(s); s == "" {
		return nil, nil
	}
	if !decimal.MatchString(s) {
		return nil, fmt.Errorf("%q is not a price: use a number such as 6.95, with at most 6 decimals", s)
	}
	whole, frac, _ := strings.Cut(s, ".")
	var v int64
	for _, d := range whole + (frac + "000000")[:6] {
		v = v*10 + int64(d-'0')
	}
	return &v, nil
}

// MoneyText is the reverse of ParseMoney.
func MoneyText(v *int64) string {
	if v == nil {
		return ""
	}
	s := fmt.Sprintf("%d.%06d", *v/unit, *v%unit)
	return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

// Text shows an amount rounded to cents.
func (a Amount) Text(cur string) string {
	if !a.Known() {
		return "Unknown"
	}
	cents := (a.Micros + unit/200) / (unit / 100)
	if a.Micros > 0 && a.Micros < unit/100 {
		return "under " + money(1, cur)
	}
	return money(cents, cur)
}

func money(cents int64, cur string) string {
	return fmt.Sprintf("%s%d.%02d", sign(cur), cents/100, cents%100)
}

func sign(cur string) string {
	switch cur {
	case "USD":
		return "$"
	case "EUR":
		return "€"
	case "GBP":
		return "£"
	}
	return cur + " "
}

func (p Prices) gb() int64 {
	if p.GB <= 0 {
		return DecimalGB
	}
	return p.GB
}

func (p Prices) bytes(gb int64) int64 { return mulDiv(gb, p.gb(), 1) }

// PlanBytes is the size of a fixed plan, 0 when not entered.
func (p Prices) PlanBytes() int64 { return p.bytes(p.PlanGB) }

// mulDiv is a*b/c, rounded to the nearest and never over maxAmount.
func mulDiv(a, b, c int64) int64 {
	v := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	v.Add(v, big.NewInt(c/2))
	v.Quo(v, big.NewInt(c))
	if !v.IsInt64() || v.Int64() > maxAmount {
		return maxAmount
	}
	return v.Int64()
}

func add(a, b int64) int64 { return min(min(a, maxAmount)+min(b, maxAmount), maxAmount) }
