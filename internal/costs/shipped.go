package costs

import (
	"net"
	"regexp"
	"strings"
)

// The day the prices below were read. They are read again before a release.
const shippedChecked = "2026-12-29"

// Shipped is a provider's prices as they come with the program. They are only
// ever a suggestion: saved prices do not follow them.
type Shipped struct {
	ID, Name string
	hosts    *regexp.Regexp
	Prices   Prices
	Classes  []Class // besides Standard
}

func micros(s string) *int64 {
	v, err := ParseMoney(s)
	if err != nil {
		panic(err) // a typo below; the tests load this
	}
	return v
}

func host(names string) *regexp.Regexp { return regexp.MustCompile(`(?i)(^|\.)(` + names + `)$`) }

var shipped = withClasses([]Shipped{
	{"backblaze-b2", "Backblaze B2", host(`backblazeb2\.com`), Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB,
		Storage: micros("0.00695"), FreeGB: 10, Download: micros("0.01"), FreeDownloadTimes: 3, Writes: micros("0"), Reads: micros("0"),
		URL:   "https://www.backblaze.com/cloud-storage/pricing",
		Notes: "The provider does not say how many bytes it counts as a GB."}, nil},
	{"cloudflare-r2", "Cloudflare R2", host(`r2\.cloudflarestorage\.com`), Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB,
		Storage: micros("0.0185"), FreeGB: 10, Download: micros("0"), Writes: micros("4.5"), FreeWrites: 1_000_000, Reads: micros("0.36"), FreeReads: 10_000_000,
		URL:   "https://developers.cloudflare.com/r2/pricing/",
		Notes: "Storage price from 2027-01-01. The provider does not say how many bytes it counts as a GB."}, []Class{
		class("STANDARD_IA", "Infrequent Access", "", 30, "0.01", "0.01", "9", "0.9")}},
	{"idrive-e2", "IDrive e2", host(`idrivee2(-\d+)?\.com`), Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB,
		Storage: micros("0.006"), MinimumGB: 1000, Download: micros("0.01"), FreeDownloadTimes: 3, Writes: micros("0"), Reads: micros("0"),
		URL: "https://www.idrive.com/s3-storage-e2/pricing"}, nil},
	{"hetzner-object", "Hetzner Object Storage", host(`your-objectstorage\.com`), Prices{Kind: PerGB, Currency: "EUR", GB: DecimalGB,
		// 0.0087 for a TB for an hour, 730 hours a month.
		Monthly: micros("6.49"), Storage: micros("0.006351"), FreeGB: 1000, Download: micros("0.001"), FreeDownloadGB: 1000, Writes: micros("0"), Reads: micros("0"),
		URL:   "https://www.hetzner.com/storage/object-storage/",
		Notes: "The monthly price includes 1 TB of storage and 1 TB of downloads. Before tax."}, nil},
	{"wasabi", "Wasabi", host(`wasabisys\.com`), Prices{Kind: PerGB, Currency: "USD", GB: BinaryGB,
		Storage: micros("0.007803"), MinimumGB: 1024, MinDays: 90, Download: micros("0"), Writes: micros("0"), Reads: micros("0"),
		URL:   "https://wasabi.com/pricing",
		Notes: "Files deleted within 90 days are still charged for. An account that downloads more in a month than it stores may be limited; this page cannot tell when."}, nil},
	{"aws-s3", "AWS S3, US East", host(`amazonaws\.com`), Prices{Kind: PerGB, Currency: "USD", GB: BinaryGB,
		Storage: micros("0.023"), Download: micros("0.09"), FreeDownloadGB: 100, Writes: micros("5"), Reads: micros("0.4"),
		URL:   "https://aws.amazon.com/s3/pricing/",
		Notes: "Prices of US East. Other regions differ."}, []Class{
		class("STANDARD_IA", "Standard-IA", "", 30, "0.0125", "0.01", "10", "1"),
		class("ONEZONE_IA", "One Zone-IA", oneZone, 30, "0.01", "0.01", "10", "1"),
		class("GLACIER_IR", "Glacier Instant Retrieval", "", 90, "0.004", "0.03", "20", "10")}},
	{"tigris", "Tigris", host(`(t3\.storage|tigris|storage\.tigris)\.dev`), Prices{Kind: PerGB, Currency: "USD", GB: BinaryGB,
		Storage: micros("0.02"), FreeGB: 5, Download: micros("0"), Writes: micros("5"), FreeWrites: 10_000, Reads: micros("0.5"), FreeReads: 100_000,
		URL:   "https://www.tigrisdata.com/pricing/",
		Notes: "The provider does not say whether its free requests also apply to other classes than Standard; here they do not."}, []Class{
		class("STANDARD_IA", "Infrequent Access", "", 30, "0.01", "0.01", "5", "0.5"),
		class("GLACIER_IR", "Archive Instant Retrieval", "", 90, "0.004", "0.03", "5", "0.5")}},
	{"ovhcloud", "OVHcloud Object Storage", host(`(io|perf)\.cloud\.ovh\.(net|us)`), Prices{Kind: PerGB, Currency: "EUR", GB: BinaryGB,
		URL:   "https://www.ovhcloud.com/en/public-cloud/prices/",
		Notes: "The prices could not be read when these were collected: enter yours."}, []Class{
		{ID: "STANDARD_IA", Name: "Infrequent Access", Prices: ClassPrices{MinDays: 30}},
		{ID: "GLACIER_IR", Name: "Active Archive", Note: "some regions only, such as Paris and Milan", Prices: ClassPrices{MinDays: 90}}}},
	{"scaleway", "Scaleway Object Storage", host(`scw\.cloud`), Prices{Kind: PerGB, Currency: "EUR", GB: DecimalGB,
		URL:   "https://www.scaleway.com/en/pricing/storage/",
		Notes: "The prices could not be read when these were collected: enter yours."}, []Class{
		{ID: "ONEZONE_IA", Name: "One Zone-IA", Note: oneZone}}},
	{"hetzner-box-1", "Hetzner Storage Box, 1 TB", host(`your-storagebox\.de`), box("3.2", 1), nil},
	{"hetzner-box-5", "Hetzner Storage Box, 5 TB", host(`your-storagebox\.de`), box("10.9", 5), nil},
	{"hetzner-box-10", "Hetzner Storage Box, 10 TB", host(`your-storagebox\.de`), box("20.8", 10), nil},
	{"hetzner-box-20", "Hetzner Storage Box, 20 TB", host(`your-storagebox\.de`), box("40.6", 20), nil},
	{"rsync-net", "rsync.net", host(`rsync\.net`), Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB,
		Storage: micros("0.015"), MinimumGB: 800, Download: micros("0"),
		URL:   "https://www.rsync.net/pricing.html",
		Notes: "The provider does not say how many bytes it counts as a GB."}, nil},
	{"strato-hidrive-1", "Strato HiDrive, 1 TB with SFTP", host(`hidrive\.strato\.com`), strato("12.5", 1000), nil},
	{"strato-hidrive-2", "Strato HiDrive, 2 TB with SFTP", host(`hidrive\.strato\.com`), strato("17.5", 2000), nil},
	{"infomaniak-swiss-backup", "Infomaniak Swiss Backup", host(`infomaniak\.com`), Prices{Kind: Plan, Currency: "CHF", GB: DecimalGB,
		Download: micros("0"), URL: "https://www.infomaniak.com/en/swiss-backup/prices",
		Notes: "The price could not be read when these were collected: enter yours."}, nil},
	{"self-hosted", "Self-hosted, no provider charge", nil, Prices{Kind: None, Currency: "EUR", GB: DecimalGB,
		Notes: "Hardware, electricity and internet are not included. A rented server is not self-hosted here: it can charge for traffic."}, nil},
})

// box is a Storage Box. One of 10 TB reports 10 x 1024 GB of 2^30 bytes.
func box(monthly string, tb int64) Prices {
	return Prices{Kind: Plan, Currency: "EUR", GB: BinaryGB, Monthly: micros(monthly), PlanGB: tb * 1024, Download: micros("0"),
		URL: "https://www.hetzner.com/storage/storage-box/", Notes: "Before tax. Older contracts can differ: check your bill."}
}

func strato(monthly string, gb int64) Prices {
	return Prices{Kind: Plan, Currency: "EUR", GB: DecimalGB, Monthly: micros(monthly), PlanGB: gb,
		URL: "https://www.strato.de/cloud-speicher/", Notes: "With German VAT and the SFTP option. The provider does not say whether downloads cost extra."}
}

func withClasses(all []Shipped) []Shipped {
	for i := range all {
		s := &all[i]
		s.Prices.Provider, s.Prices.Checked = s.ID, shippedChecked
		for _, c := range s.Classes {
			if s.Prices.Classes == nil {
				s.Prices.Classes = map[string]ClassPrices{}
			}
			s.Prices.Classes[c.ID] = c.Prices
		}
	}
	return all
}

// AllShipped is every shipped entry.
func AllShipped() []Shipped { return append([]Shipped(nil), shipped...) }

// ShippedByID finds a shipped entry.
func ShippedByID(id string) (Shipped, bool) {
	for _, s := range shipped {
		if s.ID == id && id != "" {
			return s, true
		}
	}
	return Shipped{}, false
}

// ForHost is the shipped entries for a storage address: several when a
// provider sells plans, none when it is not known.
func ForHost(addr string) []Shipped {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		addr = h
	}
	addr = strings.TrimSuffix(addr, ".")
	var out []Shipped
	for _, s := range shipped {
		if s.hosts != nil && s.hosts.MatchString(addr) {
			out = append(out, s)
		}
	}
	return out
}
