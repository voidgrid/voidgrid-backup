// Package s3test is a small in-memory S3 server for tests: enough of the API
// for a Kopia repository, and ETags the test chooses.
package s3test

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Server holds one bucket, called "bucket".
type Server struct {
	Endpoint string // host:port, plain HTTP

	mu      sync.Mutex
	objects map[string]object
	etag    func([]byte) string
	gets    int
	sent    Requests
	class   func(asked string) (string, error)
	stat    bool   // answers a stat with the class
	archive string // the class whose objects cannot be read
}

// Requests is what clients asked for and got.
type Requests struct {
	Down        int64 // bytes of objects
	Lists, Puts int64
	Gets        int64 // of an object, its metadata only included
}

// Sent is everything since the start.
func (s *Server) Sent() Requests {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent
}

func (s *Server) count(r Requests) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent.Down += r.Down
	s.sent.Lists += r.Lists
	s.sent.Puts += r.Puts
	s.sent.Gets += r.Gets
}

// countingWriter counts the body of a reply.
type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (w *countingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.n += int64(n)
	return n, err
}

type object struct {
	body  []byte
	class string
	etag  string
	at    time.Time
}

// MD5 is the ETag of most providers.
func MD5(b []byte) string {
	s := md5.Sum(b)
	return hex.EncodeToString(s[:])
}

// Start runs the server until the test ends. etag makes the ETag of an object
// as it is stored.
func Start(t *testing.T, etag func([]byte) string) *Server {
	t.Helper()
	s := &Server{objects: map[string]object{}, etag: etag}
	h := httptest.NewServer(s)
	t.Cleanup(h.Close)
	s.Endpoint = strings.TrimPrefix(h.URL, "http://")
	return s
}

// SetETag changes how the ETags of objects stored from now on are made.
func (s *Server) SetETag(etag func([]byte) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.etag = etag
}

// SetClass changes the class objects are put in, given the one asked for. An
// error refuses the upload. In a stat the class is only named with inStat.
func (s *Server) SetClass(class func(asked string) (string, error), inStat bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.class, s.stat = class, inStat
}

// SetArchive makes the objects in a class unreadable, as an archive's are until
// they are requested back.
func (s *Server) SetArchive(class string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.archive = class
}

// Classes is the class of every object, by key.
func (s *Server) Classes() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for k, o := range s.objects {
		out[k] = o.class
	}
	return out
}

// Move puts an object in another class, as a rule of the operator's would.
func (s *Server) Move(key, class string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.objects[key]
	o.class = class
	s.objects[key] = o
}

// Objects is a copy of what is stored, by key.
func (s *Server) Objects() map[string][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]byte{}
	for k, o := range s.objects {
		out[k] = bytes.Clone(o.body)
	}
	return out
}

// Put stores an object as if it had been uploaded; nil deletes it.
func (s *Server) Put(key string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if body == nil {
		delete(s.objects, key)
		return
	}
	s.objects[key] = object{body: body, class: "STANDARD", etag: s.etag(body), at: time.Now()}
}

// PackReads is how many times a pack was downloaded.
func (s *Server) PackReads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets
}

type listResult struct {
	XMLName     xml.Name `xml:"ListBucketResult"`
	Name        string
	Prefix      string
	KeyCount    int
	MaxKeys     int
	IsTruncated bool
	Contents    []listEntry
}

type listEntry struct {
	Key          string
	LastModified string
	ETag         string
	Size         int
	StorageClass string `xml:",omitempty"`
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/bucket"), "/")
	q := r.URL.Query()
	if key == "" {
		w.Header().Set("Content-Type", "application/xml")
		if q.Has("location") {
			_, _ = io.WriteString(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></LocationConstraint>`)
			return
		}
		s.count(Requests{Lists: 1})
		s.list(w, q.Get("prefix"))
		return
	}
	switch r.Method {
	case http.MethodPut:
		body, err := payload(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		class := "STANDARD"
		if asked := r.Header.Get("X-Amz-Storage-Class"); asked != "" {
			class = asked
			s.mu.Lock()
			f := s.class
			s.mu.Unlock()
			if f != nil {
				if class, err = f(asked); err != nil {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `<Error><Code>InvalidStorageClass</Code><Message>`+err.Error()+`</Message></Error>`)
					return
				}
			}
		}
		s.Put(key, body)
		s.Move(key, class)
		s.count(Requests{Puts: 1})
		s.mu.Lock()
		w.Header().Set("ETag", `"`+s.objects[key].etag+`"`)
		s.mu.Unlock()
	case http.MethodDelete:
		s.Put(key, nil)
		w.WriteHeader(http.StatusNoContent)
	default:
		s.count(Requests{Gets: 1})
		s.mu.Lock()
		o, ok := s.objects[key]
		archived := s.archive
		if ok && r.Method == http.MethodGet && strings.HasPrefix(key[strings.LastIndex(key, "/")+1:], "p") {
			s.gets++
		}
		s.mu.Unlock()
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>no such key</Message></Error>`)
			}
			return
		}
		if r.Method == http.MethodGet && archived != "" && o.class == archived {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<Error><Code>InvalidObjectState</Code><Message>the object is archived</Message></Error>`)
			return
		}
		w.Header().Set("ETag", `"`+o.etag+`"`)
		if s.stat && o.class != "STANDARD" {
			w.Header().Set("X-Amz-Storage-Class", o.class)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		cw := &countingWriter{ResponseWriter: w}
		http.ServeContent(cw, r, "", o.at, bytes.NewReader(o.body))
		s.count(Requests{Down: cw.n})
	}
}

func (s *Server) list(w io.Writer, prefix string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := listResult{Name: "bucket", Prefix: prefix, MaxKeys: 1000}
	for k, o := range s.objects {
		if strings.HasPrefix(k, prefix) {
			res.Contents = append(res.Contents, listEntry{Key: k, LastModified: o.at.UTC().Format(time.RFC3339), ETag: `"` + o.etag + `"`, Size: len(o.body), StorageClass: o.class})
		}
	}
	slices.SortFunc(res.Contents, func(a, b listEntry) int { return strings.Compare(a.Key, b.Key) })
	res.KeyCount = len(res.Contents)
	_ = xml.NewEncoder(w).Encode(res)
}

// payload is the uploaded object, without the signed chunks a client wraps it
// in over plain HTTP.
func payload(r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return io.ReadAll(r.Body)
	}
	in := bufio.NewReader(r.Body)
	var out bytes.Buffer
	for {
		head, err := in.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, _, _ := strings.Cut(strings.TrimSpace(head), ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			_, err = io.Copy(io.Discard, in)
			return out.Bytes(), err
		}
		if _, err := io.CopyN(&out, in, n); err != nil {
			return nil, err
		}
		if _, err := in.Discard(2); err != nil {
			return nil, err
		}
	}
}
