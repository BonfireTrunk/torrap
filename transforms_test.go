// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BonfireTrunk/torrap/internal/transforms"
)

func managementRequest(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:4242"
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestTransformsManagementModes(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		h := New(Options{}).UIHandler()
		for _, route := range []string{"/api/transforms", "/api/transforms/results", "/api/transforms/preview", "/api/transforms/a/select"} {
			if w := managementRequest(h, "POST", route, "{}", nil); w.Code != 404 {
				t.Fatalf("%s: %d", route, w.Code)
			}
		}
	})
	for _, editable := range []bool{false, true} {
		ts, err := OpenTransforms(filepath.Join(t.TempDir(), "rules"), editable)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ts.Close)
		h := New(Options{Transforms: ts}).UIHandler()
		mode := "select"
		if editable {
			mode = "edit"
		}
		if w := managementRequest(h, "GET", "/", "", nil); !strings.Contains(w.Body.String(), `name="torrap-transforms" content="`+mode+`"`) {
			t.Error("missing mode", mode)
		}
		rule := `{"id":"orders","path":"/orders","method":"POST","script":"function transform(body){return body}","destination":"http://localhost/orders"}`
		w := managementRequest(h, "PUT", "/api/transforms", rule, nil)
		if editable && w.Code != 204 || !editable && w.Code != 403 {
			t.Errorf("mode %s save: %d %s", mode, w.Code, w.Body)
		}
		for _, proxyHeader := range []string{"Forwarded", "X-Real-IP", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
			if w := managementRequest(h, "GET", "/api/transforms/mode", "", map[string]string{proxyHeader: "upstream"}); w.Code != 404 {
				t.Errorf("%s was treated as local", proxyHeader)
			}
		}
		headers := map[string]string{"Origin": "https://another.example"}
		if w := managementRequest(h, "PUT", "/api/transforms", rule, headers); w.Code != 403 {
			t.Errorf("cross origin: %d", w.Code)
		}
		for _, token := range []string{"", ts.ManagementToken()} {
			r := httptest.NewRequest("GET", "http://remote.example/api/transforms/mode", nil)
			r.Header.Set("X-Torrap-Manage", token)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if token == "" && w.Code != 404 || token != "" && w.Code != 200 {
				t.Errorf("remote access mode %s: %d", mode, w.Code)
			}
		}
	}
}

func TestTransformsDispatchAndPreview(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("Bun is required for transform execution")
	}
	type observed struct{ payload, marker string }
	delivered := make(chan observed, 2)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || !isTransformDelivery(r) || r.Header.Get("Authorization") != "" {
			t.Error("unexpected outbound request")
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		delivered <- observed{string(b), r.Header.Get("X-Torrap-Delivery")}
		w.WriteHeader(202)
	}))
	defer target.Close()
	ts, err := OpenTransforms(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	rule := transforms.Rule{ID: "orders", Method: "POST", Path: "/orders", Destination: target.URL, Script: "function transform(body){return {value:body.order}}", Active: true}
	if err := ts.engine.Save(rule); err != nil {
		t.Fatal(err)
	}
	app := New(Options{Transforms: ts, MaxBodyBytes: 32})
	h := app.UIHandler()
	w := managementRequest(h, "POST", "/api/transforms/preview", `{"rule":{"id":"orders","script":"function transform(){return 99}"},"body":{"order":7}}`, nil)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"value":7}` {
		t.Fatalf("saved-only preview: %d %s", w.Code, w.Body)
	}
	select {
	case <-delivered:
		t.Fatal("preview sent a webhook")
	default:
	}
	w = managementRequest(app.CaptureHandler(), "POST", "/orders", `{"order":7}`, map[string]string{"Content-Type": "application/json", "Authorization": "test", "X-Torrap-Delivery": "1"})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"order": 7`) {
		t.Fatalf("echo: %s", w.Body)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var marker string
	select {
	case b := <-delivered:
		marker = b.marker
		if b.payload != `{"value":7}` {
			t.Fatal(b)
		}
	case <-ctx.Done():
		t.Fatal("delivery timed out")
	}
	managementRequest(app, "POST", "/orders", strings.Repeat("1", 40), map[string]string{"Content-Type": "application/json"})
	managementRequest(app, "POST", "/orders", "{}", map[string]string{"Content-Type": "application/json", "X-Torrap-Delivery": marker})
	for {
		w = managementRequest(h, "GET", "/api/transforms/results", "", nil)
		var history []deliveryResult
		if err := json.Unmarshal(w.Body.Bytes(), &history); err != nil {
			t.Fatal(err)
		}
		if len(history) == 2 {
			if history[0].Status+history[1].Status != 202 {
				t.Fatal(history)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("missing delivery results")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
