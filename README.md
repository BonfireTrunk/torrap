# torrap

**torrap** is "parrot" backwards: a tiny HTTP request-echo server written in Go.
Send it any request and it repeats it back as JSON, while a live web UI shows
everything it has captured. It is handy for debugging webhooks, HTTP clients,
proxies and load balancers.

- Any method, any path; the response is a pretty JSON description of the request.
- Live UI with filtering, headers/query/body/raw views, "copy as curl" and replay.
- Control the response: status code, delay, or raw body echo.
- Single static binary, standard library only, embeddable as an `http.Handler`.

## Install

```sh
go install github.com/BonfireTrunk/torrap/cmd/torrap@latest
```

Prebuilt binaries for Linux, macOS and Windows are attached to each
[GitHub release](../../releases).

```sh
torrap                  # listens on :8080, UI at http://localhost:8080/_torrap/
curl -X POST localhost:8080/hello -d '{"hi":1}' -H 'content-type: application/json'
```

### Docker

```sh
docker build -t torrap .
docker run --rm -p 8080:8080 torrap
```

The image is `FROM scratch`, runs as UID 65532 and exposes port 8080. Tagged
releases are also published to `ghcr.io/bonfiretrunk/torrap`.

## Flags

Every flag has an environment-variable fallback; flags win. An environment value
that does not parse (for example `TORRAP_NO_UI=yes`) stops startup with an error,
even when a flag sets the same option.

| Flag            | Env                | Default     | Description |
|-----------------|--------------------|-------------|-------------|
| `-addr`         | `TORRAP_ADDR`      | `:8080`     | Listen address |
| `-max-body`     | `TORRAP_MAX_BODY`  | `1MiB`      | Max captured body; accepts `B`, `KB`/`KiB`, `MB`/`MiB`, `GB`/`GiB` (all binary) |
| `-history`      | `TORRAP_HISTORY`   | `500`       | Requests kept in memory; negative disables history |
| `-ui-prefix`    | `TORRAP_UI_PREFIX` | `/_torrap`  | URL prefix of the UI and API |
| `-no-ui`        | `TORRAP_NO_UI`     | `false`     | Disable the UI and API |
| `-quiet`        | `TORRAP_QUIET`     | `false`     | Do not log requests. Log lines hold the path only, never the query string. |
| `-log-format`   | `TORRAP_LOG_FORMAT`| `text`      | `text` or `json` |
| `-version`      |                    |             | Print the version and exit |

The server shuts down gracefully on SIGINT/SIGTERM.

## Echo control knobs

Pass these as query parameters or request headers. If both are present, the
**query parameter wins**. Invalid values yield a `400` with a JSON `error`.

| Query     | Header            | Effect |
|-----------|-------------------|--------|
| `_status` | `X-Torrap-Status` | Response status, 100-599 except 101. `1xx` is sent as an informational response followed by `200` (HTTP/1.0 clients just get the `200`). |
| `_delay`  | `X-Torrap-Delay`  | Wait before responding; Go duration (`250ms`, `2s`), capped at 30s. |
| `_raw`    | `X-Torrap-Raw`    | `1`/`true`: reply with the captured request body verbatim and the original `Content-Type` instead of JSON. Raw responses carry `Content-Security-Policy: sandbox` and `nosniff`. |

Every echo response has an `X-Torrap-Id` header holding the captured request's
ID. Bodies larger than `-max-body` are truncated (flagged `body_truncated`) and
the rest is discarded; the request is never rejected for its size. A body whose
read fails part-way (client disconnect, 60s read timeout) keeps what arrived
and is flagged `body_incomplete`. Query strings, urlencoded forms, and
multipart bodies are parsed up to their first 1000 entries (raw URLs and bodies
stay intact); `_status`, `_delay` and `_raw` after the 1000th query entry are
ignored.
Forwarding headers (`X-Forwarded-For`, `X-Real-IP`) are only reported in
`forwarded_for`; `client_ip` always comes from the TCP connection.

### Echo response

```json
{
  "id": "decdb9cf5150",
  "time": "2026-12-07T15:18:08.411968752Z",
  "method": "POST",
  "url": "http://localhost:8080/hello?x=1",
  "scheme": "http", "host": "localhost:8080", "path": "/hello",
  "query": {"x": ["1"]}, "proto": "HTTP/1.1",
  "headers": {"Content-Type": ["application/json"]},
  "remote_addr": "127.0.0.1:45964", "client_ip": "127.0.0.1",
  "content_length": 8, "body_size": 8,
  "body": "{\"hi\":1}", "body_truncated": false, "body_incomplete": false,
  "json": {"hi": 1},
  "tls": null
}
```

`body_base64` replaces `body` for non-UTF-8 payloads, `form` holds parsed
urlencoded/multipart fields (files as name, size and content type only), and
`tls` describes the connection when served over HTTPS.

## UI and API

Everything under the UI prefix (default `/_torrap`) is **not** captured.

| Endpoint | Description |
|----------|-------------|
| `GET {prefix}/` | The web UI (`{prefix}` redirects here) |
| `GET {prefix}/assets/...` | UI assets (embedded) |
| `GET {prefix}/api/requests` | Captured requests as JSON, newest first. `X-Torrap-Seq` holds the sequence number of the latest event. |
| `DELETE {prefix}/api/requests` | Clear the history (`204`, with `X-Torrap-Seq`) |
| `GET {prefix}/api/requests/{id}` | One captured request |
| `GET {prefix}/api/stream` | Server-Sent Events: `event: request` per new capture, `event: clear` with data `{"seq":N}`, heartbeat comment every 15s. Each event's `id:` is its sequence number. A client that falls 64 events behind is disconnected so it can reconnect and reload the list. |

API calls from another origin get `403`: Go's `http.CrossOriginProtection`
checks every API method, reads included, except top-level page navigations
(not frame loads). Behind a
proxy that rewrites `Host`, serve the UI over HTTPS (or on localhost): browsers
then send `Sec-Fetch-Site`, and over plain HTTP the `Origin`/`Host` fallback
blocks Clear.

The UI uses only relative URLs, so it works under any mount point. Keyboard:
`j`/`k` navigate, `/` filter, `c` copy curl, `b` copy body, `r` replay, `1`-`5` tabs, `p` pause, `?` help.

## Embedding

```go
package main

import (
	"log"
	"net/http"

	"github.com/BonfireTrunk/torrap"
)

func main() {
	t := torrap.New(torrap.Options{History: 200})

	mux := http.NewServeMux()
	mux.Handle("/debug/", http.StripPrefix("/debug", t)) // UI at /debug/_torrap/
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("app")) })

	log.Fatal(http.ListenAndServe(":8080", mux))
	// t.Requests() returns a snapshot, newest first; t.Clear() empties it.
}
```

`Options`: `UIPrefix`, `DisableUI`, `MaxBodyBytes` (default 1 MiB), `History`
(0 = 500, negative = off) and `Logger` (`*slog.Logger`, default `slog.Default()`;
one line per echoed request). `UIPrefix` may have several segments
(`/debug/echo`) of letters, digits and ``-._~!$&'()*+,;=:@``; `New` panics on
anything else. `t.UIPrefix()` returns the normalised prefix. If you serve `torrap` behind a server with a
`WriteTimeout`, the SSE endpoint and echo responses set their own write
deadlines via `http.ResponseController`. An echo request is not bound by it while
its body is read (`ReadTimeout` bounds that) or during `_delay`; its response
gets 30s to be written. This also holds over HTTP/2, where a `WriteTimeout`
would otherwise reset the stream. Setting `DisableGeneralOptionsHandler: true` on
`http.Server` lets embedded servers capture `OPTIONS *` requests.

Memory: each history entry can hold up to about twice `MaxBodyBytes` (the body
as text, plus a copy when it is JSON) plus its headers, so the defaults allow
roughly 1 GiB in the worst case. Lower `-history` or `-max-body` on small hosts.

Security note: torrap stores request headers and bodies (including credentials)
in memory and shows them to anyone who can reach the UI. Do not expose it on an
untrusted network.

## License

[GNU AGPL v3.0 or later](LICENSE).
