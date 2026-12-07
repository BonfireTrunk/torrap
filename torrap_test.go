// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func newTest(t *testing.T, o Options) (*Torrap, *httptest.Server) {
	t.Helper()
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	tr := New(o)
	srv := httptest.NewServer(tr)
	t.Cleanup(srv.Close)
	return tr, srv
}

func do(t *testing.T, method, url string, body io.Reader, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func decode(t *testing.T, b []byte) Request {
	t.Helper()
	var r Request
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("decode %q: %v", b, err)
	}
	return r
}

func TestEcho(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		body   string
		hdr    map[string]string
		check  func(t *testing.T, r Request)
	}{
		{"get with query", "GET", "/a/b?x=1&x=2&y=z", "", map[string]string{"X-Foo": "bar"}, func(t *testing.T, r Request) {
			if r.Method != "GET" || r.Path != "/a/b" || r.Scheme != "http" || r.Proto != "HTTP/1.1" {
				t.Errorf("basic fields: %+v", r)
			}
			if got := r.Query["x"]; len(got) != 2 || got[1] != "2" || r.Query["y"][0] != "z" {
				t.Errorf("query: %v", r.Query)
			}
			if r.Headers["X-Foo"][0] != "bar" {
				t.Errorf("headers: %v", r.Headers)
			}
			if !strings.HasSuffix(r.URL, "/a/b?x=1&x=2&y=z") || r.ClientIP != "127.0.0.1" || r.TLS != nil {
				t.Errorf("url/ip/tls: %q %q %v", r.URL, r.ClientIP, r.TLS)
			}
		}},
		{"post text body", "POST", "/t", "hello wörld", map[string]string{"Content-Type": "text/plain"}, func(t *testing.T, r Request) {
			if r.Body != "hello wörld" || r.BodyBase64 != "" || r.JSON != nil || r.BodySize != len("hello wörld") {
				t.Errorf("body: %+v", r)
			}
		}},
		{"json body", "PUT", "/j", `{"a":[1,2],"b":null}`, map[string]string{"Content-Type": "application/json"}, func(t *testing.T, r Request) {
			if string(r.JSON) == "" || !strings.Contains(string(r.JSON), `"a"`) || r.Body == "" {
				t.Errorf("json: %q body: %q", r.JSON, r.Body)
			}
		}},
		{"invalid json", "POST", "/j", `{nope`, map[string]string{"Content-Type": "application/json"}, func(t *testing.T, r Request) {
			if r.JSON != nil || r.Body != "{nope" {
				t.Errorf("json: %q body: %q", r.JSON, r.Body)
			}
		}},
		{"binary body", "POST", "/b", "\xff\xfe\x00\x01", map[string]string{"Content-Type": "application/octet-stream"}, func(t *testing.T, r Request) {
			want := base64.StdEncoding.EncodeToString([]byte("\xff\xfe\x00\x01"))
			if r.Body != "" || r.BodyBase64 != want {
				t.Errorf("binary: body=%q b64=%q", r.Body, r.BodyBase64)
			}
		}},
		{"urlencoded form", "POST", "/f", "a=1&a=2&b=x+y", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, func(t *testing.T, r Request) {
			if r.Form == nil || len(r.Form.Fields["a"]) != 2 || r.Form.Fields["b"][0] != "x y" {
				t.Errorf("form: %+v", r.Form)
			}
		}},
		{"forwarded for", "GET", "/", "", map[string]string{"X-Forwarded-For": "203.0.113.9"}, func(t *testing.T, r Request) {
			if r.ForwardedFor != "203.0.113.9" || r.ClientIP != "127.0.0.1" {
				t.Errorf("fwd=%q ip=%q", r.ForwardedFor, r.ClientIP)
			}
		}},
		{"custom method", "PURGE", "/", "", nil, func(t *testing.T, r Request) {
			if r.Method != "PURGE" {
				t.Errorf("method %q", r.Method)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, srv := newTest(t, Options{})
			var body io.Reader
			if tt.body != "" {
				body = strings.NewReader(tt.body)
			}
			resp, b := do(t, tt.method, srv.URL+tt.path, body, tt.hdr)
			if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/json; charset=utf-8" {
				t.Fatalf("status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
			}
			r := decode(t, b)
			if resp.Header.Get("X-Torrap-Id") != r.ID || r.ID == "" {
				t.Errorf("id header %q vs %q", resp.Header.Get("X-Torrap-Id"), r.ID)
			}
			tt.check(t, r)
		})
	}
}

func TestMultipart(t *testing.T) {
	_, srv := newTest(t, Options{})
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("name", "torrap")
	fw, _ := mw.CreateFormFile("up", "a.txt")
	_, _ = fw.Write([]byte("12345"))
	_ = mw.Close()
	_, b := do(t, "POST", srv.URL+"/m", &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
	r := decode(t, b)
	if r.Form == nil || r.Form.Fields["name"][0] != "torrap" || len(r.Form.Files) != 1 || r.Form.Files[0].Size != 5 || r.Form.Files[0].Filename != "a.txt" {
		t.Errorf("form: %+v", r.Form)
	}
}

func TestTruncation(t *testing.T) {
	tr, srv := newTest(t, Options{MaxBodyBytes: 10})
	resp, b := do(t, "POST", srv.URL+"/big", strings.NewReader(strings.Repeat("x", 100)), nil)
	r := decode(t, b)
	if resp.StatusCode != 200 || !r.BodyTruncated || r.Body != "xxxxxxxxxx" || r.BodySize != 10 || r.ContentLength != 100 {
		t.Errorf("%+v", r)
	}
	if got := tr.Requests(); len(got) != 1 || !got[0].BodyTruncated {
		t.Errorf("stored: %+v", got)
	}
	// A cut in the middle of a multi-byte rune must still yield text.
	_, b = do(t, "POST", srv.URL+"/rune", strings.NewReader("123456789é"), nil)
	if r := decode(t, b); !r.BodyTruncated || r.Body != "123456789" || r.BodyBase64 != "" {
		t.Errorf("rune cut: %+v", r)
	}
}

func TestIncompleteBody(t *testing.T) {
	body := io.MultiReader(strings.NewReader(`{"a":1`), iotest.ErrReader(io.ErrUnexpectedEOF))
	r := httptest.NewRequest("POST", "/cut", body)
	r.Header.Set("Content-Type", "application/json")
	req, got := capture(r, 1<<20)
	if !req.BodyIncomplete || req.BodyTruncated || string(got) != `{"a":1` || req.Body != `{"a":1` || req.JSON != nil {
		t.Errorf("%+v", req)
	}
	req, _ = capture(httptest.NewRequest("POST", "/ok", strings.NewReader("x")), 1<<20)
	if req.BodyIncomplete {
		t.Errorf("complete body flagged incomplete: %+v", req)
	}
}

func TestLogOmitsQuery(t *testing.T) {
	var buf bytes.Buffer
	_, srv := newTest(t, Options{Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	do(t, "GET", srv.URL+"/hook?token=s3cret", nil, nil)
	srv.Close() // waits for the handler, whose deferred log line may run after the client has the body
	if out := buf.String(); strings.Contains(out, "s3cret") || !strings.Contains(out, "path=/hook") {
		t.Errorf("log line: %s", out)
	}
}

func TestLogTarget(t *testing.T) {
	tests := []struct{ uri, want string }{
		{"/hook?token=s3cret", "/hook"}, {"*", "*"}, {"http://example.com/a?b=1", "http://example.com/a"}, {"/a%20b", "/a%20b"},
	}
	for _, tt := range tests {
		r := httptest.NewRequest("OPTIONS", "/", nil)
		r.RequestURI = tt.uri
		if got := logTarget(r); got != tt.want {
			t.Errorf("logTarget(%q)=%q want %q", tt.uri, got, tt.want)
		}
	}
	r := httptest.NewRequest("GET", "/x?q=1", nil)
	r.RequestURI = ""
	if got := logTarget(r); got != "/x" {
		t.Errorf("no RequestURI: got %q want /x", got)
	}
}

func TestControls(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		hdr        map[string]string
		wantStatus int
		minDelay   time.Duration
		wantErr    bool
	}{
		{"status query", "/?_status=418", nil, 418, 0, false},
		{"status header", "/", map[string]string{"X-Torrap-Status": "503"}, 503, 0, false},
		{"query wins over header", "/?_status=201", map[string]string{"X-Torrap-Status": "503"}, 201, 0, false},
		{"status 204 no body", "/?_status=204", nil, 204, 0, false},
		{"status 100 then 200", "/?_status=100", nil, 200, 0, false},
		{"status too low", "/?_status=99", nil, 400, 0, true},
		{"status too high", "/?_status=600", nil, 400, 0, true},
		{"status 101 rejected", "/?_status=101", nil, 400, 0, true},
		{"status junk", "/?_status=abc", nil, 400, 0, true},
		{"delay", "/?_delay=60ms", nil, 200, 60 * time.Millisecond, false},
		{"delay header", "/", map[string]string{"X-Torrap-Delay": "60ms"}, 200, 60 * time.Millisecond, false},
		{"delay invalid", "/?_delay=soon", nil, 400, 0, true},
		{"delay negative", "/?_delay=-1s", nil, 400, 0, true},
		{"raw invalid", "/?_raw=maybe", nil, 400, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, srv := newTest(t, Options{})
			start := time.Now()
			resp, b := do(t, "GET", srv.URL+tt.path, nil, tt.hdr)
			if el := time.Since(start); el < tt.minDelay {
				t.Errorf("elapsed %v < %v", el, tt.minDelay)
			}
			if resp.StatusCode != tt.wantStatus {
				t.Errorf("status %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if tt.wantErr && !strings.Contains(string(b), `"error"`) {
				t.Errorf("want error body, got %s", b)
			}
			if tt.wantStatus == 204 && len(b) != 0 {
				t.Errorf("204 with body %q", b)
			}
		})
	}
}

func TestDelayCancelled(t *testing.T) {
	tr, srv := newTest(t, Options{})
	c := &http.Client{Timeout: 80 * time.Millisecond}
	if _, err := c.Get(srv.URL + "/?_delay=10s"); err == nil {
		t.Fatal("expected client timeout")
	}
	if n := len(tr.Requests()); n != 1 {
		t.Errorf("request should still be captured, got %d", n)
	}
}

func TestRaw(t *testing.T) {
	_, srv := newTest(t, Options{})
	for _, hdr := range []bool{false, true} {
		path, h := "/r?_raw=1", map[string]string{"Content-Type": "text/x-custom"}
		if hdr {
			path, h = "/r", map[string]string{"Content-Type": "text/x-custom", "X-Torrap-Raw": "1"}
		}
		resp, b := do(t, "POST", srv.URL+path, strings.NewReader("raw\x00bytes"), h)
		if string(b) != "raw\x00bytes" || resp.Header.Get("Content-Type") != "text/x-custom" {
			t.Errorf("raw: %q ct=%q", b, resp.Header.Get("Content-Type"))
		}
		if resp.Header.Get("Content-Security-Policy") != "sandbox" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("raw response must be sandboxed: %v", resp.Header)
		}
	}
}

func TestHead(t *testing.T) {
	tr, srv := newTest(t, Options{})
	resp, b := do(t, "HEAD", srv.URL+"/h", nil, nil)
	if resp.StatusCode != 200 || len(b) != 0 || resp.ContentLength <= 0 || resp.Header.Get("X-Torrap-Id") == "" {
		t.Errorf("status=%d body=%q cl=%d", resp.StatusCode, b, resp.ContentLength)
	}
	if got := tr.Requests(); len(got) != 1 || got[0].Method != "HEAD" {
		t.Errorf("captured: %+v", got)
	}
}

func TestUINotCaptured(t *testing.T) {
	tr, srv := newTest(t, Options{})
	paths := []string{"/_torrap/", "/_torrap/assets/app.js", "/_torrap/assets/app.css", "/_torrap/api/requests", "/_torrap/api/requests/nope"}
	for _, p := range paths {
		resp, _ := do(t, "GET", srv.URL+p, nil, nil)
		if resp.StatusCode == 0 {
			t.Fatal(p)
		}
	}
	if n := len(tr.Requests()); n != 0 {
		t.Fatalf("UI/API requests were captured: %d", n)
	}
	do(t, "GET", srv.URL+"/_torrapper", nil, nil) // lookalike prefix is a normal path
	if n := len(tr.Requests()); n != 1 {
		t.Fatalf("lookalike path should be captured, got %d", n)
	}
}

func TestDisableUI(t *testing.T) {
	tr, srv := newTest(t, Options{DisableUI: true})
	resp, b := do(t, "GET", srv.URL+"/_torrap/", nil, nil)
	if resp.StatusCode != 200 || decode(t, b).Path != "/_torrap/" || len(tr.Requests()) != 1 {
		t.Errorf("with UI disabled /_torrap/ should be echoed: %d %s", resp.StatusCode, b)
	}
}

func TestHistoryRing(t *testing.T) {
	tests := []struct {
		name    string
		history int
		sent    int
		want    int
	}{
		{"default size", 0, 3, 3},
		{"evicts oldest", 3, 7, 3},
		{"exact", 3, 3, 3},
		{"disabled", -1, 4, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr, srv := newTest(t, Options{History: tt.history})
			for i := range tt.sent {
				do(t, "GET", fmt.Sprintf("%s/n%d", srv.URL, i), nil, nil)
			}
			got := tr.Requests()
			if len(got) != tt.want {
				t.Fatalf("len=%d want %d", len(got), tt.want)
			}
			for i, r := range got { // newest first
				if want := fmt.Sprintf("/n%d", tt.sent-1-i); r.Path != want {
					t.Errorf("got[%d]=%s want %s", i, r.Path, want)
				}
			}
			if tt.want > 0 {
				resp, _ := do(t, "GET", srv.URL+"/_torrap/api/requests/"+got[0].ID, nil, nil)
				if resp.StatusCode != 200 {
					t.Errorf("get by id: %d", resp.StatusCode)
				}
			}
		})
	}
	t.Run("evicted id is gone", func(t *testing.T) {
		tr, srv := newTest(t, Options{History: 2})
		do(t, "GET", srv.URL+"/first", nil, nil)
		first := tr.Requests()[0].ID
		do(t, "GET", srv.URL+"/second", nil, nil)
		do(t, "GET", srv.URL+"/third", nil, nil)
		if resp, _ := do(t, "GET", srv.URL+"/_torrap/api/requests/"+first, nil, nil); resp.StatusCode != 404 {
			t.Errorf("status %d", resp.StatusCode)
		}
	})
}

func TestMountUnderStripPrefix(t *testing.T) {
	tr := New(Options{Logger: slog.New(slog.DiscardHandler)})
	mux := http.NewServeMux()
	mux.Handle("/debug/", http.StripPrefix("/debug", tr))
	mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "other") })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// bare prefix redirects (relative) to the trailing-slash UI
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.Get(srv.URL + "/debug/_torrap")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 301 || resp.Header.Get("Location") != "_torrap/" {
		t.Fatalf("redirect: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if got, _ := resp.Location(); got.String() != srv.URL+"/debug/_torrap/" {
		t.Fatalf("resolved location %q", got)
	}

	resp, b := do(t, "GET", srv.URL+"/debug/_torrap/", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), "torrap") || !strings.Contains(string(b), `href="assets/app.css"`) {
		t.Fatalf("index: %d", resp.StatusCode)
	}
	for _, a := range []string{"app.js", "app.css"} {
		resp, b := do(t, "GET", srv.URL+"/debug/_torrap/assets/"+a, nil, nil)
		if resp.StatusCode != 200 || len(b) == 0 {
			t.Errorf("asset %s: %d", a, resp.StatusCode)
		}
	}
	do(t, "POST", srv.URL+"/debug/echo?q=1", strings.NewReader("hi"), nil)
	_, b = do(t, "GET", srv.URL+"/debug/_torrap/api/requests", nil, nil)
	var list []Request
	if err := json.Unmarshal(b, &list); err != nil || len(list) != 1 || list[0].Path != "/echo" || list[0].Body != "hi" {
		t.Fatalf("list: %v %s", err, b)
	}
}

func TestPrefixNormalisation(t *testing.T) {
	for in, want := range map[string]string{"": "/_torrap", "/": "/_torrap", "x": "/x", "/x/": "/x", " /a/b// ": "/a/b", "/a//b/./c": "/a/b/c"} {
		if got, err := normalizePrefix(in); got != want || err != nil {
			t.Errorf("normalizePrefix(%q)=%q,%v want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"/{x}", "/a b", "/a%2Fb", "/..", "/a?b", "/a#b"} {
		if got, err := normalizePrefix(in); err == nil {
			t.Errorf("normalizePrefix(%q)=%q, want error", in, got)
		}
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("New with an invalid prefix should panic")
			}
		}()
		New(Options{UIPrefix: "/{id}"})
	}()
	_, srv := newTest(t, Options{UIPrefix: "/ui"})
	if resp, _ := do(t, "GET", srv.URL+"/ui/", nil, nil); resp.StatusCode != 200 {
		t.Errorf("custom prefix index: %d", resp.StatusCode)
	}
}

func TestClear(t *testing.T) {
	tr, srv := newTest(t, Options{})
	do(t, "GET", srv.URL+"/a", nil, nil)
	do(t, "GET", srv.URL+"/b", nil, nil)
	resp, _ := do(t, "DELETE", srv.URL+"/_torrap/api/requests", nil, nil)
	if resp.StatusCode != 204 || len(tr.Requests()) != 0 {
		t.Fatalf("status=%d left=%d", resp.StatusCode, len(tr.Requests()))
	}
	do(t, "GET", srv.URL+"/c", nil, nil)
	tr.Clear()
	if len(tr.Requests()) != 0 {
		t.Error("Clear() left requests")
	}
	// ring still works after clear
	do(t, "GET", srv.URL+"/d", nil, nil)
	if got := tr.Requests(); len(got) != 1 || got[0].Path != "/d" {
		t.Errorf("after clear: %+v", got)
	}
}

// readEvent reads one SSE event (skipping comments) from sc.
func readEvent(t *testing.T, sc *bufio.Scanner) (name, data string) {
	t.Helper()
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = line[7:]
		case strings.HasPrefix(line, "data: "):
			data = line[6:]
		case line == "" && name != "":
			return name, data
		}
	}
	t.Fatalf("stream ended: %v", sc.Err())
	return
}

func TestStream(t *testing.T) {
	tr, srv := newTest(t, Options{})
	resp, err := http.Get(srv.URL + "/_torrap/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}
	// The ": connected" preamble is flushed after subscription, so once we see
	// it the subscriber is registered.
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "retry:") {
		t.Fatalf("preamble: %q", sc.Text())
	}
	sc.Scan() // ": connected"

	type ev struct{ name, data string }
	got := make(chan ev, 2)
	go func() {
		for range 2 {
			n, d := readEvent(t, sc)
			got <- ev{n, d}
		}
	}()
	do(t, "POST", srv.URL+"/live?a=b", strings.NewReader("streamed"), nil)
	select {
	case e := <-got:
		var r Request
		if e.name != "request" || json.Unmarshal([]byte(e.data), &r) != nil || r.Path != "/live" || r.Body != "streamed" {
			t.Fatalf("event: %+v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for request event")
	}
	tr.Clear()
	select {
	case e := <-got:
		if e.name != "clear" {
			t.Fatalf("event: %+v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for clear event")
	}
}

func TestStreamDisconnectUnsubscribes(t *testing.T) {
	tr, srv := newTest(t, Options{})
	resp, err := http.Get(srv.URL + "/_torrap/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	count := func() int { tr.hub.mu.Lock(); defer tr.hub.mu.Unlock(); return len(tr.hub.subs) }
	if count() != 1 {
		t.Fatalf("subs=%d", count())
	}
	resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for count() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if count() != 0 {
		t.Error("subscriber leaked after disconnect")
	}
}

func TestHubDropsWhenFull(t *testing.T) {
	h := newHub()
	ch, cancel := h.subscribe()
	defer cancel()
	done := make(chan struct{})
	go func() {
		for range subBuffer * 3 { // nobody reads: must never block
			h.publish(event{name: "request", req: &Request{}})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publish blocked on slow subscriber")
	}
	if len(ch) != subBuffer {
		t.Errorf("buffered=%d want %d", len(ch), subBuffer)
	}
	for range subBuffer {
		<-ch
	}
	if _, ok := <-ch; ok {
		t.Error("overflowing subscriber should have been closed")
	}
	if len(h.subs) != 0 {
		t.Error("overflowing subscriber should have been removed")
	}
}

func TestConcurrent(t *testing.T) {
	tr, srv := newTest(t, Options{History: 50})
	done := make(chan struct{})
	for i := range 8 {
		go func() {
			for j := range 25 {
				do(t, "GET", fmt.Sprintf("%s/c%d/%d", srv.URL, i, j), nil, nil)
			}
			done <- struct{}{}
		}()
	}
	for range 8 {
		tr.Requests()
		<-done
	}
	if n := len(tr.Requests()); n != 50 {
		t.Errorf("len=%d", n)
	}
}

func TestStreamSurvivesReadTimeout(t *testing.T) {
	tr := New(Options{Logger: slog.New(slog.DiscardHandler)})
	srv := httptest.NewUnstartedServer(tr)
	srv.Config.ReadTimeout = 100 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/_torrap/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Scan()
	sc.Scan()
	time.Sleep(400 * time.Millisecond) // well past ReadTimeout
	do(t, "GET", srv.URL+"/late", nil, nil)
	got := make(chan string, 1)
	go func() { n, _ := readEvent(t, sc); got <- n }()
	select {
	case n := <-got:
		if n != "request" {
			t.Fatalf("event %q", n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream died after ReadTimeout")
	}
}

func TestInformationalHTTP10(t *testing.T) {
	_, srv := newTest(t, Options{})
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprint(c, "GET /?_status=103 HTTP/1.0\r\nHost: x\r\n\r\n")
	b, _ := io.ReadAll(c)
	if !bytes.HasPrefix(b, []byte("HTTP/1.0 200 ")) {
		t.Errorf("HTTP/1.0 client got %q", b[:min(len(b), 40)])
	}
}

func TestMultipartPartLimit(t *testing.T) {
	_, srv := newTest(t, Options{})
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for i := range maxFormParts + 50 {
		fw, _ := mw.CreateFormFile("f", fmt.Sprint(i))
		_, _ = fw.Write([]byte("x"))
	}
	_ = mw.Close()
	_, b := do(t, "POST", srv.URL+"/m", &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
	if r := decode(t, b); r.Form == nil || len(r.Form.Files) != maxFormParts {
		t.Errorf("files: %d", len(r.Form.Files))
	}
}

func TestRequestsIsDeepCopy(t *testing.T) {
	tr, srv := newTest(t, Options{})
	do(t, "GET", srv.URL+"/a?q=1", nil, map[string]string{"X-A": "1"})
	got := tr.Requests()
	got[0].Headers["X-A"][0] = "changed"
	got[0].Query["q"] = nil
	if r := tr.Requests()[0]; r.Headers["X-A"][0] != "1" || r.Query["q"][0] != "1" {
		t.Errorf("stored request was mutated: %+v", r)
	}
}

func TestForwardedForAllValues(t *testing.T) {
	_, srv := newTest(t, Options{})
	req, _ := http.NewRequest("GET", srv.URL+"/", nil)
	req.Header.Add("X-Forwarded-For", "203.0.113.1")
	req.Header.Add("X-Forwarded-For", "203.0.113.2")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if r := decode(t, b); r.ForwardedFor != "203.0.113.1, 203.0.113.2" {
		t.Errorf("forwarded_for %q", r.ForwardedFor)
	}
}

func TestMultiSegmentPrefix(t *testing.T) {
	tr, srv := newTest(t, Options{UIPrefix: "debug/echo/"})
	if tr.UIPrefix() != "/debug/echo" {
		t.Fatalf("UIPrefix %q", tr.UIPrefix())
	}
	resp, b := do(t, "GET", srv.URL+"/debug/echo/", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(b), `<meta name="torrap-depth" content="2">`) {
		t.Fatalf("index: %d", resp.StatusCode)
	}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.Get(srv.URL + "/debug/echo?x=1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc, _ := resp.Location(); resp.StatusCode != 301 || loc.String() != srv.URL+"/debug/echo/?x=1" {
		t.Errorf("redirect %d %v", resp.StatusCode, loc)
	}
}
