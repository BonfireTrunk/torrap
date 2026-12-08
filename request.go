// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Request is a captured HTTP request. It is also the JSON body of the echo
// response and of the API.
type Request struct {
	ID            string              `json:"id"`
	Time          time.Time           `json:"time"`
	Method        string              `json:"method"`
	URL           string              `json:"url"`
	Scheme        string              `json:"scheme"`
	Host          string              `json:"host"`
	Path          string              `json:"path"`
	Query         map[string][]string `json:"query"`
	Proto         string              `json:"proto"`
	Headers       map[string][]string `json:"headers"`
	RemoteAddr    string              `json:"remote_addr"`
	ClientIP      string              `json:"client_ip"`
	ForwardedFor  string              `json:"forwarded_for,omitempty"`
	ContentLength int64               `json:"content_length"`
	BodySize      int                 `json:"body_size"`
	Body          string              `json:"body,omitempty"`
	BodyBase64    string              `json:"body_base64,omitempty"`
	BodyTruncated bool                `json:"body_truncated"`
	// BodyIncomplete is set when reading the body failed part-way, e.g. the client disconnected or
	// the server's read timeout fired; Body then holds only what arrived.
	BodyIncomplete bool            `json:"body_incomplete"`
	Form           *Form           `json:"form,omitempty"`
	JSON           json.RawMessage `json:"json,omitempty"`
	TLS            *TLSInfo        `json:"tls"`

	seq    uint64
	isJSON bool
}

// Form holds parsed urlencoded or multipart form data.
type Form struct {
	Fields map[string][]string `json:"fields,omitempty"`
	Files  []FormFile          `json:"files,omitempty"`
}

// FormFile describes an uploaded file; contents are not retained.
type FormFile struct {
	Field       string `json:"field"`
	Filename    string `json:"filename"`
	Size        int64  `json:"size"`
	ContentType string `json:"content_type,omitempty"`
}

// TLSInfo describes the TLS connection, when there is one.
type TLSInfo struct {
	Version            string `json:"version"`
	CipherSuite        string `json:"cipher_suite"`
	ServerName         string `json:"server_name,omitempty"`
	NegotiatedProtocol string `json:"negotiated_protocol,omitempty"`
}

// maxDiscard bounds how much of an oversized body we read just to drain it.
const maxDiscard = 64 << 20

// maxFormParts bounds how many query parameters, urlencoded fields, or
// multipart parts are parsed, so a body or query made of thousands of tiny
// entries cannot amplify into a much larger stored structure (the same default
// limit as mime/multipart's ReadForm).
const maxFormParts = 1000

// cutAfterN returns the prefix of s before the n-th occurrence of sep,
// bounding the number of sep-delimited pairs to at most n.
func cutAfterN(s string, sep byte, n int) string {
	if n <= 0 {
		return ""
	}
	for i := range len(s) {
		if s[i] == sep {
			n--
			if n == 0 {
				return s[:i]
			}
		}
	}
	return s
}

func newID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// capture builds a Request from r, reading at most max body bytes. It also
// returns the captured body bytes, which are not retained in the Request.
func capture(r *http.Request, max int64) (*Request, []byte) {
	q, _ := url.ParseQuery(cutAfterN(r.URL.RawQuery, '&', maxFormParts))
	if q == nil {
		q = map[string][]string{}
	}
	req := &Request{
		ID:            newID(),
		Time:          time.Now().UTC(),
		Method:        r.Method,
		Scheme:        "http",
		Host:          r.Host,
		Path:          r.URL.Path,
		Query:         map[string][]string(q),
		Proto:         r.Proto,
		Headers:       map[string][]string(r.Header.Clone()),
		RemoteAddr:    r.RemoteAddr,
		ContentLength: r.ContentLength,
	}
	if r.TLS != nil {
		req.Scheme = "https"
		req.TLS = &TLSInfo{
			Version:            tls.VersionName(r.TLS.Version),
			CipherSuite:        tls.CipherSuiteName(r.TLS.CipherSuite),
			ServerName:         r.TLS.ServerName,
			NegotiatedProtocol: r.TLS.NegotiatedProtocol,
		}
	}
	req.URL = req.Scheme + "://" + r.Host + r.URL.RequestURI()
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		req.ClientIP = host
	} else {
		req.ClientIP = r.RemoteAddr
	}
	if vs := r.Header.Values("X-Forwarded-For"); len(vs) > 0 {
		req.ForwardedFor = strings.Join(vs, ", ")
	} else if v := r.Header.Get("X-Real-IP"); v != "" {
		req.ForwardedFor = v
	}

	// Body: read up to max, flag truncation, drain (bounded) the remainder.
	var body []byte
	if r.Body != nil && r.Body != http.NoBody {
		limit := max
		if limit < math.MaxInt64 {
			limit++ // one extra byte detects truncation
		}
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, limit))
		req.BodyIncomplete = err != nil
		if int64(len(body)) > max {
			body = body[:max]
			req.BodyTruncated = true
			if _, drainErr := io.Copy(io.Discard, io.LimitReader(r.Body, maxDiscard)); drainErr != nil {
				req.BodyIncomplete = true
			}
		}
		req.BodySize = len(body)
		req.fillBody(body)
		req.parseStructured(r.Header.Get("Content-Type"), body)
	}
	return req, body
}

func (req *Request) fillBody(body []byte) {
	if len(body) == 0 {
		return
	}
	if utf8.Valid(body) {
		req.Body = string(body)
		return
	}
	if req.BodyTruncated || req.BodyIncomplete { // a cut-off body may end in a split rune
		for i := 1; i < utf8.UTFMax && i < len(body); i++ {
			if utf8.Valid(body[:len(body)-i]) && isIncompleteUTF8Prefix(body[len(body)-i:]) {
				req.Body = string(body[:len(body)-i])
				return
			}
		}
	}
	req.BodyBase64 = base64.StdEncoding.EncodeToString(body)
}

// isIncompleteUTF8Prefix reports whether tail is a strict non-empty prefix of
// a valid RFC 3629 multi-byte UTF-8 sequence.
func isIncompleteUTF8Prefix(tail []byte) bool {
	if len(tail) == 0 || len(tail) >= utf8.UTFMax {
		return false
	}
	b0 := tail[0]
	var width int
	var lo1, hi1 byte = 0x80, 0xbf
	switch {
	case b0 >= 0xc2 && b0 <= 0xdf:
		width = 2
	case b0 == 0xe0:
		width, lo1 = 3, 0xa0
	case b0 >= 0xe1 && b0 <= 0xec || b0 >= 0xee && b0 <= 0xef:
		width = 3
	case b0 == 0xed:
		width, hi1 = 3, 0x9f
	case b0 == 0xf0:
		width, lo1 = 4, 0x90
	case b0 >= 0xf1 && b0 <= 0xf3:
		width = 4
	case b0 == 0xf4:
		width, hi1 = 4, 0x8f
	default:
		return false
	}
	if len(tail) >= width {
		return false
	}
	if len(tail) >= 2 && (tail[1] < lo1 || tail[1] > hi1) {
		return false
	}
	for _, b := range tail[min(len(tail), 2):] {
		if b < 0x80 || b > 0xbf {
			return false
		}
	}
	return true
}

func (req *Request) parseStructured(contentType string, body []byte) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || len(body) == 0 {
		return
	}
	switch {
	case mt == "application/json" || strings.HasSuffix(mt, "+json"):
		if !req.BodyTruncated && !req.BodyIncomplete && json.Valid(body) {
			// Retain only the flag at rest; Body (or BodyBase64) already holds
			// the payload, avoiding storing a second copy in the ring buffer.
			req.isJSON = true
		}
	case mt == "application/x-www-form-urlencoded":
		// Keep whatever parsed: one malformed pair should not hide the rest.
		if vals, _ := url.ParseQuery(cutAfterN(string(body), '&', maxFormParts)); len(vals) > 0 {
			req.Form = &Form{Fields: vals}
		}
	case strings.HasPrefix(mt, "multipart/"):
		if b := params["boundary"]; b != "" {
			req.Form = parseMultipart(body, b)
		}
	}
}

func parseMultipart(body []byte, boundary string) *Form {
	f := &Form{Fields: map[string][]string{}}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for range maxFormParts {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		name := p.FormName()
		if fn := p.FileName(); fn != "" {
			n, _ := io.Copy(io.Discard, p)
			f.Files = append(f.Files, FormFile{
				Field: name, Filename: fn, Size: n,
				ContentType: p.Header.Get("Content-Type"),
			})
			continue
		}
		v, _ := io.ReadAll(io.LimitReader(p, 1<<20))
		f.Fields[name] = append(f.Fields[name], string(v))
	}
	if len(f.Fields) == 0 && len(f.Files) == 0 {
		return nil
	}
	if len(f.Fields) == 0 {
		f.Fields = nil
	}
	return f
}

// withJSON materializes JSON from the stored body representation on a value copy.
func (r Request) withJSON() Request {
	if r.isJSON && len(r.JSON) == 0 {
		if r.Body != "" {
			r.JSON = json.RawMessage(r.Body)
		} else if r.BodyBase64 != "" {
			// json.Valid accepts raw non-UTF-8 bytes inside JSON string literals,
			// in which case fillBody stored the payload in BodyBase64.
			if b, err := base64.StdEncoding.DecodeString(r.BodyBase64); err == nil {
				r.JSON = json.RawMessage(b)
			}
		}
	}
	return r
}

// clone returns a deep copy of r, so callers may modify it freely.
func (r Request) clone() Request {
	r.Query = cloneValues(r.Query)
	r.Headers = cloneValues(r.Headers)
	if len(r.JSON) > 0 {
		r.JSON = bytes.Clone(r.JSON)
	} else if r.isJSON {
		r = r.withJSON()
	}
	if r.Form != nil {
		f := Form{Fields: cloneValues(r.Form.Fields), Files: slices.Clone(r.Form.Files)}
		r.Form = &f
	}
	if r.TLS != nil {
		t := *r.TLS
		r.TLS = &t
	}
	return r
}

func cloneValues(m map[string][]string) map[string][]string {
	if m == nil {
		return nil
	}
	out := make(map[string][]string, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}
