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

const heartbeat = 15 * time.Second

// sseWriteTimeout bounds each write on an event stream, so a client that stops reading cannot hold
// the handler goroutine and connection open indefinitely.
const sseWriteTimeout = 10 * time.Second

// depthMeta tells the UI how many path segments the prefix has, so it can
// find the echo server's mount point from its own URL.
const depthMeta = `<meta name="torrap-depth" content="1">`

func (t *Torrap) newUIMux() *http.ServeMux {
	sub, err := fs.Sub(uiFS, "ui")
	if err != nil {
		panic(err)
	}
	index, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		panic(err)
	}
	if !bytes.Contains(index, []byte(depthMeta)) {
		panic("torrap: index.html lacks the depth meta tag")
	}
	depth := strconv.Itoa(strings.Count(t.prefix, "/"))
	index = bytes.Replace(index, []byte(depthMeta), []byte(strings.Replace(depthMeta, "1", depth, 1)), 1)
	assets := http.FileServerFS(sub)
	p := t.prefix
	m := http.NewServeMux()

	// The bare prefix redirects with a relative Location so it keeps
	// working when mounted behind http.StripPrefix.
	m.HandleFunc("GET "+p, func(w http.ResponseWriter, r *http.Request) {
		target := path.Base(p) + "/"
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
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'")
		_, _ = w.Write(index)
	})
	m.Handle("GET "+p+"/assets/", http.StripPrefix(p+"/assets/", noCache(assets)))
	m.HandleFunc("GET "+p+"/api/requests", t.apiList)
	m.HandleFunc("DELETE "+p+"/api/requests", t.apiClear)
	m.HandleFunc("GET "+p+"/api/requests/{id}", t.apiGet)
	m.HandleFunc("GET "+p+"/api/stream", t.apiStream)
	return m
}

func noCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}

func apiJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (t *Torrap) apiList(w http.ResponseWriter, r *http.Request) {
	apiJSON(w, http.StatusOK, t.Requests())
}

func (t *Torrap) apiClear(w http.ResponseWriter, r *http.Request) {
	t.Clear()
	w.WriteHeader(http.StatusNoContent)
}

func (t *Torrap) apiGet(w http.ResponseWriter, r *http.Request) {
	req, ok := t.store.get(r.PathValue("id"))
	if !ok {
		apiJSON(w, http.StatusNotFound, map[string]string{"error": "request not found"})
		return
	}
	apiJSON(w, http.StatusOK, req)
}

func (t *Torrap) apiStream(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	// SSE connections are long-lived: each write gets its own deadline in place of any server
	// WriteTimeout. Writers without deadline support (some embedding setups) ignore it.
	arm := func() { _ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)) }
	arm()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	events, cancel := t.hub.subscribe()
	defer cancel()

	if _, err := fmt.Fprint(w, "retry: 2000\n: connected\n\n"); err != nil {
		return
	}
	if rc.Flush() != nil {
		return
	}

	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		var err error
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			arm()
			_, err = fmt.Fprint(w, ": ping\n\n")
		case ev, ok := <-events:
			if !ok {
				return // fell too far behind: the client reconnects and reloads
			}
			arm()
			if ev.req != nil {
				var b []byte
				if b, err = json.Marshal(ev.req); err == nil {
					_, err = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.req.ID, ev.name, b)
				}
			} else {
				_, err = fmt.Fprintf(w, "event: %s\ndata: {}\n\n", ev.name)
			}
		}
		if err != nil {
			return
		}
		if rc.Flush() != nil {
			return
		}
	}
}
