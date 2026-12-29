package costs

import (
	"math"
	"strings"
	"testing"
)

const tb = 1_000_000_000_000

// 1 TB stored in 50,000 packs, then all of it read once.
func TestExamples(t *testing.T) {
	verify, readAll := Usage{Writes: 50}, Usage{Down: tb, Reads: 50_000}
	for _, tc := range []struct{ id, month, verify, read string }{
		{"backblaze-b2", "$6.88", "$0.00", "$0.00"},
		{"cloudflare-r2", "$18.32", "$0.00", "$0.00"},
		{"idrive-e2", "$6.00", "$0.00", "$0.00"},
		{"hetzner-object", "€6.49", "$0.00", "€0.00"},
		{"wasabi", "$7.99", "$0.00", "$0.00"},
		{"aws-s3", "$21.42", "under $0.01", "$74.84"},
		{"hetzner-box-10", "€20.80", "€0.00", "€0.00"},
		{"rsync-net", "$15.00", "$0.00", "$0.00"},
		{"strato-hidrive-1", "€12.50", "Unknown", "Unknown"},
	} {
		s, ok := ShippedByID(tc.id)
		if !ok {
			t.Fatal(tc.id)
		}
		p, v, r := s.Prices, verify, readAll
		if !strings.Contains(tc.id, "-s3") && !strings.Contains(tc.id, "b2") && !strings.Contains(tc.id, "r2") && !strings.Contains(tc.id, "e2") && !strings.Contains(tc.id, "object") && tc.id != "wasabi" {
			v, r = Usage{Down: tb / 5000}, Usage{Down: tb} // SFTP has no requests to pay for
		}
		if got := p.Month(tb).Text(p.Currency); got != tc.month {
			t.Errorf("%s: a month is %s", tc.id, got)
		}
		if got := p.Operation(tb, Usage{}, v).Text(p.Currency); got != strings.Replace(tc.verify, "$", money(0, p.Currency)[:len(money(0, p.Currency))-4], 1) {
			t.Errorf("%s: a verify is %s", tc.id, got)
		}
		if got := p.Operation(tb, Usage{}, r).Text(p.Currency); got != tc.read {
			t.Errorf("%s: reading all is %s", tc.id, got)
		}
	}
}

func TestSharedAllowance(t *testing.T) {
	s, _ := ShippedByID("backblaze-b2")
	p := s.Prices
	// 3 TB are free; 2.5 are used, so half of this one is charged.
	if got := p.Operation(tb, Usage{Down: 5 * tb / 2}, Usage{Down: tb}).Text("USD"); got != "$5.00" {
		t.Error(got)
	}
	if got := p.Operation(tb, Usage{Down: 9 * tb}, Usage{Down: tb}).Text("USD"); got != "$10.00" {
		t.Error(got)
	}
	if got := p.Month(5 * DecimalGB); got.Micros != 0 || !got.Known() {
		t.Errorf("inside the free storage: %+v", got)
	}
	e2, _ := ShippedByID("idrive-e2")
	if got := e2.Prices.Month(1).Text("USD"); got != "$6.00" {
		t.Errorf("the minimum: %s", got)
	}
}

func TestUnknownIsNotFree(t *testing.T) {
	p := Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB, FreeDownloadGB: 1}
	if a := p.Month(tb); a.Known() || a.Missing[0] != "storage price" || a.Text("USD") != "Unknown" || p.Above(a) {
		t.Errorf("%+v", a)
	}
	if a := p.Used(tb, Usage{Down: DecimalGB}); !a.Known() {
		t.Errorf("inside the allowance no price is needed: %+v", a)
	}
	if a := p.Used(tb, Usage{Down: tb, Writes: 1, Reads: 1}); len(a.Missing) != 3 {
		t.Errorf("%+v", a)
	}
	if a := (Prices{Kind: Plan}).Month(1); a.Known() {
		t.Error("a plan without a price")
	}
	if a := (Prices{Kind: None}).Used(tb, Usage{Down: tb, Reads: 9}); !a.Known() || a.Micros != 0 {
		t.Errorf("self-hosted: %+v", a)
	}
}

func TestMoney(t *testing.T) {
	for in, want := range map[string]int64{"0": 0, "6.95": 6_950_000, "0.000001": 1, " 12 ": 12_000_000} {
		v, err := ParseMoney(in)
		if err != nil || v == nil || *v != want {
			t.Errorf("%q: %v %v", in, v, err)
		}
	}
	if v, err := ParseMoney(" "); v != nil || err != nil {
		t.Error("blank is not known")
	}
	for _, bad := range []string{"-1", "1e9", "6,95", "0.0000001", "99999999", "NaN", ".5", "$1"} {
		if _, err := ParseMoney(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	for v, want := range map[int64]string{6_950_000: "6.95", 0: "0", 1: "0.000001", 10_000_000: "10"} {
		if got := MoneyText(&v); got != want {
			t.Errorf("%d: %s", v, got)
		}
	}
	for v, want := range map[int64]string{0: "$0.00", 1: "under $0.01", 9_999: "under $0.01", 10_000: "$0.01", 14_999: "$0.01", 15_000: "$0.02"} {
		if got := (Amount{Micros: v}).Text("USD"); got != want {
			t.Errorf("%d: %s", v, got)
		}
	}
	if got := (Amount{Micros: 4_180_000}).Text("CHF"); got != "CHF 4.18" {
		t.Error(got)
	}
}

func TestHugeNumbersDoNotWrap(t *testing.T) {
	high := int64(maxPrice)
	p := Prices{Kind: PerGB, Currency: "USD", GB: BinaryGB, Monthly: &high, Storage: &high, Download: &high, Writes: &high, Reads: &high, MinimumGB: maxGB, FreeDownloadTimes: 1000}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	u := Usage{Down: math.MaxInt64, Writes: math.MaxInt64, Reads: math.MaxInt64}
	for _, a := range []Amount{p.Month(math.MaxInt64), p.Used(1, u), p.Operation(1, u, u)} {
		if a.Micros < 0 {
			t.Errorf("%+v", a)
		}
	}
	minus := int64(-1)
	for name, bad := range map[string]Prices{
		"kind":     {Kind: "x", Currency: "USD", GB: DecimalGB},
		"currency": {Kind: None, Currency: "usd", GB: DecimalGB},
		"gb":       {Kind: None, Currency: "USD", GB: 7},
		"price":    {Kind: PerGB, Currency: "USD", GB: DecimalGB, Storage: &minus},
		"size":     {Kind: PerGB, Currency: "USD", GB: DecimalGB, FreeGB: -1},
		"link":     {Kind: None, Currency: "USD", GB: DecimalGB, URL: "javascript:alert(1)"},
		"date":     {Kind: None, Currency: "USD", GB: DecimalGB, Checked: "today"},
	} {
		if bad.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestShipped(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range AllShipped() {
		if err := s.Prices.Validate(); err != nil || seen[s.ID] || s.Prices.Provider != s.ID || s.Prices.Checked == "" {
			t.Errorf("%s: %v", s.ID, err)
		}
		if s.Prices.URL == "" && s.Prices.Kind != None {
			t.Errorf("%s has no price page", s.ID)
		}
		seen[s.ID] = true
	}
	for addr, want := range map[string]int{
		"s3.us-west-004.backblazeb2.com": 1, "abc.r2.cloudflarestorage.com:443": 1, "x1.ldn.idrivee2-35.com": 1,
		"fsn1.your-objectstorage.com": 1, "s3.eu-central-1.wasabisys.com": 1, "s3.amazonaws.com": 1, "u1.your-storagebox.de": 4,
		"U1.Your-StorageBox.DE.": 4, "de1234.rsync.net": 1, "sftp.hidrive.strato.com": 2,
		"nas.lan": 0, "notamazonaws.com": 0, "amazonaws.com.example.org": 0, "": 0,
	} {
		if got := len(ForHost(addr)); got != want {
			t.Errorf("%q: %d", addr, got)
		}
	}
}
