package repocfg

import (
	"fmt"
	"regexp"
	"strings"
)

var classID = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,40}$`)

// CleanClass is a storage class as it is kept: "" for Standard.
func CleanClass(s string) string {
	if s = strings.ToUpper(strings.TrimSpace(s)); s == "STANDARD" {
		return ""
	}
	return s
}

// DataClass is the storage class of the data packs, "" for Standard and for
// storage without classes.
func (c Config) DataClass() string {
	if c.S3 == nil {
		return ""
	}
	return c.S3.DataClass
}

// WithDataClass is the config with another class. Only S3 has one.
func (c Config) WithDataClass(class string) Config {
	if c.S3 != nil {
		s := *c.S3
		s.DataClass = CleanClass(class)
		c.S3 = &s
	}
	return c
}

// CheckInstant refuses the archive classes, whose files cannot be read until
// they are requested back, which takes hours. Kopia does not work with them.
// Every known provider that has such classes uses these names for them.
func CheckInstant(class string) error {
	if c := CleanClass(class); c == "GLACIER" || c == "DEEP_ARCHIVE" {
		return Archive(c)
	}
	return nil
}

// Archive is the error for a class whose files cannot be read at once.
func Archive(class string) error {
	return fmt.Errorf("files in the class %s cannot be read until they are requested back, which can take hours, and Kopia does not work with such classes; choose one that can be read at once", class)
}
