package repocfg

import (
	"encoding/json"
	"testing"
)

func TestSizesLeaveOlderConfigsAlone(t *testing.T) {
	c := Config{Kind: KindFilesystem, ECC: true, Filesystem: &Filesystem{Path: "/data/repo"}}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	// Both as they were before the sizes existed: a changed fingerprint would
	// make every agent reconnect and drop its cache.
	if want := `{"kind":"filesystem","filesystem":{"path":"/data/repo"},"ecc":true}`; string(b) != want {
		t.Errorf("JSON = %s, want %s", b, want)
	}
	if got := c.Fingerprint(); got != "b8736a0b69fe" {
		t.Errorf("fingerprint = %s", got)
	}
	// Nor may recording the sizes of a repository already in use change it.
	before := c.Fingerprint()
	c.ChunkKiB, c.PackMiB = 4096, 20
	if c.Fingerprint() != before {
		t.Error("recording the sizes changed the fingerprint")
	}
}

func TestSizeValidation(t *testing.T) {
	fs := func(chunk, pack int) Config {
		return Config{Kind: KindFilesystem, Filesystem: &Filesystem{Path: "/r"}, ChunkKiB: chunk, PackMiB: pack}
	}
	for _, tc := range []struct {
		chunk, pack   int
		valid, create bool
	}{
		{0, 0, true, true},
		{4096, 20, true, true},
		{512, 60, true, true},
		{128, 20, true, false}, // Kopia has it, but it is not offered
		{4096, 120, true, false},
		{4096, 121, false, false},
		{4096, 9, false, false},
		{3000, 20, false, false},
		{-1, 20, false, false},
	} {
		c := fs(tc.chunk, tc.pack)
		if err := c.Validate(); (err == nil) != tc.valid {
			t.Errorf("%d/%d: Validate = %v", tc.chunk, tc.pack, err)
		}
		if err := c.ValidateNewSizes(); (err == nil) != tc.create {
			t.Errorf("%d/%d: ValidateNewSizes = %v", tc.chunk, tc.pack, err)
		}
	}
	if !fs(0, 0).DefaultSizes() || !fs(4096, 20).DefaultSizes() || fs(4096, 40).DefaultSizes() || fs(1024, 0).DefaultSizes() {
		t.Error("DefaultSizes is wrong")
	}
	if got := fs(512, 40).SizesText(); got != "512 KiB chunks, 40 MiB packs" {
		t.Errorf("SizesText = %q", got)
	}
	if got := fs(0, 0).SizesText(); got != "" {
		t.Errorf("SizesText with nothing recorded = %q", got)
	}
}
