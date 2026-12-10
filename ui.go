// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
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

const uiCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"

type uiAssets struct {
	index     []byte
	indexHead []byte
	indexTail []byte
	appCSS    []byte
	appJS     []byte
	cop       *http.CrossOriginProtection
}

// loadUIAssets loads embedded static assets and CrossOriginProtection once so
// every Torrap instance shares them without duplicating asset buffers or muxes.
var loadUIAssets = sync.OnceValue(func() *uiAssets {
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
	head, tail, ok := bytes.Cut(index, []byte(depthMeta))
	if !ok {
		panic("torrap: index.html lacks the depth meta tag")
	}
	return &uiAssets{
		index:     index,
		indexHead: head,
		indexTail: tail,
		appCSS:    appCSS,
		appJS:     appJS,
		cop:       http.NewCrossOriginProtection(),
	}
})

// cleanUIRelPath normalizes an escaped path starting with "/" within a UI
// mount. It preserves %2F inside segments and rejects any parent segment that
// would cross above the mount root at any step.
func cleanUIRelPath(esc string) (string, bool) {
	if !strings.HasPrefix(esc, "/") {
		return "", false
	}
	var segs []string
	for seg := range strings.SplitSeq(esc[1:], "/") {
		switch {
		case seg == "" || seg == "." || strings.EqualFold(seg, "%2e"):
			continue
		case seg == ".." || strings.EqualFold(seg, "%2e%2e") || strings.EqualFold(seg, ".%2e") || strings.EqualFold(seg, "%2e."):
			if len(segs) == 0 {
				return "", false
			}
			segs = segs[:len(segs)-1]
		default:
			segs = append(segs, seg)
		}
	}
	if len(segs) == 0 {
		return "/", true
	}
	out := "/" + strings.Join(segs, "/")
	if strings.HasSuffix(esc, "/") {
		out += "/"
	}
	return out, true
}

// rawMountBase extracts the raw (escaped) final path segment and whether the
// original request path ended with "/" from r.RequestURI.
func rawMountBase(r *http.Request) (escapedBase string, hadTrailingSlash bool) {
	raw, _, _ := strings.Cut(r.RequestURI, "?")
	if raw == "" || raw == "*" {
		return "", false
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		if i := strings.Index(raw[strings.Index(raw, "://")+3:], "/"); i >= 0 {
			raw = raw[strings.Index(raw, "://")+3+i:]
		} else {
			return "", false
		}
	}
	hadTrailingSlash = strings.HasSuffix(raw, "/")
	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		return "", hadTrailingSlash
	}
	seg := trimmed[strings.LastIndex(trimmed, "/")+1:]
	if seg != "" && seg != "." && seg != ".." {
		escapedBase = seg
	}
	return escapedBase, hadTrailingSlash
}

type uiHandler struct {
	t *Torrap
}

func (h uiHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	esc := r.URL.EscapedPath()
	if esc == "" {
		base, slashed := rawMountBase(r)
		if slashed {
			h.t.serveUI(w, r, "/", 1, "")
			return
		}
		h.t.serveUI(w, r, "", 1, bareTarget(base))
		return
	}
	// http.StripPrefix("/ui/", ...) leaves relative remainders like "assets/app.js".
	if !strings.HasPrefix(esc, "/") {
		esc = "/" + esc
	}
	rel, ok := cleanUIRelPath(esc)
	if !ok {
		setUIHeaders(w.Header())
		http.NotFound(w, r)
		return
	}
	if rel == "/" && !strings.HasSuffix(esc, "/") {
		h.t.serveUI(w, r, "", 1, dotRedirectTarget(esc))
		return
	}
	h.t.serveUI(w, r, rel, 1, "")
}

func (t *Torrap) serveUI(w http.ResponseWriter, r *http.Request, relPath string, depth int, redirectTarget string) {
	setUIHeaders(w.Header())
	assets := loadUIAssets()

	switch {
	case relPath == "":
		if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		redirectRelative(w, r, redirectTarget)
	case relPath == "/":
		if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		t.serveIndex(w, r, assets, depth)
	case relPath == "/assets/app.css":
		if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		serveAsset(w, r, "text/css; charset=utf-8", assets.appCSS)
	case relPath == "/assets/app.js":
		if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		serveAsset(w, r, "text/javascript; charset=utf-8", assets.appJS)
	case relPath == "/api/transforms" || strings.HasPrefix(relPath, "/api/transforms/"):
		if t.transforms == nil || t.transforms.mode(r) == "off" {
			http.NotFound(w, r)
			return
		}
		if allowAPI(assets.cop, w, r) {
			t.transforms.serve(w, r, strings.TrimPrefix(relPath, "/api/transforms"))
		}
	case relPath == "/api/requests":
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			if allowAPI(assets.cop, w, r) {
				t.apiList(w, r)
			}
		case http.MethodDelete:
			if allowAPI(assets.cop, w, r) {
				t.apiClear(w, r)
			}
		default:
			w.Header().Set("Allow", "DELETE, GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		}
	case relPath == "/api/stream":
		if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		if allowAPI(assets.cop, w, r) {
			t.apiStream(w, r)
		}
	case strings.HasPrefix(relPath, "/api/requests/"):
		rawID := strings.TrimPrefix(relPath, "/api/requests/")
		if rawID == "" || strings.Contains(rawID, "/") {
			http.NotFound(w, r)
			return
		}
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.Contains(id, "/") {
			http.NotFound(w, r)
			return
		}
		if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		if allowAPI(assets.cop, w, r) {
			t.apiGet(w, r, id)
		}
	default:
		http.NotFound(w, r)
	}
}

func allowMethods(w http.ResponseWriter, r *http.Request, allowed ...string) bool {
	if slices.Contains(allowed, r.Method) {
		return true
	}
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
	return false
}

func bareTarget(base string) string {
	if base == "" || base == "." || base == "/" {
		return "./"
	}
	if strings.Contains(base, ":") {
		// RFC 3986: a relative first segment containing ":" must start with "./"
		// so clients do not parse the prefix before ":" as a URI scheme.
		return "./" + base + "/"
	}
	return base + "/"
}

// dotRedirectTarget computes the relative redirect from a non-slashed path
// under the mount root that cleans back to "/" (such as "/." or "/a/..") so
// raw RFC 3986 clients resolve it back to the mount root's trailing slash.
func dotRedirectTarget(rem string) string {
	dir := rem[:strings.LastIndex(rem, "/")+1]
	if dir == "/" {
		return "./"
	}
	depth := 0
	for seg := range strings.SplitSeq(dir[1:len(dir)-1], "/") {
		switch seg {
		case ".":
		case "..":
			if depth > 0 {
				depth--
			}
		default:
			depth++
		}
	}
	if depth == 0 {
		return "./"
	}
	return strings.Repeat("../", depth)
}

// redirectRelative emits a relative 301 redirect so mounting behind
// http.StripPrefix keeps working without leaking or dropping the outer mount.
func redirectRelative(w http.ResponseWriter, r *http.Request, target string) {
	if target == "" {
		target = "./"
	}
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	// Set Location by hand: http.Redirect would make it absolute.
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusMovedPermanently)
}

func (t *Torrap) serveIndex(w http.ResponseWriter, r *http.Request, assets *uiAssets, depth int) {
	w.Header().Set("Content-Security-Policy", uiCSP)
	mode := "off"
	if t.transforms != nil {
		mode = t.transforms.mode(r)
	}
	if depth == 1 && t.sendURL == "" && mode == "off" {
		serveAsset(w, r, "text/html; charset=utf-8", assets.index)
		return
	}
	buf := make([]byte, 0, len(assets.index)+len(t.sendURL)+64)
	buf = append(buf, assets.indexHead...)
	buf = append(buf, `<meta name="torrap-depth" content="`...)
	buf = strconv.AppendInt(buf, int64(depth), 10)
	buf = append(buf, `">`...)
	if t.sendURL != "" {
		buf = append(buf, "\n<meta name=\"torrap-send\" content=\""...)
		buf = append(buf, html.EscapeString(t.sendURL)...)
		buf = append(buf, `">`...)
	}
	buf = append(buf, assets.indexTail...)
	if mode != "off" {
		buf = bytes.Replace(buf, []byte(`name="torrap-transforms" content="off"`), []byte(`name="torrap-transforms" content="`+mode+`"`), 1)
	}
	serveAsset(w, r, "text/html; charset=utf-8", buf)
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

func setUIHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
}

func allowAPI(cop *http.CrossOriginProtection, w http.ResponseWriter, r *http.Request) bool {
	// CrossOriginProtection only checks unsafe methods, but captured requests must not be
	// readable from another origin either, so reads are checked as if they were writes.
	// Top-level navigations cannot hand the response to another site and stay allowed; frame
	// loads also navigate but would still make the server build the list or open a stream.
	check := r
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if dest := r.Header.Get("Sec-Fetch-Dest"); r.Header.Get("Sec-Fetch-Mode") == "navigate" && (dest == "" || dest == "document") {
			return true
		}
		check = r.Clone(r.Context())
		check.Method = http.MethodPost
	}
	if err := cop.Check(check); err != nil {
		apiJSON(w, r, http.StatusForbidden, map[string]string{"error": "cross-origin request blocked"})
		return false
	}
	return true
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
		item := list[i].withJSON()
		b, err := json.Marshal(&item)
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

func (t *Torrap) apiGet(w http.ResponseWriter, r *http.Request, id string) {
	req, ok := t.store.get(id)
	if !ok {
		apiJSON(w, r, http.StatusNotFound, map[string]string{"error": "request not found"})
		return
	}
	if r.Method == http.MethodHead {
		apiJSON(w, r, http.StatusOK, nil)
		return
	}
	apiJSON(w, r, http.StatusOK, req.withJSON())
}

func (t *Torrap) apiStream(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	if r.Method == http.MethodHead {
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		return
	}

	events, cancel, ok := t.hub.trySubscribe(t.maxStreams)
	if !ok {
		apiJSON(w, r, http.StatusTooManyRequests, map[string]string{"error": "too many open streams"})
		return
	}
	defer cancel()

	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")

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
				item := ev.req.withJSON()
				b, err := json.Marshal(&item)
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
