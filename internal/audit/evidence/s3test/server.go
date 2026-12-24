// Package s3test is a synthetic S3 endpoint for tests: just enough of the
// protocol for the evidence backend, with fault switches. It is not S3 and
// passing against it qualifies no real store.
package s3test

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type version struct {
	ID     string
	Data   []byte
	At     time.Time
	Delete bool
}

// Server is one bucket named "evidence".
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	objects  map[string][]version
	next     int
	Requests []string

	Down              bool // every request fails with 503
	LoseResponse      bool // PutObject stores, then answers 500
	IgnoreConditional bool // a backend without If-None-Match support
	VersioningOff     bool
	NoLock            bool
	RejectCheckpoints bool // checkpoint writes fail with 503 and store nothing; probes work
	PageSize          int
}

// New starts the server on loopback.
func New() *Server {
	s := &Server{objects: map[string][]version{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Overwrite adds a version, as a writer without conditional-write enforcement
// or an administrator could. Delete adds a delete marker.
func (s *Server) Overwrite(key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add(key, data, false)
}

// Delete adds a delete marker.
func (s *Server) Delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add(key, nil, true)
}

// Keys lists keys with at least one version.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var k []string
	for key := range s.objects {
		k = append(k, key)
	}
	sort.Strings(k)
	return k
}

// Set changes switches safely while the server runs.
func (s *Server) Set(f func(s *Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

func (s *Server) add(key string, data []byte, del bool) {
	s.next++
	s.objects[key] = append(s.objects[key], version{fmt.Sprintf("v%d", s.next), append([]byte(nil), data...), time.Now().UTC(), del})
}

func fail(w http.ResponseWriter, code int, name string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>synthetic</Message></Error>", name)
}

type xmlVersion struct {
	Key, VersionId, LastModified string
	Size                         int
}

type listResult struct {
	XMLName             xml.Name `xml:"ListVersionsResult"`
	IsTruncated         bool
	NextKeyMarker       string       `xml:",omitempty"`
	NextVersionIdMarker string       `xml:",omitempty"`
	Version             []xmlVersion `xml:"Version"`
	DeleteMarker        []xmlVersion `xml:"DeleteMarker"`
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Requests = append(s.Requests, r.Method+" "+r.URL.RequestURI()+" auth="+strings.SplitN(r.Header.Get("Authorization"), "/", 2)[0])
	if s.Down {
		fail(w, http.StatusServiceUnavailable, "SlowDown")
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	q := r.URL.Query()
	switch {
	case bucket != "evidence" || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 "):
		fail(w, http.StatusForbidden, "AccessDenied")
	case q.Has("versioning"):
		status := "Enabled"
		if s.VersioningOff {
			status = "Suspended"
		}
		_, _ = fmt.Fprintf(w, "<VersioningConfiguration><Status>%s</Status></VersioningConfiguration>", status)
	case q.Has("object-lock"):
		if s.NoLock {
			fail(w, http.StatusNotFound, "ObjectLockConfigurationNotFoundError")
			return
		}
		_, _ = io.WriteString(w, "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Days>30</Days></DefaultRetention></Rule></ObjectLockConfiguration>")
	case q.Has("versions"):
		s.list(w, q.Get("prefix"), q.Get("key-marker"), q.Get("version-id-marker"), q.Get("max-keys"))
	case r.Method == http.MethodPut:
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			fail(w, http.StatusBadRequest, "IncompleteBody")
			return
		}
		if s.RejectCheckpoints && !strings.Contains(key, "probe/") {
			fail(w, http.StatusServiceUnavailable, "SlowDown")
			return
		}
		versions := s.objects[key]
		exists := len(versions) > 0 && !versions[len(versions)-1].Delete
		if r.Header.Get("If-None-Match") == "*" && exists && !s.IgnoreConditional {
			fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		s.add(key, body, false)
		if s.LoseResponse && !strings.Contains(key, "probe/") {
			fail(w, http.StatusInternalServerError, "InternalError")
		}
	case r.Method == http.MethodGet:
		for _, v := range s.objects[key] {
			if v.ID == q.Get("versionId") && !v.Delete {
				_, _ = io.Copy(w, bytes.NewReader(v.Data))
				return
			}
		}
		fail(w, http.StatusNotFound, "NoSuchKey")
	default:
		fail(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

func (s *Server) list(w http.ResponseWriter, prefix, keyMarker, versionMarker, maxKeys string) {
	limit, _ := strconv.Atoi(maxKeys)
	if s.PageSize > 0 {
		limit = s.PageSize
	}
	var keys []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var res listResult
	n := 0
	for _, k := range keys {
		if k < keyMarker || (k == keyMarker && versionMarker == "") {
			continue
		}
		skipping := k == keyMarker
		for _, v := range s.objects[k] {
			if skipping {
				skipping = v.ID != versionMarker
				continue
			}
			if limit > 0 && n == limit {
				res.IsTruncated = true
				_ = xml.NewEncoder(w).Encode(res)
				return
			}
			x := xmlVersion{k, v.ID, v.At.Format(time.RFC3339), len(v.Data)}
			if v.Delete {
				res.DeleteMarker = append(res.DeleteMarker, x)
			} else {
				res.Version = append(res.Version, x)
			}
			res.NextKeyMarker, res.NextVersionIdMarker = k, v.ID
			n++
		}
	}
	res.NextKeyMarker, res.NextVersionIdMarker = "", ""
	_ = xml.NewEncoder(w).Encode(res)
}
