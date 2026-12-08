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
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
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

// startEcho starts a torrap test server over HTTP/1.1 or, with h2, over HTTP/2 with TLS.
func startEcho(t *testing.T, h2 bool, writeTimeout time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(New(Options{Logger: slog.New(slog.DiscardHandler)}))
	srv.Config.WriteTimeout = writeTimeout
	if h2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv
}

func TestEchoDeadlines(t *testing.T) {
	for _, p := range []struct {
		name  string
		h2    bool
		major int
	}{{"HTTP/1.1", false, 1}, {"HTTP/2", true, 2}} {
		t.Run(p.name+" slow body and delay outlast server WriteTimeout", func(t *testing.T) {
			srv := startEcho(t, p.h2, 300*time.Millisecond)
			pr, pw := io.Pipe()
			go func() {
				time.Sleep(400 * time.Millisecond) // body arrives after the server WriteTimeout has passed
				_, _ = pw.Write([]byte("late"))
				_ = pw.Close()
			}()
			req, err := http.NewRequest("POST", srv.URL+"/slow?_delay=100ms", pr)
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = 4
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("response lost: %v", err)
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || resp.ProtoMajor != p.major || decode(t, b).Body != "late" {
				t.Errorf("proto=%s status=%d err=%v body=%s", resp.Proto, resp.StatusCode, err, b)
			}
		})
		// Over HTTP/2 a write budget armed before the delay would reset the stream mid-delay.
		t.Run(p.name+" delay longer than the response budget", func(t *testing.T) {
			orig := echoWriteTimeout
			echoWriteTimeout = 200 * time.Millisecond // the delay below is longer than the write budget
			t.Cleanup(func() { echoWriteTimeout = orig })
			srv := startEcho(t, p.h2, 0)
			resp, err := srv.Client().Get(srv.URL + "/d?_delay=300ms")
			if err != nil {
				t.Fatalf("response lost: %v", err)
			}
			defer resp.Body.Close()
			if _, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK {
				t.Errorf("proto=%s status=%d err=%v", resp.Proto, resp.StatusCode, err)
			}
		})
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

func TestUISecurityHeadersAndAssets(t *testing.T) {
	_, srv := newTest(t, Options{})
	const wantCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"
	wantHeaders := map[string]string{
		"X-Frame-Options":              "DENY",
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Permissions-Policy":           "camera=(), microphone=(), geolocation=()",
		"X-Content-Type-Options":       "nosniff",
	}

	for _, p := range []string{"/_torrap/", "/_torrap/assets/app.js", "/_torrap/assets/app.css"} {
		resp, b := do(t, "GET", srv.URL+p, nil, nil)
		if resp.StatusCode != http.StatusOK || len(b) == 0 {
			t.Fatalf("GET %s: status=%d len=%d", p, resp.StatusCode, len(b))
		}
		for k, want := range wantHeaders {
			if got := resp.Header.Get(k); got != want {
				t.Errorf("GET %s: header %s=%q want %q", p, k, got, want)
			}
		}
		if p == "/_torrap/" {
			if got := resp.Header.Get("Content-Security-Policy"); got != wantCSP {
				t.Errorf("GET %s: CSP=%q want %q", p, got, wantCSP)
			}
		}
	}

	resp, b := do(t, "HEAD", srv.URL+"/_torrap/assets/app.js", nil, nil)
	if resp.StatusCode != http.StatusOK || len(b) != 0 || resp.ContentLength <= 0 {
		t.Errorf("HEAD app.js: status=%d bodyLen=%d cl=%d", resp.StatusCode, len(b), resp.ContentLength)
	}

	seed, _ := do(t, "GET", srv.URL+"/seed-head", nil, nil)
	resp, b = do(t, "HEAD", srv.URL+"/_torrap/api/requests/"+seed.Header.Get("X-Torrap-Id"), nil, nil)
	if resp.StatusCode != http.StatusOK || len(b) != 0 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("HEAD api request: status=%d bodyLen=%d headers=%v", resp.StatusCode, len(b), resp.Header)
	}

	for _, p := range []string{"/_torrap/assets/", "/_torrap/assets/index.html"} {
		resp, _ := do(t, "GET", srv.URL+p, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: status=%d want 404", p, resp.StatusCode)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("GET %s: X-Content-Type-Options=%q want nosniff", p, got)
		}
	}
}

func TestAPICrossOriginProtection(t *testing.T) {
	_, srv := newTest(t, Options{})
	do(t, "GET", srv.URL+"/seed", nil, nil)

	blocked := []struct {
		name   string
		method string
		path   string
		hdr    map[string]string
	}{
		{"delete cross-site", "DELETE", "/_torrap/api/requests", map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{"delete evil origin", "DELETE", "/_torrap/api/requests", map[string]string{"Origin": "http://evil.example"}},
		{"list cross-site cors", "GET", "/_torrap/api/requests", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors"}},
		{"stream cross-site cors", "GET", "/_torrap/api/stream", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors"}},
		{"list cross-site iframe", "GET", "/_torrap/api/requests", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}},
		{"stream cross-site iframe", "GET", "/_torrap/api/stream", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}},
	}
	for _, tt := range blocked {
		t.Run(tt.name, func(t *testing.T) {
			resp, b := do(t, tt.method, srv.URL+tt.path, nil, tt.hdr)
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s: status=%d want 403 body=%s", tt.method, tt.path, resp.StatusCode, b)
			}
		})
	}

	resp, _ := do(t, "GET", srv.URL+"/_torrap/api/requests", nil, map[string]string{
		"Sec-Fetch-Site": "none",
		"Sec-Fetch-Mode": "navigate",
	})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET navigate: status=%d want 200", resp.StatusCode)
	}
	resp, _ = do(t, "GET", srv.URL+"/_torrap/api/requests", nil, map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Sec-Fetch-Mode": "navigate",
		"Sec-Fetch-Dest": "document",
	})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET cross-site top-level navigate: status=%d want 200", resp.StatusCode)
	}

	resp, _ = do(t, "DELETE", srv.URL+"/_torrap/api/requests", nil, map[string]string{
		"Sec-Fetch-Site": "same-origin",
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("DELETE same-origin: status=%d want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("DELETE same-origin: Cache-Control=%q want no-store", got)
	}

	resp, _ = do(t, "DELETE", srv.URL+"/_torrap/api/requests", nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("DELETE headerless CLI: status=%d want 204", resp.StatusCode)
	}

	// Behind a proxy that rewrites Host, the browser's Origin names the public host; a
	// same-origin Sec-Fetch-Site must still be accepted.
	proxied := map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "cors", "Origin": "https://public.example"}
	for _, m := range []string{"GET", "DELETE"} {
		if resp, b := do(t, m, srv.URL+"/_torrap/api/requests", nil, proxied); resp.StatusCode >= 400 {
			t.Errorf("%s behind Host-rewriting proxy: status=%d body=%s", m, resp.StatusCode, b)
		}
	}
}

func TestDotSegmentPathsEchoed(t *testing.T) {
	t.Run("direct tcp", func(t *testing.T) {
		tr, srv := newTest(t, Options{})
		for _, target := range []string{"/_torrap/../hello", "/x/../_torrap/api/requests"} {
			c, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target, srv.Listener.Addr())
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				c.Close()
				t.Fatalf("read response for %s: %v", target, err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			c.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: status=%d body=%q", target, resp.StatusCode, b)
			}
			r := decode(t, b)
			if r.Path != target {
				t.Errorf("%s: echoed path=%q", target, r.Path)
			}
		}
		if got := tr.Requests(); len(got) != 2 {
			t.Fatalf("captured=%d want 2", len(got))
		}
	})

	t.Run("strip prefix", func(t *testing.T) {
		tr := New(Options{Logger: slog.New(slog.DiscardHandler)})
		h := http.StripPrefix("/debug", tr)
		for _, tc := range []struct {
			raw  string
			want string
		}{
			{"/debug/_torrap/../hello", "/_torrap/../hello"},
			{"/debug/x/../_torrap/api/requests", "/x/../_torrap/api/requests"},
		} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("GET", tc.raw, nil)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status=%d body=%q", tc.raw, rec.Code, rec.Body.String())
			}
			r := decode(t, rec.Body.Bytes())
			if r.Path != tc.want {
				t.Errorf("%s: echoed path=%q want %q", tc.raw, r.Path, tc.want)
			}
		}
		if got := tr.Requests(); len(got) != 2 {
			t.Fatalf("captured=%d want 2", len(got))
		}
	})
}

func TestFormAndQueryFieldLimit(t *testing.T) {
	_, srv := newTest(t, Options{})
	var pairs []string
	for i := range maxFormParts + 200 {
		pairs = append(pairs, fmt.Sprintf("k%d=v", i))
	}
	payload := strings.Join(pairs, "&")

	resp, b := do(t, "POST", srv.URL+"/form", strings.NewReader(payload), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /form: status=%d", resp.StatusCode)
	}
	r := decode(t, b)
	if r.Form == nil || len(r.Form.Fields) != maxFormParts {
		t.Errorf("form fields=%d want %d", len(r.Form.Fields), maxFormParts)
	}
	if r.Body != payload {
		t.Errorf("raw body len=%d want %d", len(r.Body), len(payload))
	}

	resp, b = do(t, "GET", srv.URL+"/query?"+payload, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /query: status=%d", resp.StatusCode)
	}
	r = decode(t, b)
	if len(r.Query) != maxFormParts {
		t.Errorf("query fields=%d want %d", len(r.Query), maxFormParts)
	}
}

func TestStreamHTTP2IdleAndHead(t *testing.T) {
	origTimeout, origHeartbeat := sseWriteTimeout, heartbeat
	sseWriteTimeout = 80 * time.Millisecond
	heartbeat = 120 * time.Millisecond
	t.Cleanup(func() {
		sseWriteTimeout = origTimeout
		heartbeat = origHeartbeat
	})

	tr := New(Options{Logger: slog.New(slog.DiscardHandler)})
	srv := httptest.NewUnstartedServer(tr)
	srv.EnableHTTP2 = true
	srv.Config.WriteTimeout = 80 * time.Millisecond
	srv.StartTLS()
	t.Cleanup(srv.Close)

	client := srv.Client()

	headResp, err := client.Head(srv.URL + "/_torrap/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	headBody, _ := io.ReadAll(headResp.Body)
	headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Fatalf("HEAD stream: status=%d bodyLen=%d", headResp.StatusCode, len(headBody))
	}
	tr.hub.mu.Lock()
	subs := len(tr.hub.subs)
	tr.hub.mu.Unlock()
	if subs != 0 {
		t.Fatalf("HEAD stream leaked %d subscriber(s)", subs)
	}

	resp, err := client.Get(srv.URL + "/_torrap/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		t.Fatalf("GET stream: status=%d proto=%s", resp.StatusCode, resp.Proto)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "retry:") {
		t.Fatalf("preamble: %q", sc.Text())
	}
	sc.Scan() // ": connected"

	// Wait past both WriteTimeout and sseWriteTimeout and across at least one heartbeat.
	time.Sleep(250 * time.Millisecond)

	echoResp, err := client.Get(srv.URL + "/after-idle")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, echoResp.Body)
	echoResp.Body.Close()

	type ev struct{ name, data string }
	got := make(chan ev, 1)
	go func() {
		n, d := readEvent(t, sc)
		got <- ev{n, d}
	}()
	select {
	case e := <-got:
		var r Request
		if e.name != "request" || json.Unmarshal([]byte(e.data), &r) != nil || r.Path != "/after-idle" {
			t.Fatalf("unexpected event: %+v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP/2 stream died while idle")
	}
}

func TestConcurrentCaptureAndClearOrder(t *testing.T) {
	tr, srv := newTest(t, Options{History: 100})
	resp, err := http.Get(srv.URL + "/_torrap/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "retry:") {
		t.Fatalf("preamble: %q", sc.Text())
	}
	sc.Scan() // ": connected"

	const (
		captureWorkers = 4
		perWorker      = 5
		clearCalls     = 4
		totalEvents    = captureWorkers*perWorker + clearCalls
	)

	type sseFrame struct {
		seq  uint64
		name string
		data string
	}
	framesCh := make(chan []sseFrame, 1)
	errCh := make(chan error, 1)
	go func() {
		frames := make([]sseFrame, 0, totalEvents)
		var idStr, name, data string
		for len(frames) < totalEvents && sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "id: "):
				idStr = line[4:]
			case strings.HasPrefix(line, "event: "):
				name = line[7:]
			case strings.HasPrefix(line, "data: "):
				data = line[6:]
			case line == "" && name != "":
				seq, err := strconv.ParseUint(idStr, 10, 64)
				if err != nil {
					errCh <- fmt.Errorf("invalid sse id %q: %w", idStr, err)
					return
				}
				frames = append(frames, sseFrame{seq: seq, name: name, data: data})
				idStr, name, data = "", "", ""
			}
		}
		if len(frames) != totalEvents {
			errCh <- fmt.Errorf("got %d frames want %d (scan err: %v)", len(frames), totalEvents, sc.Err())
			return
		}
		framesCh <- frames
	}()

	var wg sync.WaitGroup
	for w := range captureWorkers {
		wg.Go(func() {
			for i := range perWorker {
				do(t, "GET", fmt.Sprintf("%s/w%d/%d", srv.URL, w, i), nil, nil)
			}
		})
	}
	wg.Go(func() {
		for range clearCalls {
			time.Sleep(2 * time.Millisecond)
			tr.Clear()
		}
	})
	wg.Wait()

	var frames []sseFrame
	select {
	case err := <-errCh:
		t.Fatal(err)
	case frames = <-framesCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for concurrent SSE events")
	}

	var wantIDs []string
	var lastSeq uint64
	for _, f := range frames {
		if f.seq <= lastSeq {
			t.Fatalf("SSE seq not strictly increasing: %d after %d", f.seq, lastSeq)
		}
		lastSeq = f.seq
		switch f.name {
		case "clear":
			wantIDs = nil
		case "request":
			var r Request
			if err := json.Unmarshal([]byte(f.data), &r); err != nil {
				t.Fatalf("unmarshal request frame: %v", err)
			}
			wantIDs = append([]string{r.ID}, wantIDs...)
		default:
			t.Fatalf("unexpected event name %q", f.name)
		}
	}

	listResp, b := do(t, "GET", srv.URL+"/_torrap/api/requests", nil, nil)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list status=%d", listResp.StatusCode)
	}
	gotSeq, err := strconv.ParseUint(listResp.Header.Get("X-Torrap-Seq"), 10, 64)
	if err != nil || gotSeq != lastSeq {
		t.Fatalf("X-Torrap-Seq=%q (%v) want %d", listResp.Header.Get("X-Torrap-Seq"), err, lastSeq)
	}
	var list []Request
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(list) != len(wantIDs) {
		t.Fatalf("list len=%d want %d", len(list), len(wantIDs))
	}
	for i := range list {
		if list[i].ID != wantIDs[i] {
			t.Fatalf("list[%d].ID=%s want %s", i, list[i].ID, wantIDs[i])
		}
	}
}

func TestDeeplyNestedJSONNoIndentBlowup(t *testing.T) {
	_, srv := newTest(t, Options{})
	deep := strings.Repeat("[", 200) + "1" + strings.Repeat("]", 200)
	resp, b := do(t, "POST", srv.URL+"/deep", strings.NewReader(deep), map[string]string{
		"Content-Type": "application/json",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if len(b) >= 10<<10 {
		t.Fatalf("response too large (%d bytes); deeply nested JSON should not be indented", len(b))
	}
	r := decode(t, b)
	if string(r.JSON) != deep {
		t.Errorf("json mismatch: got len %d want len %d", len(r.JSON), len(deep))
	}
}

func TestMountedRedundantSlashAndColonPrefix(t *testing.T) {
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	t.Run("redundant slash under StripPrefix", func(t *testing.T) {
		tr := New(Options{Logger: slog.New(slog.DiscardHandler)})
		srv := httptest.NewServer(http.StripPrefix("/debug", tr))
		t.Cleanup(srv.Close)

		resp, err := noRedirect.Get(srv.URL + "/debug/_torrap//assets/app.css")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(b) == 0 {
			t.Fatalf("status=%d loc=%q len=%d", resp.StatusCode, resp.Header.Get("Location"), len(b))
		}
	})

	t.Run("colon prefix relative redirect", func(t *testing.T) {
		tr := New(Options{UIPrefix: "/v1:ui", Logger: slog.New(slog.DiscardHandler)})
		srv := httptest.NewServer(http.StripPrefix("/debug", tr))
		t.Cleanup(srv.Close)

		resp, err := noRedirect.Get(srv.URL + "/debug/v1:ui")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "./v1:ui/" {
			t.Fatalf("redirect: status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
		}
		if loc, err := resp.Location(); err != nil || loc.String() != srv.URL+"/debug/v1:ui/" {
			t.Fatalf("resolved location=%v err=%v", loc, err)
		}
	})
}

func TestStatus205DrainErrBinaryTailAndOriginGet(t *testing.T) {
	t.Run("status 205 has empty body", func(t *testing.T) {
		_, srv := newTest(t, Options{})
		resp, b := do(t, "GET", srv.URL+"/?_status=205", nil, nil)
		if resp.StatusCode != http.StatusResetContent || len(b) != 0 || resp.Header.Get("Content-Length") != "0" {
			t.Errorf("205: status=%d bodyLen=%d cl=%q", resp.StatusCode, len(b), resp.Header.Get("Content-Length"))
		}
	})

	t.Run("drain error flags incomplete", func(t *testing.T) {
		body := io.MultiReader(strings.NewReader("0123456789EXTRA"), iotest.ErrReader(io.ErrUnexpectedEOF))
		req, _ := capture(httptest.NewRequest("POST", "/drain", body), 10)
		if !req.BodyTruncated || !req.BodyIncomplete || req.Body != "0123456789" {
			t.Errorf("drain err: truncated=%v incomplete=%v body=%q", req.BodyTruncated, req.BodyIncomplete, req.Body)
		}
	})

	t.Run("truncated binary tail uses base64", func(t *testing.T) {
		_, srv := newTest(t, Options{MaxBodyBytes: 10})
		_, b := do(t, "POST", srv.URL+"/bin", strings.NewReader("123456789\xffX"), nil)
		r := decode(t, b)
		wantB64 := base64.StdEncoding.EncodeToString([]byte("123456789\xff"))
		if !r.BodyTruncated || r.Body != "" || r.BodyBase64 != wantB64 {
			t.Errorf("binary tail: truncated=%v body=%q b64=%q want %q", r.BodyTruncated, r.Body, r.BodyBase64, wantB64)
		}
	})

	t.Run("GET api rejects foreign Origin without Sec-Fetch-Site", func(t *testing.T) {
		_, srv := newTest(t, Options{})
		resp, b := do(t, "GET", srv.URL+"/_torrap/api/requests", nil, map[string]string{
			"Origin": "http://evil.example",
		})
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET foreign Origin: status=%d want 403 body=%s", resp.StatusCode, b)
		}
	})
}

func TestSplitCaptureAndUIHandlers(t *testing.T) {
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	tr := New(Options{
		DisableUI: true,
		SendURL:   "../../b/abc/",
		Logger:    slog.New(slog.DiscardHandler),
	})
	mux := http.NewServeMux()
	mux.Handle("/b/abc/", http.StripPrefix("/b/abc", tr.CaptureHandler()))
	mux.Handle("/v/secret", http.StripPrefix("/v/secret", tr.UIHandler()))
	mux.Handle("/v/secret/", http.StripPrefix("/v/secret", tr.UIHandler()))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// Paths matching UIPrefix on the capture handler must be captured, never served as UI.
	resp, b := do(t, "GET", srv.URL+"/b/abc/_torrap/api/requests", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("capture status=%d body=%s", resp.StatusCode, b)
	}
	r := decode(t, b)
	if r.Path != "/_torrap/api/requests" {
		t.Fatalf("captured path=%q want /_torrap/api/requests", r.Path)
	}

	// Bare view URL redirects relatively and preserves query parameters.
	resp, err := noRedirect.Get(srv.URL + "/v/secret?x=1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "secret/?x=1" {
		t.Fatalf("redirect: status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if loc, err := resp.Location(); err != nil || loc.String() != srv.URL+"/v/secret/?x=1" {
		t.Fatalf("resolved location=%v err=%v", loc, err)
	}

	// View index injects torrap-send and serves the captured request via its API.
	resp, b = do(t, "GET", srv.URL+"/v/secret/", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `<meta name="torrap-send" content="../../b/abc/">`) {
		t.Fatalf("view index: status=%d missing torrap-send meta", resp.StatusCode)
	}
	resp, b = do(t, "GET", srv.URL+"/v/secret/api/requests", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("api list: status=%d", resp.StatusCode)
	}
	var list []Request
	if err := json.Unmarshal(b, &list); err != nil || len(list) != 1 || list[0].ID != r.ID {
		t.Fatalf("list: err=%v items=%+v", err, list)
	}

	// Dot-segments climbing above the UI mount (including synthetic-segment re-entry)
	// and encoded slashes crossing route boundaries must 404.
	uiH := http.StripPrefix("/v/secret", tr.UIHandler())
	for _, raw := range []string{
		"/v/secret/../api/requests",
		"/v/secret/assets/../../api/requests",
		"/v/secret/../mount/api/requests",
		"/v/secret/api%2Frequests",
	} {
		rec := httptest.NewRecorder()
		uiH.ServeHTTP(rec, httptest.NewRequest("GET", raw, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: status=%d want 404", raw, rec.Code)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("GET %s: X-Content-Type-Options=%q want nosniff", raw, got)
		}
	}

	// Encoded slashes under ServeHTTP UI prefix must also 404 instead of matching /api/requests.
	trCombined := New(Options{Logger: slog.New(slog.DiscardHandler)})
	rec := httptest.NewRecorder()
	trCombined.ServeHTTP(rec, httptest.NewRequest("GET", "/_torrap/api%2Frequests", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("ServeHTTP GET /_torrap/api%%2Frequests: status=%d want 404", rec.Code)
	}

	// Trailing-slash StripPrefix mount serves index, assets, and API without redirect loops.
	t.Run("trailing-slash StripPrefix mount", func(t *testing.T) {
		hSlash := http.StripPrefix("/ui/", tr.UIHandler())
		for _, target := range []string{"/ui/", "/ui/assets/app.js", "/ui/api/requests"} {
			rec := httptest.NewRecorder()
			hSlash.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
			if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Errorf("GET %s: status=%d loc=%q len=%d", target, rec.Code, rec.Header().Get("Location"), rec.Body.Len())
			}
		}
	})

	// Percent-encoded characters in a bare mount segment stay escaped in Location.
	t.Run("percent-encoded bare mount redirect", func(t *testing.T) {
		hEsc := http.StripPrefix("/view#tag", tr.UIHandler())
		rec := httptest.NewRecorder()
		hEsc.ServeHTTP(rec, httptest.NewRequest("GET", "/view%23tag?q=1", nil))
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "view%23tag/?q=1" {
			t.Fatalf("encoded redirect: status=%d loc=%q", rec.Code, rec.Header().Get("Location"))
		}
	})

	// Torrap remains comparable and value copies share store/hub state safely.
	t.Run("Torrap comparability and shared state", func(t *testing.T) {
		trCopy := New(Options{Logger: slog.New(slog.DiscardHandler)})
		cp := *trCopy
		if cp != *trCopy {
			t.Fatal("value copy of Torrap should equal original")
		}
		cp.CaptureHandler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/copied", nil))
		if got := trCopy.Requests(); len(got) != 1 || got[0].Path != "/copied" {
			t.Fatalf("shared store mismatch: %+v", got)
		}
		if n := cp.store.ack(1); n != 1 {
			t.Fatalf("ack on copy=%d want 1", n)
		}
		if got := trCopy.Requests(); len(got) != 0 {
			t.Fatalf("expected empty after ack on copy: %+v", got)
		}
	})

	// Dot-segment paths cleaning to the UI root redirect back to the mount root
	// for raw RFC 3986 clients rather than duplicating the prefix segment.
	t.Run("dot-segment root redirects", func(t *testing.T) {
		trRoot := New(Options{Logger: slog.New(slog.DiscardHandler)})
		cases := []struct {
			name    string
			handler http.Handler
			target  string
			wantLoc string
			wantURL string
		}{
			{"combined dot", trRoot, "/_torrap/.?x=1", "./?x=1", "http://example.test/_torrap/?x=1"},
			{"combined parent", trRoot, "/_torrap/a/..", "../", "http://example.test/_torrap/"},
			{"combined strip-prefix dot", http.StripPrefix("/debug", trRoot), "/debug/_torrap/.", "./", "http://example.test/debug/_torrap/"},
			{"ui handler dot", http.StripPrefix("/v/secret", trRoot.UIHandler()), "/v/secret/.", "./", "http://example.test/v/secret/"},
			{"ui handler parent", http.StripPrefix("/v/secret", trRoot.UIHandler()), "/v/secret/a/..", "../", "http://example.test/v/secret/"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				tc.handler.ServeHTTP(rec, httptest.NewRequest("GET", tc.target, nil))
				loc := rec.Header().Get("Location")
				if rec.Code != http.StatusMovedPermanently || loc != tc.wantLoc {
					t.Fatalf("GET %s: status=%d loc=%q want 301 %q", tc.target, rec.Code, loc, tc.wantLoc)
				}
				baseURL, err := url.Parse("http://example.test" + tc.target)
				if err != nil {
					t.Fatal(err)
				}
				ref, err := url.Parse(loc)
				if err != nil {
					t.Fatal(err)
				}
				if got := baseURL.ResolveReference(ref).String(); got != tc.wantURL {
					t.Errorf("resolved %q against %q = %q want %q", loc, baseURL, got, tc.wantURL)
				}
			})
		}
	})

	// Disallowed methods return 405 with Allow and UI security headers.
	for _, tc := range []struct {
		path  string
		allow string
	}{
		{"/v/secret/api/requests", "DELETE, GET, HEAD"},
		{"/v/secret/assets/app.js", "GET, HEAD"},
	} {
		resp, _ := do(t, "POST", srv.URL+tc.path, nil, nil)
		if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != tc.allow {
			t.Errorf("POST %s: status=%d allow=%q want 405 %q", tc.path, resp.StatusCode, resp.Header.Get("Allow"), tc.allow)
		}
		if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("POST %s: X-Frame-Options=%q want DENY", tc.path, got)
		}
	}

	// Colon segment redirect and SendURL HTML escaping.
	t.Run("colon mount redirect and escaped SendURL", func(t *testing.T) {
		tr2 := New(Options{
			SendURL: `../../b/a"b<tag>/`,
			Logger:  slog.New(slog.DiscardHandler),
		})
		h2 := http.StripPrefix("/v/k:1", tr2.UIHandler())
		rec := httptest.NewRecorder()
		h2.ServeHTTP(rec, httptest.NewRequest("GET", "/v/k:1?z=2", nil))
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "./k:1/?z=2" {
			t.Fatalf("colon redirect: status=%d loc=%q", rec.Code, rec.Header().Get("Location"))
		}

		rec = httptest.NewRecorder()
		h2.ServeHTTP(rec, httptest.NewRequest("GET", "/v/k:1/", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<meta name="torrap-send" content="../../b/a&#34;b&lt;tag&gt;/">`) {
			t.Fatalf("escaped SendURL missing in body: status=%d", rec.Code)
		}
	})
}

func TestStoreLazyGrowthAndAck(t *testing.T) {
	tr, srv := newTest(t, Options{History: 10})
	if tr.store.buf != nil || tr.store.byID != nil {
		t.Fatalf("fresh store allocated eagerly: buf=%v byID=%v", tr.store.buf != nil, tr.store.byID != nil)
	}
	if n := tr.store.ack(5); n != 0 {
		t.Fatalf("ack on empty store=%d want 0", n)
	}

	// Subscribe to SSE to verify Ack never broadcasts a clear event.
	streamResp, err := http.Get(srv.URL + "/_torrap/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer streamResp.Body.Close()
	sc := bufio.NewScanner(streamResp.Body)
	sc.Buffer(nil, 1<<20)
	sc.Scan() // retry
	sc.Scan() // : connected

	// Add 3 items (initial lazy capacity 4), ack first 2, add 3 more so ring wraps inside cap 4 then grows to 8.
	send := func(name string) Request {
		_, b := do(t, "GET", srv.URL+"/"+name, nil, nil)
		return decode(t, b)
	}
	r1 := send("r1") // seq 1
	r2 := send("r2") // seq 2
	r3 := send("r3") // seq 3
	if len(tr.store.buf) != 4 {
		t.Fatalf("cap after 3 adds=%d want 4", len(tr.store.buf))
	}
	if n := tr.store.ack(0); n != 0 {
		t.Fatalf("ack(0)=%d want 0", n)
	}
	if n := tr.store.ack(2); n != 2 {
		t.Fatalf("ack(2)=%d want 2", n)
	}
	if n := tr.store.ack(2); n != 0 {
		t.Fatalf("duplicate ack(2)=%d want 0", n)
	}
	if _, ok := tr.store.get(r1.ID); ok {
		t.Error("acked r1 still in store")
	}
	if _, ok := tr.store.get(r2.ID); ok {
		t.Error("acked r2 still in store")
	}

	// r3 (seq 3) remains; add 5 more to force wrap in cap 4, grow to cap 8, and reach 6 live items.
	r4 := send("r4") // seq 4
	r5 := send("r5") // seq 5
	r6 := send("r6") // seq 6 (triggers growth from 4 to 8 while head > 0)
	r7 := send("r7") // seq 7
	r8 := send("r8") // seq 8

	wantPaths := []string{"/r8", "/r7", "/r6", "/r5", "/r4", "/r3"}
	got := tr.Requests()
	if len(got) != len(wantPaths) {
		t.Fatalf("len=%d want %d", len(got), len(wantPaths))
	}
	for i, w := range wantPaths {
		if got[i].Path != w {
			t.Errorf("got[%d]=%q want %q", i, got[i].Path, w)
		}
	}
	if got[0].ID != r8.ID || got[5].ID != r3.ID || got[3].ID != r5.ID || got[4].ID != r4.ID || got[2].ID != r6.ID || got[1].ID != r7.ID {
		t.Errorf("unexpected ID order: %+v", got)
	}

	// Fill past max capacity (10) to test steady-state ring eviction, then partial and full Ack.
	for i := 9; i <= 15; i++ {
		send(fmt.Sprintf("r%d", i))
	}
	if len(tr.store.buf) != 10 {
		t.Fatalf("cap=%d want 10", len(tr.store.buf))
	}
	got = tr.Requests()
	if len(got) != 10 || got[0].Path != "/r15" || got[9].Path != "/r6" {
		t.Fatalf("full ring: len=%d newest=%q oldest=%q", len(got), got[0].Path, got[len(got)-1].Path)
	}
	if n := tr.store.ack(12); n != 7 { // evicts r6..r12
		t.Fatalf("ack(12)=%d want 7", n)
	}
	got = tr.Requests()
	if len(got) != 3 || got[0].Path != "/r15" || got[2].Path != "/r13" {
		t.Fatalf("after partial ack: %+v", got)
	}

	// Full ack empties store and releases backing slice/map without advancing X-Torrap-Seq.
	if n := tr.store.ack(15); n != 3 {
		t.Fatalf("ack(15)=%d want 3", n)
	}
	if tr.store.buf != nil || tr.store.byID != nil {
		t.Errorf("fully acked store retained memory: buf=%v byID=%v", tr.store.buf != nil, tr.store.byID != nil)
	}
	listResp, b := do(t, "GET", srv.URL+"/_torrap/api/requests", nil, nil)
	if listResp.Header.Get("X-Torrap-Seq") != "15" || strings.TrimSpace(string(b)) != "[]" {
		t.Fatalf("after full ack: seq=%q body=%q", listResp.Header.Get("X-Torrap-Seq"), b)
	}

	// Verify the SSE stream only saw 15 "request" events and zero "clear" events.
	for i := 1; i <= 15; i++ {
		name, _ := readEvent(t, sc)
		if name != "request" {
			t.Fatalf("event %d=%q want request", i, name)
		}
	}

	// Capturing again after a full ack works cleanly.
	r16 := send("r16")
	if got := tr.Requests(); len(got) != 1 || got[0].ID != r16.ID {
		t.Fatalf("after re-capture: %+v", got)
	}
}

func TestSingleCopyJSON(t *testing.T) {
	tr, srv := newTest(t, Options{MaxBodyBytes: 64})

	streamResp, err := http.Get(srv.URL + "/_torrap/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer streamResp.Body.Close()
	sc := bufio.NewScanner(streamResp.Body)
	sc.Buffer(nil, 1<<20)
	sc.Scan() // retry
	sc.Scan() // : connected

	// Valid UTF-8 JSON body.
	payload := `{"ok":true,"n":42}`
	resp, b := do(t, "POST", srv.URL+"/json", strings.NewReader(payload), map[string]string{
		"Content-Type": "application/json",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	echoed := decode(t, b)
	if string(echoed.JSON) == "" || !strings.Contains(string(echoed.JSON), `"ok"`) {
		t.Fatalf("echoed JSON missing: %s", b)
	}

	// Stored entry holds only Body + isJSON, with nil JSON at rest.
	tr.store.mu.RLock()
	stored := tr.store.byID[echoed.ID]
	storedJSON := stored.JSON
	storedIsJSON := stored.isJSON
	tr.store.mu.RUnlock()
	if storedJSON != nil || !storedIsJSON {
		t.Fatalf("stored entry: JSON=%q isJSON=%v want nil, true", storedJSON, storedIsJSON)
	}

	// SSE event materializes JSON.
	evName, evData := readEvent(t, sc)
	if evName != "request" {
		t.Fatalf("sse event=%q", evName)
	}
	if streamed := decode(t, []byte(evData)); string(streamed.JSON) != payload {
		t.Errorf("streamed JSON=%q want %q", streamed.JSON, payload)
	}

	// API list and single-request GET both materialize JSON.
	_, listBody := do(t, "GET", srv.URL+"/_torrap/api/requests", nil, nil)
	var list []Request
	if err := json.Unmarshal(listBody, &list); err != nil || len(list) != 1 || string(list[0].JSON) != payload {
		t.Fatalf("api list JSON: err=%v list=%+v", err, list)
	}
	_, getBody := do(t, "GET", srv.URL+"/_torrap/api/requests/"+echoed.ID, nil, nil)
	if got := decode(t, getBody); string(got.JSON) != payload {
		t.Errorf("api get JSON=%q want %q", got.JSON, payload)
	}
	headResp, headBody := do(t, "HEAD", srv.URL+"/_torrap/api/requests/"+echoed.ID, nil, nil)
	if headResp.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Errorf("HEAD api get: status=%d bodyLen=%d", headResp.StatusCode, len(headBody))
	}

	// Go caller Requests() returns a deep copy that can be mutated safely.
	reqs := tr.Requests()
	if string(reqs[0].JSON) != payload {
		t.Fatalf("Requests() JSON=%q want %q", reqs[0].JSON, payload)
	}
	reqs[0].JSON[0] = 'X'
	if again := tr.Requests(); string(again[0].JSON) != payload {
		t.Fatalf("mutating Requests() JSON leaked into store: %q", again[0].JSON)
	}

	// JSON string literal with raw non-UTF-8 byte (accepted by json.Valid, stored in BodyBase64).
	rawNonUTF8 := "{\"x\":\"\xff\"}"
	_, b = do(t, "POST", srv.URL+"/nonutf8", strings.NewReader(rawNonUTF8), map[string]string{
		"Content-Type": "application/json",
	})
	nonUTF8Echo := decode(t, b)
	if nonUTF8Echo.Body != "" || nonUTF8Echo.BodyBase64 == "" || len(nonUTF8Echo.JSON) == 0 {
		t.Fatalf("non-utf8 json echo: body=%q b64=%q json=%q", nonUTF8Echo.Body, nonUTF8Echo.BodyBase64, nonUTF8Echo.JSON)
	}
	_, getBody = do(t, "GET", srv.URL+"/_torrap/api/requests/"+nonUTF8Echo.ID, nil, nil)
	if got := decode(t, getBody); len(got.JSON) == 0 {
		t.Errorf("non-utf8 json api get missing JSON: %s", getBody)
	}

	// Truncated JSON is not marked JSON.
	_, b = do(t, "POST", srv.URL+"/trunc", strings.NewReader(`{"s":"`+strings.Repeat("a", 80)+`"}`), map[string]string{
		"Content-Type": "application/json",
	})
	if trunc := decode(t, b); !trunc.BodyTruncated || trunc.JSON != nil {
		t.Errorf("truncated json: truncated=%v json=%q", trunc.BodyTruncated, trunc.JSON)
	}
}

func TestLimits(t *testing.T) {
	t.Run("Limits precedence and round-trip", func(t *testing.T) {
		cases := []struct {
			name string
			opts Options
			want Limits
		}{
			{
				name: "defaults",
				opts: Options{},
				want: Limits{
					MaxBodyBytes: DefaultMaxBodyBytes,
					History:      DefaultHistory,
					MaxDelay:     MaxDelay,
				},
			},
			{
				name: "Limits override shorthand fields",
				opts: Options{
					MaxBodyBytes: 128,
					History:      10,
					Limits: Limits{
						MaxBodyBytes:   256,
						History:        20,
						MaxDelay:       5 * time.Second,
						MaxStreams:     4,
						DisableRawHTML: true,
					},
				},
				want: Limits{
					MaxBodyBytes:   256,
					History:        20,
					MaxDelay:       5 * time.Second,
					MaxStreams:     4,
					DisableRawHTML: true,
				},
			},
			{
				name: "disabled history and delay normalize to -1",
				opts: Options{
					Limits: Limits{
						History:  -5,
						MaxDelay: -5 * time.Second,
					},
				},
				want: Limits{
					MaxBodyBytes: DefaultMaxBodyBytes,
					History:      -1,
					MaxDelay:     -1,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tc.opts.Logger = slog.New(slog.DiscardHandler)
				tr1 := New(tc.opts)
				if got := tr1.Limits(); got != tc.want {
					t.Fatalf("Limits()=%+v want %+v", got, tc.want)
				}
				tr2 := New(Options{Limits: tr1.Limits(), Logger: slog.New(slog.DiscardHandler)})
				if got := tr2.Limits(); got != tc.want {
					t.Fatalf("round-trip Limits()=%+v want %+v", got, tc.want)
				}
			})
		}
	})

	t.Run("MaxDelay cap and disable", func(t *testing.T) {
		_, srv := newTest(t, Options{Limits: Limits{MaxDelay: 40 * time.Millisecond}})
		start := time.Now()
		resp, _ := do(t, "GET", srv.URL+"/?_delay=500ms", nil, nil)
		el := time.Since(start)
		if resp.StatusCode != http.StatusOK || el < 35*time.Millisecond || el >= 300*time.Millisecond {
			t.Fatalf("clamped delay: status=%d elapsed=%v", resp.StatusCode, el)
		}

		trDisabled := New(Options{Limits: Limits{MaxDelay: -1}, Logger: slog.New(slog.DiscardHandler)})
		// Round-tripping Limits() through New must keep delays disabled.
		_, srvDisabled := newTest(t, Options{Limits: trDisabled.Limits()})
		start = time.Now()
		resp, _ = do(t, "GET", srvDisabled.URL+"/?_delay=500ms", nil, nil)
		el = time.Since(start)
		if resp.StatusCode != http.StatusOK || el >= 200*time.Millisecond {
			t.Fatalf("disabled delay: status=%d elapsed=%v", resp.StatusCode, el)
		}
	})

	t.Run("MaxStreams caps concurrent SSE streams", func(t *testing.T) {
		tr, srv := newTest(t, Options{Limits: Limits{MaxStreams: 2}})
		openStream := func() *http.Response {
			resp, err := http.Get(srv.URL + "/_torrap/api/stream")
			if err != nil {
				t.Fatal(err)
			}
			return resp
		}
		s1 := openStream()
		defer s1.Body.Close()
		s2 := openStream()
		defer s2.Body.Close()
		if s1.StatusCode != http.StatusOK || s2.StatusCode != http.StatusOK {
			t.Fatalf("first two streams: %d %d", s1.StatusCode, s2.StatusCode)
		}

		s3 := openStream()
		s3Body, _ := io.ReadAll(s3.Body)
		s3.Body.Close()
		if s3.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(s3Body), "too many open streams") {
			t.Fatalf("3rd stream: status=%d body=%s", s3.StatusCode, s3Body)
		}

		s1.Body.Close()
		deadline := time.Now().Add(3 * time.Second)
		for {
			tr.hub.mu.Lock()
			n := len(tr.hub.subs)
			tr.hub.mu.Unlock()
			if n < 2 || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		s4 := openStream()
		defer s4.Body.Close()
		if s4.StatusCode != http.StatusOK {
			t.Fatalf("stream after disconnect: status=%d", s4.StatusCode)
		}
	})

	t.Run("MaxStreams counts slow dropped subscribers until exit", func(t *testing.T) {
		h := newHub()
		ch, cancel, ok := h.trySubscribe(1)
		if !ok {
			t.Fatal("initial trySubscribe failed")
		}
		for range subBuffer + 1 {
			h.publish(event{name: "request", req: &Request{}})
		}
		// publish removed ch from subs, but handler has not exited (cancel not called).
		if _, _, ok := h.trySubscribe(1); ok {
			t.Fatal("admitted replacement stream while dropped subscriber had not exited")
		}
		cancel()
		cancel() // idempotent
		_, cancel2, ok := h.trySubscribe(1)
		if !ok {
			t.Fatal("failed to admit stream after dropped subscriber exited")
		}
		cancel2()
		_ = ch
	})

	t.Run("DisableRawHTML fail-closed rewriting", func(t *testing.T) {
		_, srv := newTest(t, Options{Limits: Limits{DisableRawHTML: true}})
		rewritten := []string{
			"text/html",
			"TEXT/HTML; charset=utf-8",
			"application/xhtml+xml",
			"image/svg+xml",
			"text/xml",
			"application/xml",
			"application/atom+xml",
			"application/pdf",
			"text/pdf",
			"text/xsl",
			"multipart/x-mixed-replace; boundary=frame",
			"not a valid / media ; type ;=",
		}
		for _, ct := range rewritten {
			resp, b := do(t, "POST", srv.URL+"/raw?_raw=1", strings.NewReader("<svg/>"), map[string]string{"Content-Type": ct})
			if resp.StatusCode != http.StatusOK || string(b) != "<svg/>" {
				t.Fatalf("ct=%q: status=%d body=%q", ct, resp.StatusCode, b)
			}
			if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
				t.Errorf("ct=%q: got Content-Type=%q want text/plain; charset=utf-8", ct, got)
			}
			if got := resp.Header.Get("Content-Disposition"); got != "attachment" {
				t.Errorf("ct=%q: got Content-Disposition=%q want attachment", ct, got)
			}
		}
		allowed := []string{"text/plain", "application/json", "image/png"}
		for _, ct := range allowed {
			resp, _ := do(t, "POST", srv.URL+"/raw?_raw=1", strings.NewReader("ok"), map[string]string{"Content-Type": ct})
			if got := resp.Header.Get("Content-Type"); got != ct {
				t.Errorf("ct=%q: got Content-Type=%q want %q", ct, got, ct)
			}
			if got := resp.Header.Get("Content-Disposition"); got != "" {
				t.Errorf("ct=%q: unexpected Content-Disposition=%q", ct, got)
			}
		}
	})
}

func TestIdleBinMemory(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	_ = New(Options{Logger: log}) // warm shared UI assets

	const n = 1000
	bins := make([]*Torrap, n)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range bins {
		bins[i] = New(Options{
			SendURL: "../../b/k7q3xam2tavr5lzc4hneywd6bq/",
			Limits:  Limits{MaxBodyBytes: DefaultMaxBodyBytes, History: 100},
			Logger:  log,
		})
	}
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(bins)

	bytesPerBin := (after.TotalAlloc - before.TotalAlloc) / n
	if bytesPerBin >= 1024 {
		t.Fatalf("idle bin allocated %d bytes/bin, want < 1024", bytesPerBin)
	}
}

func BenchmarkIdleBin(b *testing.B) {
	log := slog.New(slog.DiscardHandler)
	_ = New(Options{Logger: log}) // warm shared UI assets
	b.ReportAllocs()
	var sink *Torrap
	for b.Loop() {
		sink = New(Options{
			SendURL: "../../b/k7q3xam2tavr5lzc4hneywd6bq/",
			Limits:  Limits{MaxBodyBytes: DefaultMaxBodyBytes, History: 100},
			Logger:  log,
		})
	}
	_ = sink
}

func BenchmarkCapture1KiB(b *testing.B) {
	log := slog.New(slog.DiscardHandler)
	tr := New(Options{
		Limits: Limits{MaxBodyBytes: DefaultMaxBodyBytes, History: 100},
		Logger: log,
	})
	h := tr.CaptureHandler()
	payload := []byte(`{"data":"` + strings.Repeat("a", 1024-11) + `"}`)

	b.ReportAllocs()
	for b.Loop() {
		req := httptest.NewRequest("POST", "/webhook?event=test", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}
