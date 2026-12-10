// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/BonfireTrunk/torrap/internal/transforms"
)

// Transforms owns one workspace's definitions, selection, and delivery history.
type Transforms struct {
	engine   *transforms.Engine
	editable bool
	token    string
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	closed   bool
	workers  sync.WaitGroup
	slots    chan struct{}
	results  []deliveryResult
}

type deliveryResult struct {
	ID     string `json:"id"`
	Rule   string `json:"rule"`
	Status int    `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

// OpenTransforms loads a trusted directory. Editable enables script authoring.
func OpenTransforms(dir string, editable bool) (*Transforms, error) {
	engine, err := transforms.Open(dir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Transforms{
		engine: engine, editable: editable, token: rand.Text(),
		ctx: ctx, cancel: cancel, slots: make(chan struct{}, 4), results: []deliveryResult{},
	}, nil
}

// ManagementToken grants access to this workspace across local container port mappings.
func (t *Transforms) ManagementToken() string { return t.token }

// Close stops automatic deliveries and waits for their workers.
func (t *Transforms) Close() {
	t.mu.Lock()
	t.closed = true
	t.cancel()
	t.mu.Unlock()
	t.workers.Wait()
	_ = t.engine.Close()
}

type hostedManagementKey struct{}

func withTransformManagement(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), hostedManagementKey{}, true))
}

func isTransformDelivery(r *http.Request) bool {
	return transforms.IsOwnDelivery(r.Header.Get("X-Torrap-Delivery"))
}

func (t *Transforms) mode(r *http.Request) string {
	// Deliveries from another Torrap instance can also arrive over loopback.
	// A delivery may trigger a capture, but must never invoke a management action.
	if r.Header.Get("X-Torrap-Delivery") != "" {
		return "off"
	}
	if r.Context().Value(hostedManagementKey{}) == true {
		return "select"
	}
	if subtle.ConstantTimeCompare([]byte(t.token), []byte(r.Header.Get("X-Torrap-Manage"))) != 1 {
		peer, _, _ := net.SplitHostPort(r.RemoteAddr)
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = strings.Trim(r.Host, "[]")
		}
		localHost := strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
		if !net.ParseIP(peer).IsLoopback() || !localHost {
			return "off"
		}
		for _, header := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP"} {
			if r.Header.Get(header) != "" {
				return "off"
			}
		}
	}
	if t.editable {
		return "edit"
	}
	return "select"
}

func (t *Transforms) record(result deliveryResult) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.results) == 100 {
		t.results = t.results[1:]
	}
	t.results = append(t.results, result)
}

func (t *Transforms) dispatch(req *Request, path string, body []byte, inboundDelivery string) {
	rule, ok := t.engine.Match(req.Method, path)
	if !ok {
		return
	}
	result := deliveryResult{ID: req.ID, Rule: rule.ID}
	if !req.isJSON || !utf8.Valid(body) {
		result.Error = "Skipped: a complete UTF-8 JSON body with a JSON content type is required"
		t.record(result)
		return
	}
	deliveryHeader, forward := transforms.NextDeliveryHeader(inboundDelivery)
	if !forward {
		result.Error = "Skipped: delivery chain returned here or reached its hop limit"
		t.record(result)
		return
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	select {
	case t.slots <- struct{}{}:
		t.workers.Add(1)
		t.mu.Unlock()
	default:
		t.mu.Unlock()
		result.Error = "Skipped: all transform workers are busy"
		t.record(result)
		return
	}
	go func() {
		defer t.workers.Done()
		defer func() { <-t.slots }()
		status, err := t.engine.SendWithDeliveryHeader(t.ctx, rule, body, deliveryHeader)
		result.Status = status
		if err != nil {
			result.Error = err.Error()
		} else if status < 200 || status >= 300 {
			result.Error = http.StatusText(status)
			if result.Error == "" {
				result.Error = "Webhook returned an unsuccessful status"
			}
		}
		t.record(result)
	}()
}

func transformBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil || d.Decode(new(any)) != io.EOF {
		apiJSON(w, r, 400, map[string]string{"error": "expected a single JSON request within 2 MiB"})
		return false
	}
	return true
}

func (t *Transforms) serve(w http.ResponseWriter, r *http.Request, path string) {
	edit := t.mode(r) == "edit"
	fail := func(code int, message string) { apiJSON(w, r, code, map[string]string{"error": message}) }
	saved := func(id string) (transforms.Rule, bool) {
		for _, rule := range t.engine.List() {
			if rule.ID == id {
				return rule, true
			}
		}
		fail(404, "unknown transform")
		return transforms.Rule{}, false
	}
	mutation := func(err error) {
		if err != nil {
			var fileError *fs.PathError
			if errors.As(err, &fileError) {
				fail(500, "Could not save transform configuration")
				return
			}
			fail(400, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	switch path {
	case "/mode":
		if allowMethods(w, r, "GET") {
			apiJSON(w, r, 200, map[string]string{"mode": t.mode(r)})
		}
		return
	case "":
		if r.Method == "GET" {
			rules := t.engine.List()
			if !edit {
				for i := range rules {
					rules[i].Destination = ""
				}
			}
			if rules == nil {
				rules = []transforms.Rule{}
			}
			apiJSON(w, r, 200, rules)
			return
		}
		if !edit {
			fail(403, "transform definitions are read-only")
			return
		}
		if !allowMethods(w, r, "POST", "PUT") {
			return
		}
		var rule transforms.Rule
		if transformBody(w, r, &rule) {
			if r.Method == http.MethodPost {
				err := t.engine.Create(rule)
				if errors.Is(err, transforms.ErrRuleExists) {
					fail(409, "A transform already uses this ID")
					return
				}
				mutation(err)
			} else {
				mutation(t.engine.Save(rule))
			}
		}
		return
	case "/results":
		if !allowMethods(w, r, "GET") {
			return
		}
		t.mu.Lock()
		results := slices.Clone(t.results)
		t.mu.Unlock()
		slices.Reverse(results)
		apiJSON(w, r, 200, results)
		return
	case "/preview":
		if !allowMethods(w, r, "POST") {
			return
		}
		var input struct {
			Rule transforms.Rule `json:"rule"`
			Body json.RawMessage `json:"body"`
		}
		if !transformBody(w, r, &input) {
			return
		}
		if !edit {
			var ok bool
			input.Rule, ok = saved(input.Rule.ID)
			if !ok {
				return
			}
		}
		if len(input.Body) == 0 {
			fail(400, "body is required")
			return
		}
		out, err := t.engine.Run(r.Context(), input.Rule, input.Body)
		if err != nil {
			fail(422, err.Error())
			return
		}
		apiJSON(w, r, 200, json.RawMessage(out))
		return
	}
	id, action, hasAction := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	if !hasAction {
		if !edit {
			fail(403, "transform definitions are read-only")
			return
		}
		if allowMethods(w, r, "DELETE") {
			mutation(t.engine.Delete(id))
		}
		return
	}
	switch action {
	case "select":
		if !allowMethods(w, r, "POST") {
			return
		}
		var selection struct {
			Active *bool `json:"active"`
		}
		if !transformBody(w, r, &selection) {
			return
		}
		if selection.Active == nil {
			fail(400, "active is required")
			return
		}
		mutation(t.engine.Select(id, *selection.Active))
	case "send":
		if !edit {
			fail(403, "manual delivery requires edit mode")
			return
		}
		if !allowMethods(w, r, "POST") {
			return
		}
		rule, ok := saved(id)
		if !ok {
			return
		}
		var input struct {
			Body json.RawMessage `json:"body"`
		}
		if !transformBody(w, r, &input) {
			return
		}
		if len(input.Body) == 0 {
			fail(400, "body is required")
			return
		}
		status, err := t.engine.Send(r.Context(), rule, input.Body)
		if err != nil && status == 0 {
			fail(422, err.Error())
			return
		}
		apiJSON(w, r, 200, map[string]int{"status": status})
	default:
		http.NotFound(w, r)
	}
}
