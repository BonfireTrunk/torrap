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
		if len(history) == 3 {
			var delivered, invalidBody, reflected bool
			for _, result := range history {
				delivered = delivered || result.Status == http.StatusAccepted
				invalidBody = invalidBody || result.Error == "Skipped: a complete UTF-8 JSON body with a JSON content type is required"
				reflected = reflected || result.Error == "Skipped: delivery chain returned here or reached its hop limit"
			}
			if !delivered || !invalidBody || !reflected {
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

func TestTransformsStopsReflectedDeliveryChains(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("Bun is required for transform execution")
	}
	delivered := make(chan string, 2)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered <- r.Header.Get("X-Torrap-Delivery")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer target.Close()

	workspace, err := OpenTransforms(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	rule := transforms.Rule{
		ID:          "orders",
		Method:      http.MethodPost,
		Path:        "/orders",
		Active:      true,
		Destination: target.URL,
		Script:      "function transform(body) { return body }",
	}
	if err := workspace.engine.Save(rule); err != nil {
		t.Fatal(err)
	}
	app := New(Options{Transforms: workspace})
	foreign := "torrap-0123456789abcdef"
	managementRequest(app, http.MethodPost, "/orders", `{"id":1}`, map[string]string{
		"Content-Type":      "application/json",
		"X-Torrap-Delivery": foreign + ",1",
	})
	waitForAutomaticDeliveries(t, workspace)

	var chain string
	select {
	case chain = <-delivered:
		markers := strings.Split(chain, ",")
		if len(markers) != 2 || markers[0] != foreign || !isTransformDelivery(&http.Request{Header: http.Header{"X-Torrap-Delivery": []string{chain}}}) {
			t.Fatalf("outbound delivery chain = %q", chain)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delivery with a foreign marker was not forwarded")
	}

	managementRequest(app, http.MethodPost, "/orders", `{"id":2}`, map[string]string{
		"Content-Type":      "application/json",
		"X-Torrap-Delivery": chain,
	})
	managementRequest(app, http.MethodPost, "/orders", `{"id":3}`, map[string]string{
		"Content-Type":      "application/json",
		"X-Torrap-Delivery": "torrap-0000000000000001,torrap-0000000000000002,torrap-0000000000000003,torrap-0000000000000004",
	})
	waitForAutomaticDeliveries(t, workspace)

	select {
	case extra := <-delivered:
		t.Fatalf("reflected or capped chain delivered again: %q", extra)
	default:
	}
	results := managementRequest(app.UIHandler(), http.MethodGet, "/api/transforms/results", "", nil)
	var history []deliveryResult
	if err := json.Unmarshal(results.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	var deliveredCount, skippedCount int
	for _, result := range history {
		if result.Status == http.StatusAccepted {
			deliveredCount++
		}
		if result.Error == "Skipped: delivery chain returned here or reached its hop limit" {
			skippedCount++
		}
	}
	if len(history) != 3 || deliveredCount != 1 || skippedCount != 2 {
		t.Fatalf("delivery chain history = %+v", history)
	}
}

func TestTransformsAPIEditLifecyclePersists(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rules")
	workspace, err := OpenTransforms(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	h := New(Options{Transforms: workspace}).UIHandler()

	created := `{"id":"orders","method":"POST","path":"/orders","script":"function transform(body){return {version:1}}","destination":"http://127.0.0.1:9000/orders","active":false}`
	if response := managementRequest(h, http.MethodPost, "/api/transforms", created, nil); response.Code != http.StatusNoContent {
		t.Fatalf("create status = %d: %s", response.Code, response.Body)
	}
	conflicting := `{"id":"orders","method":"POST","path":"/overwritten","script":"function transform(body){return {version:99}}","destination":"http://127.0.0.1:9000/overwritten","active":true}`
	if response := managementRequest(h, http.MethodPost, "/api/transforms", conflicting, nil); response.Code != http.StatusConflict {
		t.Fatalf("duplicate create status = %d: %s", response.Code, response.Body)
	}
	if rules := transformRules(t, h); len(rules) != 1 || rules[0].Path != "/orders" || !strings.Contains(rules[0].Script, "version:1") {
		t.Fatalf("duplicate create changed the existing rule: %#v", rules)
	}

	updated := `{"id":"orders","method":"POST","path":"/orders/v2","script":"function transform(body){return {version:2}}","destination":"http://127.0.0.1:9000/orders","active":true}`
	if response := managementRequest(h, http.MethodPut, "/api/transforms", updated, nil); response.Code != http.StatusNoContent {
		t.Fatalf("update status = %d: %s", response.Code, response.Body)
	}
	workspace.Close()

	reopened, err := OpenTransforms(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	reopenedHandler := New(Options{Transforms: reopened}).UIHandler()
	rules := transformRules(t, reopenedHandler)
	if len(rules) != 1 || rules[0].ID != "orders" || rules[0].Path != "/orders/v2" || !rules[0].Active || !strings.Contains(rules[0].Script, "version:2") {
		t.Fatalf("reopened rules = %#v", rules)
	}

	if response := managementRequest(reopenedHandler, http.MethodDelete, "/api/transforms/orders", "", nil); response.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d: %s", response.Code, response.Body)
	}
	if rules := transformRules(t, reopenedHandler); len(rules) != 0 {
		t.Fatalf("rules after delete = %#v", rules)
	}
	reopened.Close()
	deleted, err := OpenTransforms(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(deleted.Close)
	if rules := transformRules(t, New(Options{Transforms: deleted}).UIHandler()); len(rules) != 0 {
		t.Fatalf("rules after reopening deleted workspace = %#v", rules)
	}
}

func TestTransformsAPIReadOnlyRedactsAndAllowsSelection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rules")
	editable, err := OpenTransforms(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	rule := transforms.Rule{
		ID:          "orders",
		Method:      http.MethodPost,
		Path:        "/orders",
		Script:      "function transform(body){return body}",
		Destination: "https://private.example.test/hooks/orders",
	}
	if err := editable.engine.Save(rule); err != nil {
		t.Fatal(err)
	}
	editable.Close()

	readOnly, err := OpenTransforms(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(readOnly.Close)
	h := New(Options{Transforms: readOnly}).UIHandler()
	rules := transformRules(t, h)
	if len(rules) != 1 || rules[0].Destination != "" || rules[0].Script != rule.Script {
		t.Fatalf("read-only rules = %#v", rules)
	}

	definition := `{"id":"orders","method":"POST","path":"/orders","script":"function transform(body){return 0}","destination":"https://changed.example.test"}`
	for _, request := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/transforms", definition},
		{http.MethodPut, "/api/transforms", definition},
		{http.MethodDelete, "/api/transforms/orders", ""},
		{http.MethodPost, "/api/transforms/orders/send", `{"body":{}}`},
	} {
		response := managementRequest(h, request.method, request.path, request.body, nil)
		if response.Code != http.StatusForbidden {
			t.Errorf("%s %s status = %d: %s", request.method, request.path, response.Code, response.Body)
		}
	}
	if response := managementRequest(h, http.MethodPost, "/api/transforms/orders/select", `{"active":true}`, nil); response.Code != http.StatusNoContent {
		t.Fatalf("select status = %d: %s", response.Code, response.Body)
	}
	rules = transformRules(t, h)
	if len(rules) != 1 || !rules[0].Active || rules[0].Destination != "" {
		t.Fatalf("selected rules = %#v", rules)
	}
}

func TestTransformsAPIManualSend(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("Bun is required for transform execution")
	}
	type delivery struct {
		body      string
		ownMarker bool
	}
	delivered := make(chan delivery, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		delivered <- delivery{body: string(body), ownMarker: isTransformDelivery(r)}
		w.WriteHeader(http.StatusCreated)
	}))
	defer target.Close()

	workspace, err := OpenTransforms(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(workspace.Close)
	rule := transforms.Rule{
		ID:          "orders",
		Method:      http.MethodPost,
		Path:        "/orders",
		Script:      "function transform(body){return {order:body.id}}",
		Destination: target.URL,
	}
	if err := workspace.engine.Save(rule); err != nil {
		t.Fatal(err)
	}
	h := New(Options{Transforms: workspace}).UIHandler()
	response := managementRequest(h, http.MethodPost, "/api/transforms/orders/send", `{"body":{"id":"manual"}}`, nil)
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"status":201}` {
		t.Fatalf("send response = %d: %s", response.Code, response.Body)
	}
	select {
	case got := <-delivered:
		if got.body != `{"order":"manual"}` || !got.ownMarker {
			t.Fatalf("manual delivery = %#v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("manual delivery timed out")
	}
}

func transformRules(t *testing.T, handler http.Handler) []transforms.Rule {
	t.Helper()
	response := managementRequest(handler, http.MethodGet, "/api/transforms", "", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", response.Code, response.Body)
	}
	var rules []transforms.Rule
	if err := json.Unmarshal(response.Body.Bytes(), &rules); err != nil {
		t.Fatal(err)
	}
	return rules
}
