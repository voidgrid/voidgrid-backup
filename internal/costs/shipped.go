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
}

func micros(s string) *int64 {
	v, err := ParseMoney(s)
	if err != nil {
		panic(err) // a typo below; the tests load this
	}
	return v
}

func host(names string) *regexp.Regexp { return regexp.MustCompile(`(?i)(^|\.)(` + names + `)$`) }

var shipped = []Shipped{
	{"backblaze-b2", "Backblaze B2", host(`backblazeb2\.com`), Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB,
		Storage: micros("0.00695"), FreeGB: 10, Download: micros("0.01"), FreeDownloadTimes: 3, Writes: micros("0"), Reads: micros("0"),
		URL:   "https://www.backblaze.com/cloud-storage/pricing",
		Notes: "The provider does not say how many bytes it counts as a GB."}},
	{"cloudflare-r2", "Cloudflare R2", host(`r2\.cloudflarestorage\.com`), Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB,
		Storage: micros("0.0185"), FreeGB: 10, Download: micros("0"), Writes: micros("4.5"), FreeWrites: 1_000_000, Reads: micros("0.36"), FreeReads: 10_000_000,
		URL:   "https://developers.cloudflare.com/r2/pricing/",
		Notes: "Storage price from 2027-01-01. The provider does not say how many bytes it counts as a GB."}},
	{"idrive-e2", "IDrive e2", host(`idrivee2(-\d+)?\.com`), Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB,
		Storage: micros("0.006"), MinimumGB: 1000, Download: micros("0.01"), FreeDownloadTimes: 3, Writes: micros("0"), Reads: micros("0"),
		URL: "https://www.idrive.com/s3-storage-e2/pricing"}},
	{"hetzner-object", "Hetzner Object Storage", host(`your-objectstorage\.com`), Prices{Kind: PerGB, Currency: "EUR", GB: DecimalGB,
		// 0.0087 for a TB for an hour, 730 hours a month.
		Monthly: micros("6.49"), Storage: micros("0.006351"), FreeGB: 1000, Download: micros("0.001"), FreeDownloadGB: 1000, Writes: micros("0"), Reads: micros("0"),
		URL:   "https://www.hetzner.com/storage/object-storage/",
		Notes: "The monthly price includes 1 TB of storage and 1 TB of downloads. Before tax."}},
	{"wasabi", "Wasabi", host(`wasabisys\.com`), Prices{Kind: PerGB, Currency: "USD", GB: BinaryGB,
		Storage: micros("0.007803"), MinimumGB: 1024, MinDays: 90, Download: micros("0"), Writes: micros("0"), Reads: micros("0"),
		URL:   "https://wasabi.com/pricing",
		Notes: "Files deleted within 90 days are still charged for. An account that downloads more in a month than it stores may be limited; this page cannot tell when."}},
	{"aws-s3", "AWS S3 Standard, US East", host(`amazonaws\.com`), Prices{Kind: PerGB, Currency: "USD", GB: BinaryGB,
		Storage: micros("0.023"), Download: micros("0.09"), FreeDownloadGB: 100, Writes: micros("5"), Reads: micros("0.4"),
		URL:   "https://aws.amazon.com/s3/pricing/",
		Notes: "Prices of US East and the Standard class. Other regions differ, and other classes may charge to read data back."}},
	{"hetzner-box-1", "Hetzner Storage Box, 1 TB", host(`your-storagebox\.de`), box("3.2", 1)},
	{"hetzner-box-5", "Hetzner Storage Box, 5 TB", host(`your-storagebox\.de`), box("10.9", 5)},
	{"hetzner-box-10", "Hetzner Storage Box, 10 TB", host(`your-storagebox\.de`), box("20.8", 10)},
	{"hetzner-box-20", "Hetzner Storage Box, 20 TB", host(`your-storagebox\.de`), box("40.6", 20)},
	{"rsync-net", "rsync.net", host(`rsync\.net`), Prices{Kind: PerGB, Currency: "USD", GB: DecimalGB,
		Storage: micros("0.015"), MinimumGB: 800, Download: micros("0"),
		URL:   "https://www.rsync.net/pricing.html",
		Notes: "The provider does not say how many bytes it counts as a GB."}},
	{"strato-hidrive-1", "Strato HiDrive, 1 TB with SFTP", host(`hidrive\.strato\.com`), strato("12.5", 1000)},
	{"strato-hidrive-2", "Strato HiDrive, 2 TB with SFTP", host(`hidrive\.strato\.com`), strato("17.5", 2000)},
	{"infomaniak-swiss-backup", "Infomaniak Swiss Backup", host(`infomaniak\.com`), Prices{Kind: Plan, Currency: "CHF", GB: DecimalGB,
		Download: micros("0"), URL: "https://www.infomaniak.com/en/swiss-backup/prices",
		Notes: "The price could not be read when these were collected: enter yours."}},
	{"self-hosted", "Self-hosted, no provider charge", nil, Prices{Kind: None, Currency: "EUR", GB: DecimalGB,
		Notes: "Hardware, electricity and internet are not included. A rented server is not self-hosted here: it can charge for traffic."}},
}

// box is a Storage Box. One of 10 TB reports 10 x 1024 GB of 2^30 bytes.
func box(monthly string, tb int64) Prices {
	return Prices{Kind: Plan, Currency: "EUR", GB: BinaryGB, Monthly: micros(monthly), PlanGB: tb * 1024, Download: micros("0"),
		URL: "https://www.hetzner.com/storage/storage-box/", Notes: "Before tax. Older contracts can differ: check your bill."}
}

func strato(monthly string, gb int64) Prices {
	return Prices{Kind: Plan, Currency: "EUR", GB: DecimalGB, Monthly: micros(monthly), PlanGB: gb,
		URL: "https://www.strato.de/cloud-speicher/", Notes: "With German VAT and the SFTP option. The provider does not say whether downloads cost extra."}
}

func init() {
	for i := range shipped {
		shipped[i].Prices.Provider, shipped[i].Prices.Checked = shipped[i].ID, shippedChecked
	}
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
