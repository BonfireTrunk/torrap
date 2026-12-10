// SPDX-License-Identifier: AGPL-3.0-or-later

// Package transforms loads and runs locally configured JSON transforms.
package transforms

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	indexName       = "index.json"
	maxScriptBytes  = 64 << 10
	maxInputBytes   = 2 << 20
	maxOutputBytes  = 1 << 20
	transformWindow = 2 * time.Second
	maxDeliveryHops = 4
)

var (
	errOutputTooLarge = errors.New("transform output exceeds 1 MiB")
	// ErrRuleExists reports an attempt to create an existing transform ID.
	ErrRuleExists  = errors.New("transform already exists")
	processSlots   = make(chan struct{}, 8)
	deliveryMarker = "torrap-" + randomSuffix()
)

// Rule defines one JSON transformation and the endpoint that receives its output.
// Script holds JavaScript source in memory. On disk, index.json instead holds the
// relative filename of the corresponding JavaScript file.
type Rule struct {
	ID          string `json:"id"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	Script      string `json:"script"`
	Destination string `json:"destination"`
	Regex       bool   `json:"regex"`
	Active      bool   `json:"active"`
}

type savedIndex struct {
	Rules []Rule `json:"rules"`
}

type compiledRule struct {
	Rule
	pattern *regexp.Regexp
	file    string
}

// Engine owns a snapshot of a directory of transform definitions.
type Engine struct {
	dir string

	mu     sync.RWMutex
	root   *os.Root
	rules  []compiledRule
	run    chan struct{}
	client *http.Client
	closed bool
}

// IsOwnDelivery reports whether any marker in value was added by this Torrap
// process. It is intended only to prevent delivery loops.
func IsOwnDelivery(value string) bool {
	for _, marker := range deliveryMarkers(value) {
		if subtle.ConstantTimeCompare([]byte(marker), []byte(deliveryMarker)) == 1 {
			return true
		}
	}
	return false
}

// NextDeliveryHeader appends this process's marker to valid inbound delivery
// markers. It rejects a chain that already returned here, repeats a marker, or
// reached the hop limit. Invalid inbound values are not propagated.
func NextDeliveryHeader(value string) (string, bool) {
	markers := deliveryMarkers(value)
	if len(markers) >= maxDeliveryHops {
		return "", false
	}
	seen := make(map[string]struct{}, len(markers)+1)
	for _, marker := range markers {
		if _, exists := seen[marker]; exists {
			return "", false
		}
		seen[marker] = struct{}{}
		if subtle.ConstantTimeCompare([]byte(marker), []byte(deliveryMarker)) == 1 {
			return "", false
		}
	}
	markers = append(markers, deliveryMarker)
	return strings.Join(markers, ","), true
}

func deliveryMarkers(value string) []string {
	markers := make([]string, 0, maxDeliveryHops)
	for value := range strings.SplitSeq(value, ",") {
		marker := strings.TrimSpace(value)
		if validDeliveryMarker(marker) {
			markers = append(markers, marker)
			if len(markers) == maxDeliveryHops {
				break
			}
		}
	}
	return markers
}

func validDeliveryMarker(marker string) bool {
	if len(marker) != len("torrap-")+16 || !strings.HasPrefix(marker, "torrap-") {
		return false
	}
	for _, r := range marker[len("torrap-"):] {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// Open loads transform definitions from dir. A missing directory represents an
// empty configuration and is created only when a rule is first saved.
func Open(dir string) (*Engine, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("transform directory is empty")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve transform directory: %w", err)
	}
	e := &Engine{
		dir: absDir,
		run: make(chan struct{}, 4),
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Timeout:       5 * time.Second,
		},
	}
	if err := e.load(); err != nil {
		_ = e.Close()
		return nil, err
	}
	return e, nil
}

// Close releases the transform directory handle. It is safe to call repeatedly.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	if e.root == nil {
		return nil
	}
	err := e.root.Close()
	e.root = nil
	return err
}

// List returns the rules in their configured order, with their JavaScript source.
func (e *Engine) List() []Rule {
	e.mu.RLock()
	defer e.mu.RUnlock()
	rules := make([]Rule, len(e.rules))
	for i, rule := range e.rules {
		rules[i] = rule.Rule
	}
	return rules
}

// Save creates or replaces a rule and its script.
func (e *Engine) Save(rule Rule) error {
	return e.save(rule, false)
}

// Create saves rule only when its ID does not already exist.
func (e *Engine) Create(rule Rule) error {
	return e.save(rule, true)
}

func (e *Engine) save(rule Rule, createOnly bool) error {
	if err := validateRule(rule); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("transform engine is closed")
	}
	if err := e.ensureRoot(); err != nil {
		return err
	}

	position := -1
	for i, existing := range e.rules {
		if existing.ID == rule.ID {
			position = i
			break
		}
	}
	if createOnly && position >= 0 {
		return ErrRuleExists
	}

	file := ""
	writeScript := false
	writeIndex := true
	newFile := position < 0
	if position < 0 {
		var err error
		file, err = e.newScriptFile(rule.ID)
		if err != nil {
			return err
		}
		writeScript = true
	} else {
		existing := e.rules[position]
		file = existing.file
		writeScript = rule.Script != existing.Script
		writeIndex = !sameRuleMetadata(rule, existing.Rule)
		if writeScript && writeIndex {
			file = path.Join(path.Dir(existing.file), scriptFilename(rule.ID))
			newFile = true
		}
	}
	if writeScript {
		if err := e.writeAtomic(file, []byte(rule.Script)); err != nil {
			return err
		}
	}
	updated := compiledRule{Rule: rule, file: file}
	if rule.Regex {
		updated.pattern, _ = regexp.Compile(rule.Path)
	}
	rules := slices.Clone(e.rules)
	if position >= 0 {
		rules[position] = updated
	} else {
		rules = append(rules, updated)
	}
	if writeIndex {
		if err := e.writeIndex(rules); err != nil {
			if newFile {
				_ = e.root.Remove(file)
			}
			return err
		}
	}
	e.rules = rules
	return nil
}

// Delete removes a rule from index.json. It preserves its script file because
// an index may refer to a source file managed outside Torrap.
func (e *Engine) Delete(id string) error {
	if !validID(id) {
		return fmt.Errorf("invalid transform ID")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("transform engine is closed")
	}
	if err := e.ensureRoot(); err != nil {
		return err
	}
	position := -1
	for i, rule := range e.rules {
		if rule.ID == id {
			position = i
			break
		}
	}
	if position < 0 {
		return errors.New("transform not found")
	}
	rules := make([]compiledRule, 0, len(e.rules)-1)
	rules = append(rules, e.rules[:position]...)
	rules = append(rules, e.rules[position+1:]...)
	if err := e.writeIndex(rules); err != nil {
		return err
	}
	e.rules = rules
	return nil
}

// Select changes only whether an existing rule runs automatically. It cannot
// modify its path, destination, or JavaScript source.
func (e *Engine) Select(id string, active bool) error {
	if !validID(id) {
		return fmt.Errorf("invalid transform ID")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("transform engine is closed")
	}
	if err := e.ensureRoot(); err != nil {
		return err
	}
	position := -1
	for i, rule := range e.rules {
		if rule.ID == id {
			position = i
			break
		}
	}
	if position < 0 {
		return errors.New("transform not found")
	}
	rules := slices.Clone(e.rules)
	if active {
		if _, err := parseDestination(rules[position].Destination); err != nil {
			return err
		}
	}
	rules[position].Active = active
	if err := e.writeIndex(rules); err != nil {
		return err
	}
	e.rules = rules
	return nil
}

// Match returns the first active rule that matches method and path.
func (e *Engine) Match(method, path string) (Rule, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, rule := range e.rules {
		if !rule.Active || (rule.Method != "*" && rule.Method != method) {
			continue
		}
		if rule.Regex && rule.pattern.MatchString(path) || !rule.Regex && rule.Path == path {
			return rule.Rule, true
		}
	}
	return Rule{}, false
}

// Run executes rule's transform(body) function with a JSON input body.
func (e *Engine) Run(ctx context.Context, rule Rule, body []byte) ([]byte, error) {
	e.mu.RLock()
	closed := e.closed
	e.mu.RUnlock()
	if closed {
		return nil, errors.New("transform engine is closed")
	}
	if len(rule.Script) == 0 || len(rule.Script) > maxScriptBytes {
		return nil, errors.New("invalid transform script")
	}
	if len(body) > maxInputBytes {
		return nil, errors.New("transform input exceeds 2 MiB")
	}
	if !json.Valid(body) {
		return nil, errors.New("transform input is not valid JSON")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case e.run <- struct{}{}:
		defer func() { <-e.run }()
	default:
		return nil, errors.New("transform runners are busy")
	}
	select {
	case processSlots <- struct{}{}:
		defer func() { <-processSlots }()
	default:
		return nil, errors.New("transform runners are busy")
	}

	ctx, cancel := context.WithTimeout(ctx, transformWindow)
	defer cancel()
	// The wrapper keeps the input and output protocol stable for every rule.
	// It is a short-lived file so user source is absent from the process list and
	// large scripts remain portable to Windows command-line limits.
	source := rule.Script + "\nconst __torrapInput = await Bun.stdin.json();\n" +
		"const __torrapOutput = await transform(__torrapInput);\n" +
		"const __torrapJSON = JSON.stringify(__torrapOutput);\n" +
		"if (__torrapJSON === undefined) throw new TypeError('transform returned undefined');\n" +
		"process.stdout.write(__torrapJSON);\n"
	runner, err := os.CreateTemp("", "torrap-transform-*.js")
	if err != nil {
		return nil, errors.New("create transform runner")
	}
	runnerPath := runner.Name()
	defer os.Remove(runnerPath)
	if _, err := runner.WriteString(source); err != nil {
		_ = runner.Close()
		return nil, errors.New("write transform runner")
	}
	if err := runner.Close(); err != nil {
		return nil, errors.New("close transform runner")
	}
	cmd := exec.CommandContext(ctx, "bun", "--no-install", runnerPath)
	cmd.WaitDelay = 100 * time.Millisecond
	cmd.Stdin = bytes.NewReader(body)
	var stderr limitedBuffer
	stderr.limit = 8 << 10
	cmd.Stderr = &stderr
	var stdout limitedBuffer
	stdout.limit = maxOutputBytes
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		if stdout.exceeded {
			return nil, errOutputTooLarge
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("transform timed out")
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return nil, errors.New("Bun executable was not found")
		}
		return nil, errors.New("transform failed")
	}
	out := stdout.Bytes()
	if !json.Valid(out) {
		return nil, errors.New("transform did not return JSON")
	}
	return slices.Clone(out), nil
}

// Send transforms body, then delivers it as JSON to the rule's destination.
// Redirects are returned to the caller instead of being followed.
func (e *Engine) Send(ctx context.Context, rule Rule, body []byte) (int, error) {
	return e.SendWithDeliveryHeader(ctx, rule, body, deliveryMarker)
}

// SendWithDeliveryHeader transforms body and delivers it with a prepared
// delivery chain. The caller must derive the chain with [NextDeliveryHeader].
func (e *Engine) SendWithDeliveryHeader(ctx context.Context, rule Rule, body []byte, deliveryHeader string) (int, error) {
	destination, err := parseDestination(rule.Destination)
	if err != nil {
		return 0, err
	}
	out, err := e.Run(ctx, rule, body)
	if err != nil {
		return 0, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, destination.String(), bytes.NewReader(out))
	if err != nil {
		return 0, errors.New("create transform delivery")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Torrap-Delivery", deliveryHeader)
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, errors.New("transform delivery failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}

func (e *Engine) load() error {
	info, err := os.Stat(e.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat transform directory: %w", err)
	}
	if !info.IsDir() {
		return errors.New("transform directory is not a directory")
	}
	if err := e.ensureRoot(); err != nil {
		return err
	}
	data, err := e.root.ReadFile(indexName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read transform index: %w", err)
	}
	var index savedIndex
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&index); err != nil || decoder.Decode(new(any)) != io.EOF || index.Rules == nil {
		return errors.New("invalid transform index")
	}
	seen := make(map[string]struct{}, len(index.Rules))
	scripts := make(map[string]struct{}, len(index.Rules))
	rules := make([]compiledRule, 0, len(index.Rules))
	for _, stored := range index.Rules {
		if !validID(stored.ID) || !validScriptFile(stored.Script) {
			return errors.New("invalid transform index")
		}
		if _, exists := seen[stored.ID]; exists {
			return errors.New("invalid transform index")
		}
		if _, exists := scripts[stored.Script]; exists {
			return errors.New("invalid transform index")
		}
		seen[stored.ID] = struct{}{}
		scripts[stored.Script] = struct{}{}
		script, err := e.root.ReadFile(stored.Script)
		if err != nil || len(script) > maxScriptBytes {
			return errors.New("invalid transform script")
		}
		rule := stored
		rule.Script = string(script)
		if err := validateRule(rule); err != nil {
			return errors.New("invalid transform index")
		}
		compiled := compiledRule{Rule: rule, file: stored.Script}
		if rule.Regex {
			compiled.pattern, _ = regexp.Compile(rule.Path)
		}
		rules = append(rules, compiled)
	}
	e.rules = rules
	return nil
}

func (e *Engine) ensureRoot() error {
	if e.root != nil {
		return nil
	}
	if err := os.MkdirAll(e.dir, 0700); err != nil {
		return fmt.Errorf("create transform directory: %w", err)
	}
	root, err := os.OpenRoot(e.dir)
	if err != nil {
		return fmt.Errorf("open transform directory: %w", err)
	}
	e.root = root
	return nil
}

func (e *Engine) writeIndex(rules []compiledRule) error {
	index := savedIndex{Rules: make([]Rule, len(rules))}
	for i, rule := range rules {
		index.Rules[i] = rule.Rule
		index.Rules[i].Script = rule.file
	}
	data, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return fmt.Errorf("encode transform index: %w", err)
	}
	data = append(data, '\n')
	return e.writeAtomic(indexName, data)
}

func (e *Engine) writeAtomic(name string, data []byte) error {
	temp := path.Join(path.Dir(name), "."+path.Base(name)+"."+randomSuffix())
	f, err := e.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("create transform file: %w", err)
	}
	defer func() { _ = e.root.Remove(temp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write transform file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync transform file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close transform file: %w", err)
	}
	if err := e.root.Rename(temp, name); err != nil {
		return fmt.Errorf("replace transform file: %w", err)
	}
	return nil
}

func validateRule(rule Rule) error {
	if !validID(rule.ID) {
		return errors.New("invalid transform ID")
	}
	if rule.Method == "" || strings.ContainsAny(rule.Method, " \t\r\n") {
		return errors.New("invalid transform method")
	}
	if rule.Path == "" {
		return errors.New("transform path is empty")
	}
	if rule.Regex {
		if _, err := regexp.Compile(rule.Path); err != nil {
			return errors.New("invalid transform path pattern")
		}
	} else if !strings.HasPrefix(rule.Path, "/") {
		return errors.New("transform path must start with /")
	}
	if len(rule.Script) == 0 || len(rule.Script) > maxScriptBytes {
		return errors.New("invalid transform script")
	}
	if rule.Active || rule.Destination != "" {
		if _, err := parseDestination(rule.Destination); err != nil {
			return err
		}
	}
	return nil
}

func parseDestination(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("transform destination is empty")
	}
	destination, err := url.Parse(raw)
	if err != nil || destination.Scheme != "http" && destination.Scheme != "https" || destination.Host == "" || destination.User != nil || destination.Fragment != "" {
		return nil, errors.New("invalid transform destination")
	}
	return destination, nil
}

func validID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return id != "mode" && id != "preview" && id != "results"
}

func validScriptFile(name string) bool {
	if name == "" || strings.ContainsRune(name, '\\') || !fs.ValidPath(name) || !filepath.IsLocal(filepath.FromSlash(name)) || !strings.HasSuffix(name, ".js") {
		return false
	}
	return !strings.HasPrefix(path.Base(name), ".")
}

func scriptFilename(id string) string {
	return id + "." + randomSuffix() + ".js"
}

func (e *Engine) newScriptFile(id string) (string, error) {
	name := id + ".js"
	_, err := e.root.Stat(name)
	if errors.Is(err, os.ErrNotExist) {
		return name, nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect transform script: %w", err)
	}
	return scriptFilename(id), nil
}

func sameRuleMetadata(a, b Rule) bool {
	return a.ID == b.ID && a.Method == b.Method && a.Path == b.Path &&
		a.Destination == b.Destination && a.Regex == b.Regex && a.Active == b.Active
}

func randomSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

type limitedBuffer struct {
	data     []byte
	limit    int
	exceeded bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - len(b.data)
	if remaining <= 0 {
		b.exceeded = true
		return 0, errOutputTooLarge
	}
	if len(p) > remaining {
		b.data = append(b.data, p[:remaining]...)
		b.exceeded = true
		return remaining, errOutputTooLarge
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte { return b.data }
