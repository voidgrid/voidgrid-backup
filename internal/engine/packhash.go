package engine

import (
	"crypto/md5"
	"crypto/sha256"
	"io"
)

// packSums is a pack's SHA-256, which proves its contents, and its MD5, which
// is only for comparing with the ETag an S3 provider reports.
func packSums(w io.WriterTo) (sha, md []byte, err error) {
	s, m := sha256.New(), md5.New()
	if _, err := w.WriteTo(io.MultiWriter(s, m)); err != nil {
		return nil, nil, err
	}
	return s.Sum(nil), m.Sum(nil), nil
}
