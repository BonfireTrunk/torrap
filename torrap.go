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
	"time"
)

// Default option values.
const (
	DefaultUIPrefix     = "/_torrap"
	DefaultMaxBodyBytes = 1 << 20
	DefaultHistory      = 500
)

// Limits configures per-instance resource and response caps on a [Torrap].
// Its zero value selects the package defaults ([DefaultMaxBodyBytes],
// [DefaultHistory], [MaxDelay], raw HTML allowed, unlimited streams, no
// drain-on-ACK).
type Limits struct {
	// MaxBodyBytes caps how much of a request body is captured and echoed.
	// <= 0 selects [DefaultMaxBodyBytes] (1 MiB).
	MaxBodyBytes int64
	// History is the size of the captured-request ring buffer. 0 selects
	// [DefaultHistory] (500); a negative value disables history.
	History int
	// MaxDelay caps the _delay / X-Torrap-Delay response knob. 0 selects
	// [MaxDelay] (30s); a negative value disables delays (caps them to 0).
	MaxDelay time.Duration
	// MaxStreams caps concurrent SSE (/api/stream) connections. <= 0 means
	// unlimited.
	MaxStreams int
	// DisableRawHTML forces _raw responses whose Content-Type could render
	// active document content (HTML, XHTML, SVG, XML, PDF, XSL, or unparsable
	// media types) to be served as text/plain; charset=utf-8 with
	// Content-Disposition: attachment.
	DisableRawHTML bool
	// DrainOnACK records whether browser clients should drain acknowledged
	// captures from server memory.
	DrainOnACK bool
}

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
	// DisableUI disables the web UI and the JSON/SSE API on [Torrap.ServeHTTP].
	DisableUI bool
	// SendURL, when non-empty, is injected into the UI's <meta name="torrap-send">
	// tag so sample curl commands, Copy as curl, and Replay target a separate
	// capture URL (for example "../../b/{id}/") instead of climbing UIPrefix.
	SendURL string
	// MaxBodyBytes caps how much of a request body is captured and echoed when
	// Limits.MaxBodyBytes is <= 0. Default 1 MiB. Bytes beyond the cap are
	// discarded and the request is flagged body_truncated.
	MaxBodyBytes int64
	// History is the size of the captured-request ring buffer when
	// Limits.History is 0. 0 selects the default (500); a negative value
	// disables history (live streaming still works).
	History int
	// Limits configures per-instance resource and response caps.
	Limits Limits
	// Logger receives one line per echoed request. nil means slog.Default().
	Logger *slog.Logger
}

// Torrap captures and echoes HTTP requests. Create one with [New].
type Torrap struct {
	prefix         string
	sendURL        string
	max            int64
	maxDelay       time.Duration
	maxStreams     int
	log            *slog.Logger
	ui             bool
	disableRawHTML bool
	drainOnACK     bool

	store *store
	hub   *hub
}

// New returns a ready-to-use Torrap. It panics if opts.UIPrefix is invalid
// (see [Options]).
func New(opts Options) *Torrap {
	prefix, err := normalizePrefix(opts.UIPrefix)
	if err != nil {
		panic("torrap: " + err.Error())
	}
	maxBody := opts.Limits.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = opts.MaxBodyBytes
	}
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	history := opts.Limits.History
	if history == 0 {
		history = opts.History
	}
	if history == 0 {
		history = DefaultHistory
	}
	maxDelay := opts.Limits.MaxDelay
	switch {
	case maxDelay == 0:
		maxDelay = MaxDelay
	case maxDelay < 0:
		maxDelay = 0
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	t := &Torrap{
		prefix:         prefix,
		sendURL:        opts.SendURL,
		max:            maxBody,
		maxDelay:       maxDelay,
		maxStreams:     max(0, opts.Limits.MaxStreams),
		log:            logger,
		ui:             !opts.DisableUI,
		disableRawHTML: opts.Limits.DisableRawHTML,
		drainOnACK:     opts.Limits.DrainOnACK,
		store:          newStore(history),
		hub:            newHub(),
	}
	if t.ui {
		loadUIAssets()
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
		// Route on the escaped path and reject any parent segment that crosses
		// above t.prefix so dot-segments and %2F cannot escape the mount or
		// cross route boundaries.
		esc := r.URL.EscapedPath()
		if esc == t.prefix {
			t.serveUI(w, r, "", strings.Count(t.prefix, "/"), path.Base(t.prefix))
			return
		}
		if strings.HasPrefix(esc, t.prefix+"/") {
			if rel, ok := cleanUIRelPath(strings.TrimPrefix(esc, t.prefix)); ok {
				if rel == "/" && !strings.HasSuffix(esc, "/") {
					rel = ""
				}
				t.serveUI(w, r, rel, strings.Count(t.prefix, "/"), path.Base(t.prefix))
				return
			}
		}
	}
	t.echo(w, r)
}

type captureHandler struct {
	t *Torrap
}

func (h captureHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.t.echo(w, r)
}

// CaptureHandler returns an [http.Handler] that captures and echoes every
// request, including paths under [Torrap.UIPrefix].
func (t *Torrap) CaptureHandler() http.Handler {
	return captureHandler{t: t}
}

// UIHandler returns an [http.Handler] that serves the web UI and JSON/SSE API
// rooted at "/". It is intended to be mounted under a prefix with
// [http.StripPrefix] and serves the UI even when [Options.DisableUI] disables
// it on [Torrap.ServeHTTP].
func (t *Torrap) UIHandler() http.Handler {
	loadUIAssets()
	return uiHandler{t: t}
}

// UIPrefix returns the normalised path prefix of the UI and API, such as
// "/_torrap", relative to where t is mounted. It is reported even when the
// UI is disabled.
func (t *Torrap) UIPrefix() string { return t.prefix }

// Limits returns the resolved resource and response limits active on t.
func (t *Torrap) Limits() Limits {
	return Limits{
		MaxBodyBytes:   t.max,
		History:        t.store.size,
		MaxDelay:       t.maxDelay,
		MaxStreams:     t.maxStreams,
		DisableRawHTML: t.disableRawHTML,
		DrainOnACK:     t.drainOnACK,
	}
}

// Requests returns a snapshot of captured requests, newest first. The result
// is a deep copy and may be modified freely.
func (t *Torrap) Requests() []Request {
	list := t.store.list()
	for i := range list {
		list[i] = list[i].clone()
	}
	return list
}

// Ack evicts captured requests with sequence numbers <= seq from memory and
// returns the number of evicted requests. Unlike [Torrap.Clear], Ack does not
// advance the event sequence or broadcast a clear event to SSE subscribers.
func (t *Torrap) Ack(seq uint64) int {
	return t.store.ack(seq)
}

func (t *Torrap) clearWithSeq() uint64 {
	return t.store.clear(t.hub)
}

// Clear discards all captured requests.
func (t *Torrap) Clear() {
	t.clearWithSeq()
}
