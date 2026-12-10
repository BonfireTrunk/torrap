// SPDX-License-Identifier: AGPL-3.0-or-later

package transforms

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const script = `function transform(body) { return {id: body.id, changed: true}; }`

func rule(id string) Rule {
	return Rule{ID: id, Method: "POST", Path: "/orders", Script: script, Destination: "http://example.test/hook"}
}

func TestOpenMissingDirectoryAndSave(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "transforms")
	e, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.List(); len(got) != 0 {
		t.Fatalf("rules = %#v", got)
	}
	if err := e.Save(rule("order")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.json")); err != nil {
		t.Fatal(err)
	}
	if got := savedScript(t, dir); got != "order.js" {
		t.Fatalf("first saved script = %q", got)
	}
	if err := e.Create(rule("order")); !errors.Is(err, ErrRuleExists) {
		t.Fatalf("Create duplicate error = %v", err)
	}
	loaded, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := loaded.List()
	if len(got) != 1 || got[0].Script != script || got[0].ID != "order" {
		t.Fatalf("rules = %#v", got)
	}
}

func TestSelectAndMatchOrder(t *testing.T) {
	e, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first := rule("first")
	first.Regex = true
	first.Path = `^/orders/`
	second := rule("second")
	second.Path = "/orders/1"
	if err := e.Save(first); err != nil {
		t.Fatal(err)
	}
	if err := e.Save(second); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Match("POST", "/orders/1"); ok {
		t.Fatal("inactive rule matched")
	}
	if err := e.Select("first", true); err != nil {
		t.Fatal(err)
	}
	got, ok := e.Match("POST", "/orders/1")
	if !ok || got.ID != "first" {
		t.Fatalf("match = %#v, %v", got, ok)
	}
	if err := e.Delete("first"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Match("POST", "/orders/1"); ok {
		t.Fatal("deleted rule matched")
	}
}

func TestNextDeliveryHeaderBoundsAndPreservesValidMarkers(t *testing.T) {
	foreign := "torrap-0123456789abcdef"
	header, forward := NextDeliveryHeader("1, " + foreign)
	if !forward || header != foreign+","+deliveryMarker {
		t.Fatalf("NextDeliveryHeader preserved header = %q, forward = %t", header, forward)
	}
	if !IsOwnDelivery(foreign + "," + deliveryMarker) {
		t.Fatal("IsOwnDelivery did not recognize own marker in a delivery chain")
	}

	for _, value := range []string{
		foreign + "," + foreign,
		foreign + "," + deliveryMarker,
		"torrap-0000000000000001,torrap-0000000000000002,torrap-0000000000000003,torrap-0000000000000004",
	} {
		if header, forward := NextDeliveryHeader(value); forward || header != "" {
			t.Fatalf("NextDeliveryHeader(%q) = %q, %t; want no forwarding", value, header, forward)
		}
	}
}

func TestIndexRejectsTraversalAndInvalidScript(t *testing.T) {
	dir := t.TempDir()
	for name, index := range map[string]string{
		"traversal": `{"rules":[{"id":"a","method":"POST","path":"/x","script":"../x.js"}]}`,
		"missing":   `{"rules":[{"id":"a","method":"POST","path":"/x","script":"a.js"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(index), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir); err == nil {
				t.Fatal("Open succeeded")
			}
		})
	}
}

func TestIndexAcceptsIndependentScriptFilename(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "orders"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "orders", "normalize.js"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	index := `{"rules":[{"id":"order-created","method":"POST","path":"/orders","script":"orders/normalize.js","destination":"http://example.test/hook"}]}`
	if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(index), 0600); err != nil {
		t.Fatal(err)
	}
	e, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if rules := e.List(); len(rules) != 1 || rules[0].ID != "order-created" || rules[0].Script != script {
		t.Fatalf("rules = %#v", rules)
	}
}

func TestSavePreservesMappedScriptUntilCombinedEdit(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "orders"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "orders", "normalize.js"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	index := `{"rules":[{"id":"order-created","method":"POST","path":"/orders","script":"orders/normalize.js","destination":"http://example.test/one"}]}`
	if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(index), 0600); err != nil {
		t.Fatal(err)
	}
	e, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := e.List()[0]
	r.Destination = "http://example.test/two"
	if err := e.Save(r); err != nil {
		t.Fatal(err)
	}
	if got := savedScript(t, dir); got != "orders/normalize.js" {
		t.Fatalf("metadata edit mapped script to %q", got)
	}
	r = e.List()[0]
	r.Script = `function transform(body) { return {id: body.id, source: "updated"}; }`
	if err := e.Save(r); err != nil {
		t.Fatal(err)
	}
	if got := savedScript(t, dir); got != "orders/normalize.js" {
		t.Fatalf("code edit mapped script to %q", got)
	}
	updatedSource, err := os.ReadFile(filepath.Join(dir, "orders", "normalize.js"))
	if err != nil || string(updatedSource) != r.Script {
		t.Fatalf("updated source %q, err %v", updatedSource, err)
	}
	r.Destination = "http://example.test/three"
	r.Script = `function transform(body) { return {id: body.id, source: "copy"}; }`
	if err := e.Save(r); err != nil {
		t.Fatal(err)
	}
	if got := savedScript(t, dir); got == "orders/normalize.js" || !strings.HasPrefix(got, "orders/order-created.") {
		t.Fatalf("combined edit mapped script to %q", got)
	}
	if old, err := os.ReadFile(filepath.Join(dir, "orders", "normalize.js")); err != nil || string(old) != string(updatedSource) {
		t.Fatalf("original script changed or removed: %q, %v", old, err)
	}
}

func TestSaveFailureLeavesPreviousPersistedRuleUsable(t *testing.T) {
	dir := t.TempDir()
	const sourceFile = "orders/normalize.js"
	const originalDestination = "http://example.test/hook"
	if err := os.Mkdir(filepath.Join(dir, "orders"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(sourceFile)), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	index := `{"rules":[{"id":"order-created","method":"POST","path":"/orders","script":"orders/normalize.js","destination":"` + originalDestination + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(index), 0600); err != nil {
		t.Fatal(err)
	}

	e, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	changed := e.List()[0]
	changed.Script = `function transform(body) { return {id: body.id, changed: "new"}; }`
	changed.Destination = "http://example.test/changed"
	indexBackup := filepath.Join(dir, "index.backup")
	if err := os.Rename(filepath.Join(dir, "index.json"), indexBackup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "index.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := e.Save(changed); err == nil {
		t.Fatal("Save succeeded when index.json could not be replaced")
	}
	if got := e.List()[0]; got.Script != script || got.Destination != originalDestination {
		t.Fatalf("in-memory rule changed after failed save: %#v", got)
	}
	if source, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(sourceFile))); err != nil || string(source) != script {
		t.Fatalf("original source changed after failed save: %q, %v", source, err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "orders"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "normalize.js" {
		t.Fatalf("failed save left script files: %#v", entries)
	}
	if err := os.Remove(filepath.Join(dir, "index.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(indexBackup, filepath.Join(dir, "index.json")); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := reopened.List(); len(got) != 1 || got[0].Script != script || got[0].Destination != originalDestination {
		t.Fatalf("reopened rule after failed save = %#v", got)
	}
}

func TestOpenRejectsIncompleteOrUnknownIndex(t *testing.T) {
	validScript := `function transform(body) { return body; }`
	for name, index := range map[string]string{
		"missing rules": `{}`,
		"null rules":    `{"rules":null}`,
		"unknown index": `{"rules":[],"typo":true}`,
		"unknown rule":  `{"rules":[{"id":"a","method":"POST","path":"/x","script":"a.js","unknown":true}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "a.js"), []byte(validScript), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(index), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir); err == nil {
				t.Fatal("Open succeeded")
			}
		})
	}
}

func TestScriptPathValidation(t *testing.T) {
	for _, name := range []string{"orders/normalize.js", "a.js"} {
		if !validScriptFile(name) {
			t.Errorf("validScriptFile(%q) = false", name)
		}
	}
	for _, name := range []string{"../a.js", `orders\\a.js`, "/a.js", "orders/../a.js"} {
		if validScriptFile(name) {
			t.Errorf("validScriptFile(%q) = true", name)
		}
	}
}

func TestSelectRequiresDestination(t *testing.T) {
	e, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := rule("draft")
	r.Destination = ""
	if err := e.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := e.Select(r.ID, true); err == nil {
		t.Fatal("Select accepted an active transform without a destination")
	}
}

func TestRun(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not installed")
	}
	e, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.Run(context.Background(), rule("run"), []byte(`{"id":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil || got["id"] != "a" || got["changed"] != true {
		t.Fatalf("output %q, err %v", out, err)
	}
}

func TestRunLimits(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not installed")
	}
	e, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		script string
		want   string
	}{
		{"timeout", `function transform(body) { for (;;) {} }`, "transform timed out"},
		{"output", `function transform(body) { return "x".repeat(1048577); }`, "transform output exceeds 1 MiB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.Run(context.Background(), Rule{Script: tt.script}, []byte(`{"id":"a"}`))
			if err == nil || err.Error() != tt.want {
				t.Fatalf("Run error = %v, want %q", err, tt.want)
			}
		})
	}
	tooLarge := Rule{Script: strings.Repeat("x", maxScriptBytes+1)}
	if _, err := e.Run(context.Background(), tooLarge, []byte(`{"id":"a"}`)); err == nil || err.Error() != "invalid transform script" {
		t.Fatalf("Run oversized script error = %v", err)
	}
}

func savedScript(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		Rules []Rule `json:"rules"`
	}
	if err := json.Unmarshal(data, &index); err != nil || len(index.Rules) != 1 {
		t.Fatalf("index %s, err %v", data, err)
	}
	return index.Rules[0].Script
}

func TestSend(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not installed")
	}
	received := make(chan struct {
		Delivery string
		Body     []byte
	}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		received <- struct {
			Delivery string
			Body     []byte
		}{Delivery: r.Header.Get("X-Torrap-Delivery"), Body: body}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	e, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := rule("send")
	r.Destination = server.URL
	status, err := e.Send(context.Background(), r, []byte(`{"id":"a"}`))
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("Send status %d err %v", status, err)
	}
	var got struct {
		Delivery string
		Body     []byte
	}
	select {
	case got = <-received:
	default:
		t.Fatal("webhook handler did not receive successful delivery")
	}
	if !IsOwnDelivery(got.Delivery) || string(got.Body) != `{"id":"a","changed":true}` {
		t.Fatalf("status %d err %v received %#v", status, err, got)
	}
}

func TestSendSkipsWebhookWhenTransformFails(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not installed")
	}
	received := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	e, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	r := rule("broken")
	r.Destination = server.URL
	r.Script = `function transform(body) { throw new Error("broken"); }`
	status, err := e.Send(context.Background(), r, []byte(`{"id":"a"}`))
	if status != 0 || err == nil || err.Error() != "transform failed" {
		t.Fatalf("Send status %d err %v", status, err)
	}
	select {
	case <-received:
		t.Fatal("webhook received a failed transform")
	default:
	}
}

func TestSendReturnsRedirectWithoutFollowingIt(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not installed")
	}
	redirected := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/destination", http.StatusTemporaryRedirect)
		case "/destination":
			redirected <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	e, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	r := rule("redirect")
	r.Destination = server.URL + "/start"
	status, err := e.Send(context.Background(), r, []byte(`{"id":"a"}`))
	if err != nil || status != http.StatusTemporaryRedirect {
		t.Fatalf("Send status %d err %v", status, err)
	}
	select {
	case <-redirected:
		t.Fatal("Send followed the redirect")
	default:
	}
}
