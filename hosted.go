// SPDX-License-Identifier: AGPL-3.0-or-later

package torrap

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// HostedTransforms serves operator-provisioned capture endpoints. Each endpoint
// has independent captured history and transform selection. A management key is
// only accepted below /v and never reaches a capture handler.
type HostedTransforms struct {
	byID  map[string]*hostedEndpoint
	byKey map[string]*hostedEndpoint
}

// HostedURL reports a provisioned endpoint. ManagementPath is a capability URL
// path and must only be shown through an operator-controlled channel.
type HostedURL struct {
	CapturePath    string
	ManagementPath string
}

// HostedOptions applies normal Torrap server settings to every provisioned
// endpoint. Hosted endpoints always serve unsafe raw media as downloads.
type HostedOptions struct {
	DisableUI    bool
	MaxBodyBytes int64
	History      int
	Limits       Limits
	Logger       *slog.Logger
}

type hostedManifest struct {
	Endpoints []hostedManifestEndpoint `json:"endpoints"`
}

// hostedManifestEndpoint belongs in an operator-owned hosted.json file. The
// transform and preset directories are relative to that file. A preset is
// copied once into the endpoint's absent transforms directory so each endpoint
// retains independent selections while sharing a trusted catalog source.
type hostedManifestEndpoint struct {
	ID            string `json:"id"`
	ManagementKey string `json:"management_key"`
	TransformsDir string `json:"transforms_dir"`
	PresetDir     string `json:"preset_dir,omitempty"`
}

type hostedEndpoint struct {
	key         string
	capturePath string
	torrap      *Torrap
	transforms  *Transforms
}

// OpenHostedTransforms loads dir/hosted.json with default Torrap limits. A
// capture endpoint is /b/{id}/ and its management UI is /v/{key}/. When
// enabled is false, capture and UI still work but transforms are unavailable.
func OpenHostedTransforms(dir string, enabled bool) (*HostedTransforms, error) {
	return OpenHostedTransformsWithOptions(dir, enabled, HostedOptions{})
}

// OpenHostedTransformsWithOptions loads hosted endpoints with the supplied
// shared server settings. The command uses it to keep CLI limits consistent
// across all operator-provisioned endpoints.
func OpenHostedTransformsWithOptions(dir string, enabled bool, options HostedOptions) (*HostedTransforms, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve hosted directory: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve hosted directory: %w", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "hosted.json"))
	if err != nil {
		return nil, fmt.Errorf("read hosted manifest: %w", err)
	}
	var manifest hostedManifest
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode hosted manifest: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("hosted manifest has trailing JSON values")
	}
	if len(manifest.Endpoints) == 0 {
		return nil, fmt.Errorf("hosted manifest has no endpoints")
	}

	h := &HostedTransforms{byID: make(map[string]*hostedEndpoint, len(manifest.Endpoints)), byKey: make(map[string]*hostedEndpoint, len(manifest.Endpoints))}
	fail := func(err error) (*HostedTransforms, error) {
		h.Close()
		return nil, err
	}
	var transformDirs []string
	for _, entry := range manifest.Endpoints {
		if !safeHostedSegment(entry.ID) {
			return fail(fmt.Errorf("hosted manifest has invalid endpoint id"))
		}
		if !safeHostedKey(entry.ManagementKey) {
			return fail(fmt.Errorf("hosted manifest has invalid management key"))
		}
		if h.byID[entry.ID] != nil || h.byKey[entry.ManagementKey] != nil {
			return fail(fmt.Errorf("hosted manifest has duplicate endpoint id or management key"))
		}
		transformDir, err := hostedPath(root, entry.TransformsDir, filepath.Join("endpoints", entry.ID, "transforms"))
		if err != nil {
			return fail(fmt.Errorf("hosted endpoint %q transforms directory: %w", entry.ID, err))
		}
		for _, previous := range transformDirs {
			if pathsOverlap(previous, transformDir) {
				return fail(fmt.Errorf("hosted endpoints must use distinct transforms directories"))
			}
		}
		transformDirs = append(transformDirs, transformDir)
		if enabled && entry.PresetDir != "" {
			presetDir, err := hostedPath(root, entry.PresetDir, "")
			if err != nil {
				return fail(fmt.Errorf("hosted endpoint %q preset directory: %w", entry.ID, err))
			}
			if err := copyPresetIfAbsent(presetDir, transformDir); err != nil {
				return fail(fmt.Errorf("hosted endpoint %q preset: %w", entry.ID, err))
			}
		}
		var transformWorkspace *Transforms
		if enabled {
			transformWorkspace, err = OpenTransforms(transformDir, false)
			if err != nil {
				return fail(fmt.Errorf("open hosted endpoint %q transforms: %w", entry.ID, err))
			}
		}
		limits := options.Limits
		limits.DisableRawHTML = true
		endpoint := &hostedEndpoint{key: entry.ManagementKey, capturePath: "/b/" + entry.ID, transforms: transformWorkspace}
		endpoint.torrap = New(Options{SendURL: "../../b/" + entry.ID + "/", DisableUI: options.DisableUI, MaxBodyBytes: options.MaxBodyBytes, History: options.History, Limits: limits, Logger: options.Logger, Transforms: transformWorkspace})
		h.byID[entry.ID] = endpoint
		h.byKey[entry.ManagementKey] = endpoint
	}
	return h, nil
}

// ServeHTTP routes only provisioned capture and management URLs. Unknown IDs
// and keys receive the same 404 response. The public capture handler never
// observes a management key.
func (h *HostedTransforms) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if id, ok := hostedCaptureRoute(r.URL.Path); ok {
		if endpoint := h.byID[id]; endpoint != nil && hostedPathMatch(r.URL.Path, endpoint.capturePath) {
			http.StripPrefix(endpoint.capturePath, endpoint.torrap.CaptureHandler()).ServeHTTP(w, r)
			return
		}
	}
	if key, ok := hostedViewRoute(r.URL.Path); ok {
		if endpoint := h.byKey[key]; endpoint != nil && subtle.ConstantTimeCompare([]byte(endpoint.key), []byte(key)) == 1 {
			if !endpoint.torrap.ui {
				http.NotFound(w, r)
				return
			}
			viewPath := "/v/" + key
			if r.URL.Path == viewPath {
				setUIHeaders(w.Header())
				w.Header().Set("Cache-Control", "no-store")
				redirectRelative(w, r, key+"/")
				return
			}
			if !hostedPathMatch(r.URL.Path, viewPath) {
				http.NotFound(w, r)
				return
			}
			r = withTransformManagement(r)
			http.StripPrefix(viewPath, endpoint.torrap.UIHandler()).ServeHTTP(w, r)
			return
		}
	}
	http.NotFound(w, r)
}

// Close releases all transform workers. It is safe after partial construction.
func (h *HostedTransforms) Close() {
	if h == nil {
		return
	}
	for _, endpoint := range h.byID {
		if endpoint.transforms != nil {
			endpoint.transforms.Close()
		}
	}
}

// URLs returns the capture and management paths for provisioned endpoints in
// stable capture-path order. It is for the operator's startup output.
func (h *HostedTransforms) URLs() []HostedURL {
	urls := make([]HostedURL, 0, len(h.byID))
	for _, endpoint := range h.byID {
		urls = append(urls, HostedURL{CapturePath: endpoint.capturePath + "/", ManagementPath: "/v/" + endpoint.key + "/"})
	}
	sort.Slice(urls, func(i, j int) bool { return urls[i].CapturePath < urls[j].CapturePath })
	return urls
}

func hostedCaptureRoute(path string) (string, bool) {
	if !strings.HasPrefix(path, "/b/") {
		return "", false
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(path, "/b/"), "/")
	return id, safeHostedSegment(id)
}

func hostedViewRoute(path string) (string, bool) {
	if !strings.HasPrefix(path, "/v/") {
		return "", false
	}
	key, _, _ := strings.Cut(strings.TrimPrefix(path, "/v/"), "/")
	return key, safeHostedKey(key)
}

func hostedPathMatch(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func safeHostedSegment(v string) bool {
	if v == "" || len(v) > 64 {
		return false
	}
	for _, c := range v {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func safeHostedKey(v string) bool {
	return len(v) >= 26 && len(v) <= 256 && safeHostedSegment(v)
}

func hostedPath(root, value, defaultValue string) (string, error) {
	if value == "" {
		value = defaultValue
	}
	if value == "" || filepath.IsAbs(value) {
		return "", fmt.Errorf("must be a relative path")
	}
	p := filepath.Clean(filepath.Join(root, value))
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("must stay under hosted directory")
	}
	if err := rejectSymlinkComponents(root, p); err != nil {
		return "", err
	}
	return p, nil
}

func copyPresetIfAbsent(source, destination string) error {
	if pathsOverlap(source, destination) {
		return fmt.Errorf("source and destination overlap")
	}
	if _, err := os.Stat(destination); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("is not a directory")
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(filepath.Dir(destination), ".preset-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(temp) }()
	if err := copyPreset(source, temp); err != nil {
		return err
	}
	return os.Rename(temp, destination)
}

func copyPreset(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, rel)
		if entry.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("preset contains symbolic link %q", rel)
		}
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("preset contains unsupported file %q", rel)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}

func pathsOverlap(a, b string) bool {
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func rejectSymlinkComponents(root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return err
	}
	current := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("must not contain symbolic links")
		}
	}
	return nil
}
