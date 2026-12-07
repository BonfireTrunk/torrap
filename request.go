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

// maxFormParts bounds how many multipart parts are described, so a body made
// of thousands of tiny parts cannot amplify into a much larger stored form
// (the same default limit as mime/multipart's ReadForm).
const maxFormParts = 1000

func newID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// capture builds a Request from r, reading at most max body bytes. It also
// returns the captured body bytes, which are not retained in the Request.
func capture(r *http.Request, max int64) (*Request, []byte) {
	req := &Request{
		ID:            newID(),
		Time:          time.Now().UTC(),
		Method:        r.Method,
		Scheme:        "http",
		Host:          r.Host,
		Path:          r.URL.Path,
		Query:         map[string][]string(r.URL.Query()),
		Proto:         r.Proto,
		Headers:       map[string][]string(r.Header.Clone()),
		RemoteAddr:    r.RemoteAddr,
		ContentLength: r.ContentLength,
	}
	if req.Query == nil {
		req.Query = map[string][]string{}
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
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxDiscard))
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
			if utf8.Valid(body[:len(body)-i]) {
				req.Body = string(body[:len(body)-i])
				return
			}
		}
	}
	req.BodyBase64 = base64.StdEncoding.EncodeToString(body)
}

func (req *Request) parseStructured(contentType string, body []byte) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || len(body) == 0 {
		return
	}
	switch {
	case mt == "application/json" || strings.HasSuffix(mt, "+json"):
		if !req.BodyTruncated && !req.BodyIncomplete && json.Valid(body) {
			req.JSON = json.RawMessage(bytes.Clone(body))
		}
	case mt == "application/x-www-form-urlencoded":
		// Keep whatever parsed: one malformed pair should not hide the rest.
		if vals, _ := url.ParseQuery(string(body)); len(vals) > 0 {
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

// clone returns a deep copy of r, so callers may modify it freely.
func (r Request) clone() Request {
	r.Query = cloneValues(r.Query)
	r.Headers = cloneValues(r.Headers)
	r.JSON = bytes.Clone(r.JSON)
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
