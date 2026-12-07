// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
)

//go:embed ui
var uiFS embed.FS

var heartbeat = 15 * time.Second

// sseWriteTimeout bounds each write on an event stream, so a client that stops reading cannot hold
// the handler goroutine and connection open indefinitely.
var sseWriteTimeout = 10 * time.Second

// depthMeta tells the UI how many path segments the prefix has, so it can
// find the echo server's mount point from its own URL.
const depthMeta = `<meta name="torrap-depth" content="1">`

func (t *Torrap) newUIMux() http.Handler {
	sub, err := fs.Sub(uiFS, "ui")
	if err != nil {
		panic(err)
	}
	index, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		panic(err)
	}
	appCSS, err := fs.ReadFile(sub, "app.css")
	if err != nil {
		panic(err)
	}
	appJS, err := fs.ReadFile(sub, "app.js")
	if err != nil {
		panic(err)
	}
	if !bytes.Contains(index, []byte(depthMeta)) {
		panic("torrap: index.html lacks the depth meta tag")
	}
	depth := strconv.Itoa(strings.Count(t.prefix, "/"))
	index = bytes.Replace(index, []byte(depthMeta), []byte(strings.Replace(depthMeta, "1", depth, 1)), 1)
	p := t.prefix
	m := http.NewServeMux()
	cop := http.NewCrossOriginProtection()

	// The bare prefix redirects with a relative Location so it keeps
	// working when mounted behind http.StripPrefix.
	m.HandleFunc("GET "+p, func(w http.ResponseWriter, r *http.Request) {
		base := path.Base(p)
		target := base + "/"
		if strings.Contains(base, ":") {
			// RFC 3986: a relative first segment containing ":" must start with "./"
			// so clients do not parse the prefix before ":" as a URI scheme.
			target = "./" + target
		}
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		// Set Location by hand: http.Redirect would make it absolute.
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusMovedPermanently)
	})
	m.HandleFunc("GET "+p+"/{$}", func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-cache")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		_, _ = w.Write(index)
	})
	// Serve only the two static assets explicitly so unpatched ui/index.html is
	// never exposed under /assets/.
	m.HandleFunc("GET "+p+"/assets/app.css", func(w http.ResponseWriter, r *http.Request) {
		serveAsset(w, r, "text/css; charset=utf-8", appCSS)
	})
	m.HandleFunc("GET "+p+"/assets/app.js", func(w http.ResponseWriter, r *http.Request) {
		serveAsset(w, r, "text/javascript; charset=utf-8", appJS)
	})
	m.HandleFunc("GET "+p+"/api/requests", guardAPI(cop, t.apiList))
	m.HandleFunc("DELETE "+p+"/api/requests", guardAPI(cop, t.apiClear))
	m.HandleFunc("GET "+p+"/api/requests/{id}", guardAPI(cop, t.apiGet))
	m.HandleFunc("GET "+p+"/api/stream", guardAPI(cop, t.apiStream))
	return withUIHeaders(m)
}

func serveAsset(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "no-cache")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func withUIHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		next.ServeHTTP(w, r)
	})
}

func guardAPI(cop *http.CrossOriginProtection, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// CrossOriginProtection only checks unsafe methods, but captured requests must not be
		// readable from another origin either, so reads are checked as if they were writes.
		// Top-level navigations cannot hand the response to another site and stay allowed.
		check := r
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if r.Header.Get("Sec-Fetch-Mode") == "navigate" {
				next(w, r)
				return
			}
			check = r.Clone(r.Context())
			check.Method = http.MethodPost
		}
		if err := cop.Check(check); err != nil {
			apiJSON(w, r, http.StatusForbidden, map[string]string{"error": "cross-origin request blocked"})
			return
		}
		next(w, r)
	}
}

func apiJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func (t *Torrap) apiList(w http.ResponseWriter, r *http.Request) {
	list, seq := t.store.listWithSeq()
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Torrap-Seq", strconv.FormatUint(seq, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	// Stored requests are immutable; encoding one element at a time means the
	// whole JSON array is never held in memory at once.
	if _, err := w.Write([]byte{'['}); err != nil {
		return
	}
	for i := range list {
		if i > 0 {
			if _, err := w.Write([]byte{','}); err != nil {
				return
			}
		}
		b, err := json.Marshal(&list[i])
		if err != nil {
			return
		}
		if _, err := w.Write(b); err != nil {
			return
		}
	}
	_, _ = w.Write([]byte("]\n"))
}

func (t *Torrap) apiClear(w http.ResponseWriter, r *http.Request) {
	seq := t.clearWithSeq()
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Torrap-Seq", strconv.FormatUint(seq, 10))
	w.WriteHeader(http.StatusNoContent)
}

func (t *Torrap) apiGet(w http.ResponseWriter, r *http.Request) {
	req, ok := t.store.get(r.PathValue("id"))
	if !ok {
		apiJSON(w, r, http.StatusNotFound, map[string]string{"error": "request not found"})
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	apiJSON(w, r, http.StatusOK, req)
}

func (t *Torrap) apiStream(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	rc := http.NewResponseController(w)
	// SSE connections are long-lived: arm a write deadline only around each
	// active write+flush and clear it immediately once flushed so an idle
	// stream (including over HTTP/2) never trips a stale write deadline.
	send := func(fn func() error) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		if err := fn(); err != nil {
			return false
		}
		if err := rc.Flush(); err != nil {
			return false
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return true
	}

	_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	w.WriteHeader(http.StatusOK)

	events, cancel := t.hub.subscribe()
	defer cancel()

	if !send(func() error {
		_, err := fmt.Fprint(w, "retry: 2000\n: connected\n\n")
		return err
	}) {
		return
	}

	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			if !send(func() error {
				_, err := fmt.Fprint(w, ": ping\n\n")
				return err
			}) {
				return
			}
		case ev, ok := <-events:
			if !ok {
				return // fell too far behind: the client reconnects and reloads
			}
			if ev.req != nil {
				b, err := json.Marshal(ev.req)
				if err != nil {
					return
				}
				if !send(func() error {
					_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.seq, ev.name, b)
					return err
				}) {
					return
				}
			} else {
				if !send(func() error {
					_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: {\"seq\":%d}\n\n", ev.seq, ev.name, ev.seq)
					return err
				}) {
					return
				}
			}
		}
	}
}
