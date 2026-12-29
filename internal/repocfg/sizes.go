package repocfg

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
)

// The sizes a new repository gets when nothing else is chosen. They are set
// explicitly at creation, so they do not follow Kopia's own defaults.
const (
	DefaultChunkKiB = 4096
	DefaultPackMiB  = 20
)

var (
	// ChunkSizes (KiB) and PackSizes (MiB) are what a new repository can be
	// created with. Kopia allows packs up to maxPackMiB, but a check holds
	// several whole packs in a cache of limited size.
	ChunkSizes = []int{512, 1024, 2048, 4096, 8192}
	PackSizes  = []int{20, 40, 60}

	// kopiaChunkSizes are the average chunk sizes Kopia has a splitter for.
	kopiaChunkSizes = []int{128, 256, 512, 1024, 2048, 4096, 8192}
)

// The pack sizes Kopia accepts.
const (
	minPackMiB = 10
	maxPackMiB = 120
)

// WithDefaultSizes fills in the sizes that were not chosen.
func (c Config) WithDefaultSizes() Config {
	if c.ChunkKiB == 0 {
		c.ChunkKiB = DefaultChunkKiB
	}
	if c.PackMiB == 0 {
		c.PackMiB = DefaultPackMiB
	}
	return c
}

// DefaultSizes says whether a repository created from c gets the default sizes.
func (c Config) DefaultSizes() bool {
	d := c.WithDefaultSizes()
	return d.ChunkKiB == DefaultChunkKiB && d.PackMiB == DefaultPackMiB
}

// ValidateNewSizes accepts only the sizes offered for a new repository.
func (c Config) ValidateNewSizes() error {
	c = c.WithDefaultSizes()
	if !slices.Contains(ChunkSizes, c.ChunkKiB) {
		return errors.New("that chunk size is not one of the choices")
	}
	if !slices.Contains(PackSizes, c.PackMiB) {
		return errors.New("that pack size is not one of the choices")
	}
	return nil
}

// validateSizes accepts 0 (not recorded) and anything Kopia supports: a
// repository that already existed may use a size that is not offered here.
func (c Config) validateSizes() error {
	if c.ChunkKiB != 0 && !slices.Contains(kopiaChunkSizes, c.ChunkKiB) {
		return fmt.Errorf("chunk size %d KiB is invalid", c.ChunkKiB)
	}
	if c.PackMiB != 0 && (c.PackMiB < minPackMiB || c.PackMiB > maxPackMiB) {
		return fmt.Errorf("pack size %d MiB is invalid", c.PackMiB)
	}
	return nil
}

// ChunkName is a chunk size as people read it, "512 KiB" or "4 MiB".
func ChunkName(kib int) string {
	if kib%1024 == 0 {
		return strconv.Itoa(kib/1024) + " MiB"
	}
	return strconv.Itoa(kib) + " KiB"
}

// SizesText describes the recorded sizes, "" when none are.
func (c Config) SizesText() string {
	switch {
	case c.ChunkKiB != 0 && c.PackMiB != 0:
		return fmt.Sprintf("%s chunks, %d MiB packs", ChunkName(c.ChunkKiB), c.PackMiB)
	case c.ChunkKiB != 0:
		return ChunkName(c.ChunkKiB) + " chunks"
	case c.PackMiB != 0:
		return fmt.Sprintf("%d MiB packs", c.PackMiB)
	}
	return ""
}
