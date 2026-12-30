package costs

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// 1 TB stored in 50,000 packs of a class, then all of it read once.
func TestClassExamples(t *testing.T) {
	for _, tc := range []struct{ id, class, month, upload, read string }{
		{"aws-s3", "", "$21.42", "$0.25", "$74.84"},
		{"aws-s3", "STANDARD_IA", "$11.64", "$0.50", "$84.18"},
		{"aws-s3", "ONEZONE_IA", "$9.31", "$0.50", "$84.18"},
		{"aws-s3", "GLACIER_IR", "$3.73", "$1.00", "$103.26"},
		{"cloudflare-r2", "", "$18.32", "$0.00", "$0.00"},
		{"cloudflare-r2", "STANDARD_IA", "$10.00", "$0.45", "$10.05"},
		{"tigris", "", "$18.53", "$0.20", "$0.00"},
		{"tigris", "STANDARD_IA", "$9.31", "$0.25", "$9.34"},
		{"tigris", "GLACIER_IR", "$3.73", "$0.25", "$27.96"},
	} {
		s, ok := ShippedByID(tc.id)
		if !ok {
			t.Fatal(tc.id)
		}
		p := s.Prices
		if err := p.Validate(); err != nil {
			t.Error(tc.id, err)
		}
		var in []ClassUse
		if tc.class != "" {
			in = []ClassUse{{Class: tc.class, Stored: tb}}
		}
		if got := p.MonthOf(tb, in).Text("USD"); got != tc.month {
			t.Errorf("%s %s: a month is %s, not %s", tc.id, tc.class, got, tc.month)
		}
		if got := p.OperationOf(tb, Usage{}, in, Usage{Writes: 50_000}, tc.class).Text("USD"); got != tc.upload {
			t.Errorf("%s %s: the upload is %s, not %s", tc.id, tc.class, got, tc.upload)
		}
		if got := p.OperationOf(tb, Usage{}, in, Usage{Down: tb, Reads: 50_000}, tc.class).Text("USD"); got != tc.read {
			t.Errorf("%s %s: reading all is %s, not %s", tc.id, tc.class, got, tc.read)
		}
		if got := p.OperationOf(tb, Usage{}, in, Usage{Writes: 50}, ""); !got.Known() || got.Micros >= 10_000 {
			t.Errorf("%s %s: a verify is %+v", tc.id, tc.class, got)
		}
	}
}

func TestTwoClassesOnOneAccount(t *testing.T) {
	s, _ := ShippedByID("aws-s3")
	p := s.Prices
	gb := int64(BinaryGB)
	in := []ClassUse{{Class: "STANDARD_IA", Stored: 100 * gb, Used: Usage{Down: 10 * gb}}, {Class: "GLACIER_IR", Stored: 1000 * gb}}
	// 200 GB at 0.023, 100 at 0.0125 and 1000 at 0.004
	if got := p.MonthOf(1300*gb, in); got.Micros != 4_600_000+1_250_000+4_000_000 {
		t.Errorf("%+v", got)
	}
	if got := p.UsedOf(1300*gb, Usage{Down: 10 * gb}, in); got.Micros != 100_000 {
		t.Errorf("retrieved inside the free downloads: %+v", got)
	}
	if got := p.OperationOf(1300*gb, Usage{Down: 10 * gb}, in, Usage{Down: gb}, "GLACIER_IR"); got.Micros != 30_000 {
		t.Errorf("%+v", got)
	}
	if in[1].Used != (Usage{}) {
		t.Error("an estimate changed what was used")
	}
	in[0].Class = "OTHER"
	if got := p.MonthOf(1300*gb, in); got.Known() || got.Missing[0] != "storage price of OTHER" {
		t.Errorf("%+v", got)
	}
	p.Kind, p.Monthly = Plan, p.Storage
	if got := p.MonthOf(1300*gb, in); !got.Known() || got.Micros != 23_000 {
		t.Errorf("a plan has no classes: %+v", got)
	}
}

func TestClassesOffered(t *testing.T) {
	for addr, want := range map[string]string{
		"s3.us-east-1.amazonaws.com":      "GLACIER_IR ONEZONE_IA STANDARD_IA",
		"abc.r2.cloudflarestorage.com":    "STANDARD_IA",
		"t3.storage.dev":                  "GLACIER_IR STANDARD_IA",
		"s3.eu-west-par.io.cloud.ovh.net": "GLACIER_IR STANDARD_IA",
		"s3.fr-par.scw.cloud:443":         "ONEZONE_IA",
		"s3.us-west-1.wasabisys.com":      "",
	} {
		fit := ForHost(addr)
		if len(fit) != 1 {
			t.Fatalf("%s: %d entries", addr, len(fit))
		}
		if got := strings.Join(slices.Sorted(maps.Keys(fit[0].Prices.Classes)), " "); got != want {
			t.Errorf("%s: %s", addr, got)
		}
		for _, id := range []string{"STANDARD_IA", "GLACIER", "NEARLINE"} {
			if err := CheckClass(addr, id); (err == nil) != slices.Contains(strings.Fields(want), id) {
				t.Errorf("%s, %s: %v", addr, id, err)
			}
		}
		if CheckClass(addr, "") != nil {
			t.Errorf("%s: Standard was refused", addr)
		}
	}
	if CheckClass("minio.example", "COLD") != nil {
		t.Error("an unknown provider's class was refused")
	}
	if got := ClassName("s3.amazonaws.com", "GLACIER_IR"); got != "Glacier Instant Retrieval" {
		t.Error(got)
	}
	bad := int64(-1)
	for _, c := range []map[string]ClassPrices{{"a b": {}}, {"X": {Storage: &bad}}, {"X": {MinDays: -1}}} {
		if (Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB, Classes: c}).Validate() == nil {
			t.Errorf("%v was accepted", c)
		}
	}
}
