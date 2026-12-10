# torrap

**torrap** is "parrot" backwards: a tiny HTTP request-echo server written in Go.
Send it any request and it repeats it back as JSON, while a live web UI shows
everything it has captured. It is handy for debugging webhooks, HTTP clients,
proxies and load balancers.

- Any method, any path; the response is a pretty JSON description of the request.
- Live UI with filtering, headers/query/body/raw views, "copy as curl" and replay.
- Control the response: status code, delay, or raw body echo.
- Single static Go binary, embeddable as an `http.Handler`. Optional JSON transforms run with Bun.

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
docker run --rm -p 127.0.0.1:8080:8080 -v torrap-rules:/transforms torrap
```

The image includes Bun, runs as UID 65532 and exposes port 8080. The volume keeps transform definitions across container replacements. Tagged
releases are also published to `ghcr.io/bonfiretrunk/torrap`.

For transform editing through a published Docker port, add
`-e TORRAP_SHOW_MANAGEMENT_URL=true`. Torrap then prints a one-time management
URL for that process. Run that command only in a terminal or log destination that is restricted
to the people permitted to author transforms.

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
| `-show-management-url` | `TORRAP_SHOW_MANAGEMENT_URL` | `false` | Print the local transform-management URL. |
| `-version`      |                    |             | Print the version and exit |

The server shuts down gracefully on SIGINT/SIGTERM.

## JSON transforms

In the local UI, open **Transforms**, create a rule, and give it a method, path,
destination URL, and JavaScript function. For example, a rule for `POST /orders`
can turn `{"order":{"id":"A17"}}` into `{"event":"order.created","orderId":"A17"}`:

```js
function transform(body) {
  return { event: "order.created", orderId: body.order.id };
}
```

Preview with a captured request or paste a JSON value. Save the rule and use
**Send once** to test the destination, then activate the rule for incoming
requests. Torrap sends the resulting JSON in a new HTTP POST. It keeps the
original capture and responds to the sender independently of webhook delivery.
The first active rule matching the method and escaped URL path wins. Use
`*` for all methods and anchors such as `^/orders/[^/]+$` for a whole-path
regular expression. The query string does not participate in matching.

Torrap reserves `X-Torrap-Delivery` to track a webhook through up to four
Torrap instances. A returning or full chain stops automatic forwarding. The
request is still captured and echoed. A sender can supply this header to
suppress forwarding, so use the delivery results to verify what was sent.

The runtime is the `bun` executable on PATH (included in the Docker image).
Treat scripts as programs you trust with the permissions of the Torrap process.
Preview executes the script. Only Send once and automatic delivery ask Torrap to
POST its return value. A script's own network and filesystem calls run in preview
too. Bun is optional for capturing requests.

| Startup variable | Local default | Effect |
| --- | --- | --- |
| `TORRAP_TRANSFORMS_ENABLED` | `true` | Run matching rules and expose the transform UI/API. Set to `false` to disable both. |
| `TORRAP_TRANSFORMS_EDITABLE` | `true` | Allow creating, changing and deleting definitions. With `false`, users can inspect, preview, activate and deactivate saved rules. |
| `TORRAP_TRANSFORMS_DIR` | `./transforms` (Docker: `/transforms`) | Directory for this local workspace. |

The boolean settings accept only literal `true` or `false`. Management works
directly on localhost. Torrap does not print management URLs by default. For a
container port mapping, set `TORRAP_SHOW_MANAGEMENT_URL=true` and copy the
printed URL only from a restricted terminal. Treat it as a credential. Publish
the Docker port on host loopback for local use. For a shared deployment use the
hosted mode below. A reverse proxy forwarding external requests as localhost is
outside the local editor's trust boundary.

**Editing on disk.** A directory can be prepared in an editor or versioned with
Git. For example, save the function above in `orders.js` alongside this
`index.json`. Restart Torrap after external file edits. Use one running writer
per directory. Removing a rule preserves the JavaScript file on disk. A save
that changes both code and routing together can create a versioned sibling
file so the new rule takes effect in one index update.

```json
{
  "rules": [
    {
      "id": "order-created",
      "method": "POST",
      "path": "/orders",
      "regex": false,
      "script": "orders.js",
      "destination": "http://127.0.0.1:9000/events",
      "active": false
    }
  ]
}
```

Delivery uses only complete JSON captures with a JSON content type. The results
view records the capture ID and downstream status or skip/failure reason for
the last 100 automatic attempts. Busy workers skip new deliveries. Delivery
history is in memory and Torrap does not automatically retry. Inside Docker,
a destination on loopback refers to the Torrap container.

### Hosted endpoints with predefined transforms

Set `TORRAP_HOSTED_DIR` to an operator-owned directory. Hosted transforms
default to off. Set `TORRAP_TRANSFORMS_ENABLED=true` explicitly to make
presets available. Hosted users can inspect and select presets for their
own endpoint. Script authoring and destination changes are restricted to
the operator's files. Users can read preset source, so keep credentials out
of scripts. The hosted capture and view paths are fixed. `-ui-prefix` applies
to standalone mode. `-no-ui` disables hosted management.

Create a `presets/` directory containing the `index.json` and JavaScript above.
Use a destination reachable from the hosted server. In the parent directory,
create `hosted.json` with a distinct capture ID and private management secret
for each endpoint. Generate each secret independently (for example,
`openssl rand -hex 24`), substitute it below, and restrict the file to the
operator.

```json
{
  "endpoints": [
    {
      "id": "orders-dev",
      "management_key": "<insert-generated-key>",
      "preset_dir": "presets"
    }
  ]
}
```

```sh
TORRAP_HOSTED_DIR=./hosted TORRAP_TRANSFORMS_ENABLED=true torrap
```

Send webhooks to `/b/orders-dev/orders` and open the corresponding
`/v/<management_key>/` to inspect captures and choose presets. Supply the
capture URL to webhook senders. The view URL grants control of that endpoint.
Torrap does not print hosted view URLs, so distribute them through an
operator-controlled channel. Use HTTPS and configure proxy access logs to omit
private view paths. Torrap seeds each endpoint's rules from the preset directory
on first use. Selections persist independently across restarts. Update existing
endpoint definitions in their own directories and restart to apply changes.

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
