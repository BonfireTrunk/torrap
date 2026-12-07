// SPDX-License-Identifier: AGPL-3.0-or-later

// Package torrap is a tiny HTTP request-echo server ("parrot" backwards).
//
// Every request that is not addressed to the built-in web UI or API is
// captured, kept in an in-memory ring buffer, streamed live to the UI and
// echoed back to the caller as JSON. A [Torrap] is an [http.Handler] and can
// be embedded in any server, including under a sub-path via [http.StripPrefix].
package torrap

import (
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"
)

// Default option values.
const (
	DefaultUIPrefix     = "/_torrap"
	DefaultMaxBodyBytes = 1 << 20
	DefaultHistory      = 500
)

// Options configures a [Torrap]. The zero value is ready to use.
//
// Security: Torrap has no authentication, rate limiting or credential
// redaction of its own, as it is a local or embedded debugging tool. Callers
// exposing it on a shared network must wrap the [http.Handler] in auth, TLS and
// rate-limiting middleware.
type Options struct {
	// UIPrefix is the path under which the UI and API are served.
	// Default "/_torrap". It may have several segments ("/debug/echo") made
	// of letters, digits and -._~!$&'()*+,;=:@ only; [New] panics otherwise.
	// Use DisableUI to turn the UI and API off.
	UIPrefix string
	// DisableUI disables the web UI and the JSON/SSE API entirely.
	DisableUI bool
	// MaxBodyBytes caps how much of a request body is captured and echoed.
	// Default 1 MiB. Bytes beyond the cap are discarded and the request is
	// flagged body_truncated.
	MaxBodyBytes int64
	// History is the size of the captured-request ring buffer. 0 selects the
	// default (500); a negative value disables history (live streaming still
	// works).
	History int
	// Logger receives one line per echoed request. nil means slog.Default().
	Logger *slog.Logger
}

// Torrap captures and echoes HTTP requests. Create one with [New].
type Torrap struct {
	prefix string
	ui     bool
	max    int64
	log    *slog.Logger

	store *store
	hub   *hub

	uiHandler http.Handler
}

// New returns a ready-to-use Torrap. It panics if opts.UIPrefix is invalid
// (see [Options]).
func New(opts Options) *Torrap {
	prefix, err := normalizePrefix(opts.UIPrefix)
	if err != nil {
		panic("torrap: " + err.Error())
	}
	t := &Torrap{
		prefix: prefix,
		ui:     !opts.DisableUI,
		max:    opts.MaxBodyBytes,
		log:    opts.Logger,
		hub:    newHub(),
	}
	if t.max <= 0 {
		t.max = DefaultMaxBodyBytes
	}
	if t.log == nil {
		t.log = slog.Default()
	}
	n := opts.History
	if n == 0 {
		n = DefaultHistory
	}
	t.store = newStore(n)
	if t.ui {
		t.uiHandler = t.newUIMux()
	}
	return t
}

// normalizePrefix cleans p into "/seg[/seg...]" and rejects characters that
// would be misread as http.ServeMux pattern syntax or need escaping.
func normalizePrefix(p string) (string, error) {
	p = strings.TrimSpace(p)
	if strings.Trim(p, "/") == "" {
		return DefaultUIPrefix, nil
	}
	p = path.Clean("/" + p)
	if p == "/" {
		return "", fmt.Errorf("invalid UI prefix %q", p)
	}
	for _, c := range p {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/-._~!$&'()*+,;=:@", c)) {
			return "", fmt.Errorf("invalid character %q in UI prefix %q", c, p)
		}
	}
	return p, nil
}

// ServeHTTP implements [http.Handler].
func (t *Torrap) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if t.ui {
		// Require both raw and cleaned paths to stay under t.prefix so
		// dot-segment paths cannot trigger ServeMux redirects out of the
		// mount point or reach the UI API from outside the prefix.
		if p := r.URL.Path; p == t.prefix || strings.HasPrefix(p, t.prefix+"/") {
			if clean := path.Clean(p); clean == t.prefix || strings.HasPrefix(clean, t.prefix+"/") {
				// Canonicalize redundant slashes or dot segments in-place so
				// ServeMux does not emit an absolute 307 that drops an outer
				// http.StripPrefix mount.
				if p != clean && !(clean == t.prefix && p == t.prefix+"/") {
					r2 := r.Clone(r.Context())
					canon := clean
					if strings.HasSuffix(p, "/") && canon != "/" {
						canon += "/"
					}
					r2.URL.Path = canon
					r2.URL.RawPath = ""
					r = r2
				}
				t.uiHandler.ServeHTTP(w, r)
				return
			}
		}
	}
	t.echo(w, r)
}

// UIPrefix returns the normalised path prefix of the UI and API, such as
// "/_torrap", relative to where t is mounted. It is reported even when the
// UI is disabled.
func (t *Torrap) UIPrefix() string { return t.prefix }

// Requests returns a snapshot of captured requests, newest first. The result
// is a deep copy and may be modified freely.
func (t *Torrap) Requests() []Request {
	list := t.store.list()
	for i := range list {
		list[i] = list[i].clone()
	}
	return list
}

func (t *Torrap) clearWithSeq() uint64 {
	return t.store.clear(t.hub)
}

// Clear discards all captured requests.
func (t *Torrap) Clear() {
	t.clearWithSeq()
}
