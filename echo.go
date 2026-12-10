// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxDelay is the largest delay a client may request.
const MaxDelay = 30 * time.Second

// echoWriteTimeout bounds writing an echo response, counted from when the response is about to be
// written.
var echoWriteTimeout = 30 * time.Second

// knob returns the control value from the parsed query (preferred) or header.
func knob(r *http.Request, q url.Values, query, header string) string {
	if q.Has(query) {
		return q.Get(query)
	}
	return r.Header.Get(header)
}

type controls struct {
	status int
	delay  time.Duration
	raw    bool
}

func parseControls(r *http.Request, q map[string][]string, maxDelay time.Duration) (c controls, err error) {
	qv := url.Values(q)
	c.status = http.StatusOK
	if v := knob(r, qv, "_status", "X-Torrap-Status"); v != "" {
		n, e := strconv.Atoi(v)
		if e != nil || n < 100 || n > 599 || n == http.StatusSwitchingProtocols {
			// 101 would tell the client the connection was upgraded when
			// it was not, leaving it hung.
			return c, fmt.Errorf("invalid status %q: want an integer 100-599 other than 101", v)
		}
		c.status = n
	}
	if v := knob(r, qv, "_delay", "X-Torrap-Delay"); v != "" {
		d, e := time.ParseDuration(v)
		if e != nil || d < 0 {
			return c, fmt.Errorf("invalid delay %q: want a non-negative Go duration such as 250ms or 2s", v)
		}
		if maxDelay > 0 {
			c.delay = min(d, maxDelay)
		}
	}
	if v := knob(r, qv, "_raw", "X-Torrap-Raw"); v != "" {
		b, e := strconv.ParseBool(v)
		if e != nil {
			return c, fmt.Errorf("invalid raw flag %q: want 1, 0, true or false", v)
		}
		c.raw = b
	}
	return c, nil
}

// isUnsafeRawContentType reports whether ct is unparsable or names a browser
// inline active-document media type (HTML, XHTML, SVG, XML, PDF, XSL, or
// multipart/x-mixed-replace).
func isUnsafeRawContentType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return true
	}
	return mt == "text/html" || mt == "text/xml" || mt == "application/xml" ||
		strings.HasSuffix(mt, "+xml") || mt == "application/pdf" || mt == "text/pdf" ||
		mt == "text/xsl" || mt == "multipart/x-mixed-replace"
}

// statusWriter records status and bytes written for logging.
type statusWriter struct {
	http.ResponseWriter
	status int
	size   int
}

func (w *statusWriter) WriteHeader(code int) {
	if code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.size += n
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// logTarget is the request target as received without its query, which may carry tokens.
// OPTIONS * and absolute-form targets stay as sent.
func logTarget(r *http.Request) string {
	if r.RequestURI == "" { // a request built in code and passed straight to ServeHTTP
		return r.URL.EscapedPath()
	}
	target, _, _ := strings.Cut(r.RequestURI, "?")
	return target
}

func (t *Torrap) echo(rw http.ResponseWriter, r *http.Request) {
	start := time.Now()
	w := &statusWriter{ResponseWriter: rw}
	// A server WriteTimeout runs from the end of the request headers; over HTTP/2 it resets the
	// stream when it fires, even mid-upload or during _delay. It is lifted here, so ReadTimeout
	// alone bounds the upload, and each response write gets its own budget from armWrite.
	// Writers without deadline support (some embedding setups) ignore both.
	rc := http.NewResponseController(rw)
	_ = rc.SetWriteDeadline(time.Time{})
	armWrite := func() { _ = rc.SetWriteDeadline(time.Now().Add(echoWriteTimeout)) }
	req, body := capture(r, t.max)
	t.store.add(req, t.hub)
	if t.transforms != nil {
		t.transforms.dispatch(req, r.URL.EscapedPath(), body, r.Header.Get("X-Torrap-Delivery"))
	}
	defer func() {
		t.log.LogAttrs(r.Context(), slog.LevelInfo, "request",
			slog.String("method", r.Method),
			slog.String("path", logTarget(r)),
			slog.Int("status", w.status),
			slog.Int("size", w.size),
			slog.Duration("duration", time.Since(start)),
			slog.String("remote", r.RemoteAddr),
			slog.String("id", req.ID),
		)
	}()

	h := w.Header()
	h.Set("X-Torrap-Id", req.ID)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")

	c, err := parseControls(r, req.Query, t.maxDelay)
	if err != nil {
		armWrite()
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if c.delay > 0 {
		timer := time.NewTimer(c.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
	}
	armWrite()

	if c.status < 200 {
		// Informational; the final response follows. HTTP/1.0 clients do
		// not understand 1xx responses and must not be sent one.
		if r.ProtoAtLeast(1, 1) {
			w.WriteHeader(c.status)
		}
		c.status = http.StatusOK
	}

	if c.raw {
		// Echoed bytes are attacker-controlled: sandbox them so they can
		// never script against the UI's origin.
		h.Set("Content-Security-Policy", "sandbox")
		ct := r.Header.Get("Content-Type")
		switch {
		case ct == "":
			h.Set("Content-Type", "application/octet-stream")
		case t.disableRawHTML && isUnsafeRawContentType(ct):
			h.Set("Content-Type", "text/plain; charset=utf-8")
			h.Set("Content-Disposition", "attachment")
		default:
			h.Set("Content-Type", ct)
		}
		writeBody(w, r, c.status, body)
		return
	}
	out := *req
	if out.isJSON {
		out.JSON = json.RawMessage(body)
	}
	writeJSON(w, r, c.status, &out)
}

// safeToIndentJSON reports whether pretty-printing raw with two-space
// indentation stays bounded in depth and output size, preventing quadratic
// expansion on deeply nested JSON payloads.
func safeToIndentJSON(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	limit := max(4<<20, 4*len(raw))
	var depth, proj int
	var inStr, esc bool
	for _, c := range raw {
		proj++
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
		} else {
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
				proj += 1 + 2*depth
			case '}', ']':
				if depth > 0 {
					depth--
				}
				proj += 1 + 2*depth
			case ',':
				proj += 1 + 2*depth
			}
		}
		if depth > 64 || proj > limit {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep & < > readable in URLs and bodies
	indent := true
	if req, ok := v.(*Request); ok {
		indent = safeToIndentJSON(req.JSON)
	}
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		http.Error(w, "encoding error", http.StatusInternalServerError)
		return
	}
	b := buf.Bytes()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	writeBody(w, r, status, b)
}

func writeBody(w http.ResponseWriter, r *http.Request, status int, b []byte) {
	bodyAllowed := status != http.StatusNoContent && status != http.StatusNotModified && status != http.StatusResetContent
	if bodyAllowed {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	} else if status == http.StatusResetContent {
		w.Header().Set("Content-Length", "0")
	}
	w.WriteHeader(status)
	if bodyAllowed && r.Method != http.MethodHead {
		_, _ = w.Write(b)
	}
}
