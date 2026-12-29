package engine

import (
	"crypto/md5"
	"crypto/sha256"
	"hash"
	"io"
)

// packSink hashes a pack as it is written to it, and keeps nothing else. It is
// an output buffer for Kopia's storages, which reset it when they try again.
// The SHA-256 proves the contents; the MD5 is only for comparing with the ETag
// an S3 provider reports.
type packSink struct {
	sha, md hash.Hash
	n       int
}

func newPackSink() *packSink { return &packSink{sha: sha256.New(), md: md5.New()} }

func (s *packSink) Write(b []byte) (int, error) {
	_, _ = s.sha.Write(b) // a hash never fails
	_, _ = s.md.Write(b)
	s.n += len(b)
	return len(b), nil
}

func (s *packSink) Reset() {
	s.sha.Reset()
	s.md.Reset()
	s.n = 0
}

func (s *packSink) Length() int { return s.n }

func (s *packSink) sum(id string) PackSum {
	return PackSum{ID: id, Size: int64(s.n), SHA256: s.sha.Sum(nil), MD5: s.md.Sum(nil)}
}

// packSums is the SHA-256 and MD5 of what w writes.
func packSums(w io.WriterTo) (sha, md []byte, err error) {
	s := newPackSink()
	if _, err := w.WriteTo(s); err != nil {
		return nil, nil, err
	}
	return s.sha.Sum(nil), s.md.Sum(nil), nil
}
