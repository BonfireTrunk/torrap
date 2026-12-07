// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MaxDelay is the largest delay a client may request.
const MaxDelay = 30 * time.Second

// knob returns the control value from the query (preferred) or header.
func knob(r *http.Request, query, header string) string {
	if q := r.URL.Query(); q.Has(query) {
		return q.Get(query)
	}
	return r.Header.Get(header)
}

type controls struct {
	status int
	delay  time.Duration
	raw    bool
}

func parseControls(r *http.Request) (c controls, err error) {
	c.status = http.StatusOK
	if v := knob(r, "_status", "X-Torrap-Status"); v != "" {
		n, e := strconv.Atoi(v)
		if e != nil || n < 100 || n > 599 || n == http.StatusSwitchingProtocols {
			// 101 would tell the client the connection was upgraded when
			// it was not, leaving it hung.
			return c, fmt.Errorf("invalid status %q: want an integer 100-599 other than 101", v)
		}
		c.status = n
	}
	if v := knob(r, "_delay", "X-Torrap-Delay"); v != "" {
		d, e := time.ParseDuration(v)
		if e != nil || d < 0 {
			return c, fmt.Errorf("invalid delay %q: want a non-negative Go duration such as 250ms or 2s", v)
		}
		c.delay = min(d, MaxDelay)
	}
	if v := knob(r, "_raw", "X-Torrap-Raw"); v != "" {
		b, e := strconv.ParseBool(v)
		if e != nil {
			return c, fmt.Errorf("invalid raw flag %q: want 1, 0, true or false", v)
		}
		c.raw = b
	}
	return c, nil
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
	req, body := capture(r, t.max)
	t.store.add(req)
	t.hub.publish(event{name: "request", req: req})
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

	c, err := parseControls(r)
	if err != nil {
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
		if ct := r.Header.Get("Content-Type"); ct != "" {
			h.Set("Content-Type", ct)
		} else {
			h.Set("Content-Type", "application/octet-stream")
		}
		writeBody(w, r, c.status, body)
		return
	}
	writeJSON(w, r, c.status, req)
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep & < > readable in URLs and bodies
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		http.Error(w, "encoding error", http.StatusInternalServerError)
		return
	}
	b := buf.Bytes()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	writeBody(w, r, status, b)
}

func writeBody(w http.ResponseWriter, r *http.Request, status int, b []byte) {
	bodyAllowed := status != http.StatusNoContent && status != http.StatusNotModified
	if bodyAllowed {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	}
	w.WriteHeader(status)
	if bodyAllowed && r.Method != http.MethodHead {
		_, _ = w.Write(b)
	}
}
