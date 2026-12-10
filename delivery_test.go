// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/BonfireTrunk/torrap/internal/transforms"
)

func TestAutomaticDeliveryAtCapacity(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("Bun is required for transform delivery")
	}
	workspace, err := OpenTransforms(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	workers := cap(workspace.slots)
	arrived := make(chan struct{}, workers+1)
	release := make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived <- struct{}{}
		select {
		case <-release:
			w.WriteHeader(http.StatusServiceUnavailable)
		case <-r.Context().Done():
		}
	}))
	defer target.Close()
	defer workspace.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()

	rule := transforms.Rule{ID: "busy", Method: "POST", Path: "/orders", Active: true, Destination: target.URL, Script: "function transform(body) { return body }"}
	if err := workspace.engine.Save(rule); err != nil {
		t.Fatal(err)
	}
	app := New(Options{Transforms: workspace})
	capture := func() string {
		t.Helper()
		w := managementRequest(app, http.MethodPost, "/orders", `{"order":7}`, map[string]string{"Content-Type": "application/json"})
		id := w.Header().Get("X-Torrap-Id")
		if w.Code != http.StatusOK || id == "" {
			t.Fatalf("capture: HTTP %d, request ID %q", w.Code, id)
		}
		return id
	}
	for range workers {
		capture()
	}
	deadline := time.After(10 * time.Second)
	for range workers {
		select {
		case <-arrived:
		case <-deadline:
			t.Fatal("webhook did not receive every in-flight delivery")
		}
	}
	overflow := capture()
	readResults := func() []deliveryResult {
		t.Helper()
		var results []deliveryResult
		w := managementRequest(app.UIHandler(), http.MethodGet, "/api/transforms/results", "", nil)
		if err := json.Unmarshal(w.Body.Bytes(), &results); err != nil {
			t.Fatal(err)
		}
		return results
	}
	results := readResults()
	if len(results) != 1 || results[0].ID != overflow || results[0].Rule != rule.ID || results[0].Error != "Skipped: all transform workers are busy" || results[0].Status != 0 {
		t.Fatalf("overflow delivery results: %+v", results)
	}

	unblock()
	waitForAutomaticDeliveries(t, workspace)
	next := capture()
	waitForAutomaticDeliveries(t, workspace)
	results = readResults()
	if len(results) != workers+2 || results[0].ID != next || results[0].Status != http.StatusServiceUnavailable || results[0].Error == "" {
		t.Fatalf("expected a new attempt and its downstream failure after capacity returned: %+v", results)
	}
	if len(arrived) != 1 {
		t.Fatalf("received %d further deliveries, want one", len(arrived))
	}
}

// Call after the capture handlers return, once all their workers have registered.
func waitForAutomaticDeliveries(t *testing.T, workspaces ...*Transforms) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		for _, workspace := range workspaces {
			workspace.workers.Wait()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("automatic deliveries did not finish")
	}
}

func TestEchoWithMissingBun(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	workspace, err := OpenTransforms(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(workspace.Close)
	rule := transforms.Rule{ID: "orders", Method: "POST", Path: "/orders", Active: true, Destination: "http://orders.invalid/hook", Script: "function transform(body) { return body }"}
	if err := workspace.engine.Save(rule); err != nil {
		t.Fatal(err)
	}
	app := New(Options{Transforms: workspace})
	w := managementRequest(app, http.MethodPost, "/orders", `{"id":17}`, map[string]string{"Content-Type": "application/json"})
	var echo Request
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &echo) != nil || echo.ID == "" || echo.Body != `{"id":17}` {
		t.Fatalf("unexpected echo without Bun: %d %s", w.Code, w.Body)
	}
	waitForAutomaticDeliveries(t, workspace)
	results := managementRequest(app.UIHandler(), http.MethodGet, "/api/transforms/results", "", nil)
	var got []deliveryResult
	if err := json.Unmarshal(results.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != echo.ID || got[0].Rule != rule.ID || got[0].Status != 0 || got[0].Error != "Bun executable was not found" {
		t.Fatalf("unexpected delivery result without Bun: %+v", got)
	}
}
