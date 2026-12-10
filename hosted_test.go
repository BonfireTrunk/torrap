// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostedTransformsEndpointIsolation(t *testing.T) {
	dir := t.TempDir()
	alphaKey := "0123456789abcdefghijklmnopqrstuv"
	betaKey := "abcdefghijklmnopqrstuvwxyz012345"
	manifest := `{"endpoints":[{"id":"alpha","management_key":"` + alphaKey + `","transforms_dir":"alpha"},{"id":"beta","management_key":"` + betaKey + `","transforms_dir":"beta"}]}`
	if err := os.WriteFile(filepath.Join(dir, "hosted.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	hosted, err := OpenHostedTransforms(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer hosted.Close()

	alpha := httptest.NewRequest(http.MethodPost, "http://example.test/b/alpha/orders", strings.NewReader(`{"id":"a"}`))
	alpha.Header.Set("Content-Type", "application/json")
	alphaResult := httptest.NewRecorder()
	hosted.ServeHTTP(alphaResult, alpha)
	if alphaResult.Code != http.StatusOK {
		t.Fatalf("alpha capture status = %d", alphaResult.Code)
	}
	beta := httptest.NewRequest(http.MethodPost, "http://example.test/b/beta/orders", strings.NewReader(`{"id":"b"}`))
	beta.Header.Set("Content-Type", "application/json")
	betaResult := httptest.NewRecorder()
	hosted.ServeHTTP(betaResult, beta)
	if betaResult.Code != http.StatusOK {
		t.Fatalf("beta capture status = %d", betaResult.Code)
	}
	for _, endpoint := range []struct{ key, body, foreignID string }{
		{alphaKey, `{"id":"a"}`, betaResult.Header().Get("X-Torrap-Id")},
		{betaKey, `{"id":"b"}`, alphaResult.Header().Get("X-Torrap-Id")},
	} {
		api := "/v/" + endpoint.key + "/api/requests"
		list := managementRequest(hosted, "GET", api, "", nil)
		var captures []Request
		if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &captures) != nil || len(captures) != 1 || captures[0].Body != endpoint.body {
			t.Fatalf("unexpected private capture list: HTTP %d %s", list.Code, list.Body)
		}
		if endpoint.foreignID == "" {
			t.Fatal("capture missing its request ID")
		}
		if got := managementRequest(hosted, "GET", api+"/"+endpoint.foreignID, "", nil); got.Code != http.StatusNotFound {
			t.Fatalf("lookup of another endpoint's capture returned HTTP %d", got.Code)
		}
	}

	wrongKey := httptest.NewRequest(http.MethodGet, "http://example.test/v/abcdefghijklmnopqrstuvwxyz999999/", nil)
	wrongKeyResult := httptest.NewRecorder()
	hosted.ServeHTTP(wrongKeyResult, wrongKey)
	if wrongKeyResult.Code != http.StatusNotFound {
		t.Fatalf("wrong management key status = %d, want 404", wrongKeyResult.Code)
	}
	if len(hosted.byID["alpha"].torrap.Requests()) != 1 {
		t.Fatal("management request reached alpha capture history")
	}
	if strings.Contains(alphaResult.Body.String(), alphaKey) {
		t.Fatal("capture response leaked management key")
	}
}

func TestHostedTransformsDisabledStillCaptures(t *testing.T) {
	dir := t.TempDir()
	key := "0123456789abcdefghijklmnopqrstuv"
	manifest := `{"endpoints":[{"id":"alpha","management_key":"` + key + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "hosted.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	hosted, err := OpenHostedTransforms(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer hosted.Close()
	capture := httptest.NewRecorder()
	hosted.ServeHTTP(capture, httptest.NewRequest(http.MethodPost, "http://example.test/b/alpha/", strings.NewReader(`{"ok":true}`)))
	if capture.Code != http.StatusOK {
		t.Fatalf("disabled capture status = %d", capture.Code)
	}
	transforms := httptest.NewRecorder()
	hosted.ServeHTTP(transforms, httptest.NewRequest(http.MethodGet, "http://example.test/v/"+key+"/api/transforms", nil))
	if transforms.Code != http.StatusNotFound {
		t.Fatalf("disabled transforms status = %d, want 404", transforms.Code)
	}
}

func TestHostedManagementCannotEditDefinitions(t *testing.T) {
	dir := t.TempDir()
	key := "0123456789abcdefghijklmnopqrstuv"
	manifest := `{"endpoints":[{"id":"alpha","management_key":"` + key + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "hosted.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	hosted, err := OpenHostedTransforms(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer hosted.Close()
	request := httptest.NewRequest(http.MethodPut, "http://example.test/v/"+key+"/api/transforms", strings.NewReader(`{}`))
	result := httptest.NewRecorder()
	hosted.ServeHTTP(result, request)
	if result.Code != http.StatusForbidden {
		t.Fatalf("definition update status = %d, want 403", result.Code)
	}
}

func TestHostedPresetSelectionIsIndependentAndPersistent(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("Bun is required for transform delivery")
	}
	dir := t.TempDir()
	alphaKey := "0123456789abcdefghijklmnopqrstuv"
	betaKey := "abcdefghijklmnopqrstuvwxyz012345"
	delivered := make(chan string, 2)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.Header.Get("X-Torrap-Delivery") == "" {
			t.Error("missing transform delivery marker")
		}
		delivered <- string(body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer webhook.Close()
	presetDir := filepath.Join(dir, "catalog")
	if err := os.Mkdir(presetDir, 0700); err != nil {
		t.Fatal(err)
	}
	index := `{"rules":[{"id":"deliver","method":"POST","path":"/orders","script":"deliver.js","destination":"` + webhook.URL + `","active":false}]}`
	if err := os.WriteFile(filepath.Join(presetDir, "index.json"), []byte(index), 0600); err != nil {
		t.Fatal(err)
	}
	script := `function transform(body) { return {endpoint: body.endpoint, changed: true}; }`
	if err := os.WriteFile(filepath.Join(presetDir, "deliver.js"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := `{"endpoints":[{"id":"alpha","management_key":"` + alphaKey + `","transforms_dir":"endpoints/alpha","preset_dir":"catalog"},{"id":"beta","management_key":"` + betaKey + `","transforms_dir":"endpoints/beta","preset_dir":"catalog"}]}`
	if err := os.WriteFile(filepath.Join(dir, "hosted.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	hosted, err := OpenHostedTransforms(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	selectAlpha := httptest.NewRequest(http.MethodPost, "http://example.test/v/"+alphaKey+"/api/transforms/deliver/select", strings.NewReader(`{"active":true}`))
	selectAlpha.Header.Set("Content-Type", "application/json")
	selectionResult := httptest.NewRecorder()
	hosted.ServeHTTP(selectionResult, selectAlpha)
	if selectionResult.Code != http.StatusNoContent {
		t.Fatalf("selection status = %d: %s", selectionResult.Code, selectionResult.Body)
	}
	checkSelection := func(handler http.Handler, key string, want bool) {
		t.Helper()
		list := managementRequest(handler, "GET", "/v/"+key+"/api/transforms", "", nil)
		var rules []struct {
			ID     string
			Active bool
		}
		if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &rules) != nil || len(rules) != 1 || rules[0].ID != "deliver" || rules[0].Active != want {
			t.Fatalf("want deliver active=%t, got HTTP %d %s", want, list.Code, list.Body)
		}
	}
	checkSelection(hosted, alphaKey, true)
	checkSelection(hosted, betaKey, false)
	view := httptest.NewRecorder()
	hosted.ServeHTTP(view, httptest.NewRequest(http.MethodGet, "http://example.test/v/"+alphaKey+"/", nil))
	if view.Code != http.StatusOK || !strings.Contains(view.Body.String(), `name="torrap-send" content="../../b/alpha/"`) {
		t.Fatalf("management page did not expose alpha capture target: %d", view.Code)
	}
	if strings.Contains(view.Body.String(), betaKey) || strings.Contains(view.Body.String(), alphaKey) {
		t.Fatal("management key leaked into UI document")
	}

	for _, endpoint := range []string{"alpha", "beta"} {
		r := httptest.NewRequest(http.MethodPost, "http://example.test/b/"+endpoint+"/orders", strings.NewReader(`{"endpoint":"`+endpoint+`"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		hosted.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s capture status = %d", endpoint, w.Code)
		}
	}
	waitForAutomaticDeliveries(t, hosted.byID["alpha"].transforms, hosted.byID["beta"].transforms)
	if len(delivered) != 1 {
		t.Fatalf("received %d webhooks, want exactly one", len(delivered))
	}
	if body := <-delivered; body != `{"endpoint":"alpha","changed":true}` {
		t.Fatalf("unexpected webhook body %s", body)
	}
	hosted.Close()

	restarted, err := OpenHostedTransforms(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	checkSelection(restarted, alphaKey, true)
	checkSelection(restarted, betaKey, false)
}

func TestHostedManagementRejectsPathEscape(t *testing.T) {
	dir := t.TempDir()
	key := "0123456789abcdefghijklmnopqrstuv"
	manifest := `{"endpoints":[{"id":"alpha","management_key":"` + key + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "hosted.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	hosted, err := OpenHostedTransforms(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer hosted.Close()
	result := httptest.NewRecorder()
	hosted.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "http://example.test/v/"+key+"/%2e%2e/b/alpha/", nil))
	if result.Code != http.StatusNotFound {
		t.Fatalf("escaped management path status = %d, want 404", result.Code)
	}
}

func TestHostedRejectsOverlappingTransformDirectoriesAndPresetAlias(t *testing.T) {
	keyA := "0123456789abcdefghijklmnopqrstuv"
	keyB := "abcdefghijklmnopqrstuvwxyz012345"
	t.Run("nested transform directories", func(t *testing.T) {
		dir := t.TempDir()
		manifest := `{"endpoints":[{"id":"alpha","management_key":"` + keyA + `","transforms_dir":"tenant"},{"id":"beta","management_key":"` + keyB + `","transforms_dir":"tenant/nested"}]}`
		if err := os.WriteFile(filepath.Join(dir, "hosted.json"), []byte(manifest), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenHostedTransforms(dir, true); err == nil {
			t.Fatal("opened overlapping transform directories")
		}
	})
	t.Run("preset destination alias", func(t *testing.T) {
		dir := t.TempDir()
		catalog := filepath.Join(dir, "catalog")
		if err := os.Mkdir(catalog, 0700); err != nil {
			t.Fatal(err)
		}
		manifest := `{"endpoints":[{"id":"alpha","management_key":"` + keyA + `","transforms_dir":"catalog","preset_dir":"catalog"}]}`
		if err := os.WriteFile(filepath.Join(dir, "hosted.json"), []byte(manifest), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenHostedTransforms(dir, true); err == nil {
			t.Fatal("opened aliased preset and transform directories")
		}
	})
}

func TestHostedNoUILeavesCaptureAvailable(t *testing.T) {
	dir := t.TempDir()
	key := "0123456789abcdefghijklmnopqrstuv"
	manifest := `{"endpoints":[{"id":"alpha","management_key":"` + key + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "hosted.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	hosted, err := OpenHostedTransformsWithOptions(dir, false, HostedOptions{DisableUI: true})
	if err != nil {
		t.Fatal(err)
	}
	defer hosted.Close()
	management := httptest.NewRecorder()
	hosted.ServeHTTP(management, httptest.NewRequest(http.MethodGet, "http://example.test/v/"+key, nil))
	if management.Code != http.StatusNotFound {
		t.Fatalf("management status = %d, want 404", management.Code)
	}
	capture := httptest.NewRecorder()
	hosted.ServeHTTP(capture, httptest.NewRequest(http.MethodPost, "http://example.test/b/alpha/", strings.NewReader(`{"ok":true}`)))
	if capture.Code != http.StatusOK {
		t.Fatalf("capture status = %d", capture.Code)
	}
}

func TestHostedManagementBareRedirectDoesNotLeakReferrer(t *testing.T) {
	dir := t.TempDir()
	key := "0123456789abcdefghijklmnopqrstuv"
	manifest := `{"endpoints":[{"id":"alpha","management_key":"` + key + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "hosted.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	hosted, err := OpenHostedTransforms(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer hosted.Close()
	result := httptest.NewRecorder()
	hosted.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "http://example.test/v/"+key, nil))
	if result.Code != http.StatusMovedPermanently {
		t.Fatalf("bare management status = %d", result.Code)
	}
	if got := result.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q", got)
	}
	if got := result.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
}
