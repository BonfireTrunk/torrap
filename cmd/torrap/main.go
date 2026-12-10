// SPDX-License-Identifier: AGPL-3.0-or-later

// Command torrap runs a tiny HTTP request-echo server with a live web UI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BonfireTrunk/torrap"
)

// version is overridden at build time: -ldflags "-X main.version=1.2.3".
var version = "dev"

func buildVersion() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "torrap:", err)
		os.Exit(1)
	}
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// envBool reads a boolean variable; unset or empty means false. An unparsable value is an
// error rather than false, so a typo such as TORRAP_NO_UI=yes cannot leave the UI exposed.
func envBool(key string) (bool, error) {
	v := os.Getenv(key)
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: invalid boolean %q (want true or false)", key, v)
	}
	return b, nil
}

// envStrictBool reads a transform capability setting. It distinguishes an
// absent variable from an explicitly empty one, because an empty setting can
// otherwise quietly change the security posture of a deployment.
func envStrictBool(key string, def bool) (bool, error) {
	v, ok := os.LookupEnv(key)
	if !ok {
		return def, nil
	}
	switch v {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("%s: want true or false", key)
	}
}

type transformSettings struct {
	enabled  bool
	editable bool
	dir      string
	hosted   bool
}

func loadTransformSettings() (transformSettings, error) {
	hostedDir, hosted := os.LookupEnv("TORRAP_HOSTED_DIR")
	enabled, err := envStrictBool("TORRAP_TRANSFORMS_ENABLED", !hosted)
	if err != nil {
		return transformSettings{}, err
	}
	editable, err := envStrictBool("TORRAP_TRANSFORMS_EDITABLE", !hosted)
	if err != nil {
		return transformSettings{}, err
	}
	if hosted {
		if hostedDir == "" {
			return transformSettings{}, fmt.Errorf("TORRAP_HOSTED_DIR: must not be empty")
		}
		if _, explicitlySet := os.LookupEnv("TORRAP_TRANSFORMS_EDITABLE"); explicitlySet && editable {
			return transformSettings{}, fmt.Errorf("TORRAP_TRANSFORMS_EDITABLE: cannot be true in hosted mode")
		}
		return transformSettings{enabled: enabled, dir: hostedDir, hosted: true}, nil
	}
	if !enabled {
		editable = false
	}
	return transformSettings{
		enabled:  enabled,
		editable: editable,
		dir:      envOr("TORRAP_TRANSFORMS_DIR", "./transforms"),
	}, nil
}

// envInt reads an integer variable; unset or empty means def.
func envInt(key string, def int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid integer %q", key, v)
	}
	return n, nil
}

// parseSize parses a byte count with an optional suffix: B, KB/KiB, MB/MiB, GB/GiB
// (all binary multiples, case-insensitive; "k", "m", "g" also accepted).
func parseSize(s string) (int64, error) {
	orig := s
	s = strings.TrimSpace(strings.ToLower(s))
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{
		{"kib", 1 << 10}, {"mib", 1 << 20}, {"gib", 1 << 30},
		{"kb", 1 << 10}, {"mb", 1 << 20}, {"gb", 1 << 30},
		{"k", 1 << 10}, {"m", 1 << 20}, {"g", 1 << 30}, {"b", 1},
	} {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			s, mult = strings.TrimSpace(num), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid size %q", orig)
	}
	return n * mult, nil
}

func run(args []string) error {
	envHistory, err := envInt("TORRAP_HISTORY", torrap.DefaultHistory)
	if err != nil {
		return err
	}
	envNoUI, err := envBool("TORRAP_NO_UI")
	if err != nil {
		return err
	}
	envQuiet, err := envBool("TORRAP_QUIET")
	if err != nil {
		return err
	}
	envShowManagementURL, err := envStrictBool("TORRAP_SHOW_MANAGEMENT_URL", false)
	if err != nil {
		return err
	}
	transformConfig, err := loadTransformSettings()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("torrap", flag.ContinueOnError)
	var (
		addr       = fs.String("addr", envOr("TORRAP_ADDR", ":8080"), "listen address [TORRAP_ADDR]")
		maxBody    = fs.String("max-body", envOr("TORRAP_MAX_BODY", "1MiB"), "max captured body size, e.g. 512KiB, 1MiB [TORRAP_MAX_BODY]")
		history    = fs.Int("history", envHistory, "requests kept in memory; negative disables [TORRAP_HISTORY]")
		uiPrefix   = fs.String("ui-prefix", envOr("TORRAP_UI_PREFIX", torrap.DefaultUIPrefix), "URL prefix for the UI and API [TORRAP_UI_PREFIX]")
		noUI       = fs.Bool("no-ui", envNoUI, "disable the web UI and API [TORRAP_NO_UI]")
		quiet      = fs.Bool("quiet", envQuiet, "do not log requests [TORRAP_QUIET]")
		logFormat  = fs.String("log-format", envOr("TORRAP_LOG_FORMAT", "text"), "log format: text or json [TORRAP_LOG_FORMAT]")
		showManage = fs.Bool("show-management-url", envShowManagementURL, "print the local transform-management URL [TORRAP_SHOW_MANAGEMENT_URL]")
		showVer    = fs.Bool("version", false, "print version and exit")
	)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if transformConfig.hosted && *showManage {
		return fmt.Errorf("-show-management-url is available only for local transforms")
	}
	if *showVer {
		fmt.Println("torrap", buildVersion())
		return nil
	}
	size, err := parseSize(*maxBody)
	if err != nil {
		return fmt.Errorf("-max-body: %w", err)
	}

	var handler slog.Handler
	switch *logFormat {
	case "text":
		handler = slog.NewTextHandler(os.Stderr, nil)
	case "json":
		handler = slog.NewJSONHandler(os.Stderr, nil)
	default:
		return fmt.Errorf("-log-format: unknown format %q (want text or json)", *logFormat)
	}
	if *quiet {
		handler = slog.DiscardHandler
	}
	logger := slog.New(handler)

	var transforms *torrap.Transforms
	if transformConfig.enabled && !transformConfig.hosted {
		transforms, err = torrap.OpenTransforms(transformConfig.dir, transformConfig.editable)
		if err != nil {
			return fmt.Errorf("open transforms: %w", err)
		}
		defer transforms.Close()
	}

	var serverHandler http.Handler
	var t *torrap.Torrap
	var hosted *torrap.HostedTransforms
	if transformConfig.hosted {
		hosted, err = torrap.OpenHostedTransformsWithOptions(transformConfig.dir, transformConfig.enabled, torrap.HostedOptions{
			DisableUI:    *noUI,
			MaxBodyBytes: size,
			History:      *history,
			Logger:       logger,
		})
		if err != nil {
			return fmt.Errorf("open hosted transforms: %w", err)
		}
		defer hosted.Close()
		serverHandler = hosted
	} else {
		t, err = newTorrap(torrap.Options{
			UIPrefix:     *uiPrefix,
			DisableUI:    *noUI,
			MaxBodyBytes: size,
			History:      *history,
			Logger:       logger,
			Transforms:   transforms,
		})
		if err != nil {
			return fmt.Errorf("-ui-prefix: %v", err)
		}
		serverHandler = t
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		// Request contexts end when a signal arrives, so long-lived SSE
		// streams and delayed echoes finish promptly during shutdown.
		BaseContext:                  func(net.Listener) context.Context { return ctx },
		Handler:                      serverHandler,
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            10 * time.Second,
		ReadTimeout:                  60 * time.Second,
		// Echo responses and apiStream set their own write deadlines, so a
		// slow body plus _delay or a long-lived stream is not cut off.
		WriteTimeout:   60 * time.Second,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	var capturePaths []string
	if transformConfig.hosted {
		for _, endpoint := range hosted.URLs() {
			capturePaths = append(capturePaths, endpoint.CapturePath)
		}
	}
	startupUIPrefix := ""
	managementToken := ""
	if t != nil {
		startupUIPrefix = t.UIPrefix()
	}
	if transforms != nil {
		managementToken = transforms.ManagementToken()
	}
	printStartup(os.Stderr, buildVersion(), displayAddr(ln.Addr()), transformConfig, *noUI, startupUIPrefix, managementToken, capturePaths, *showManage)

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	stop()
	fmt.Fprintln(os.Stderr, "shutting down...")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		_ = srv.Close() // open SSE streams or slow requests: force close
	}
	return nil
}

func printStartup(out io.Writer, releaseVersion, address string, config transformSettings, noUI bool, uiPrefix, managementToken string, capturePaths []string, showManagementURL bool) {
	fmt.Fprintf(out, "torrap %s listening on %s\n", releaseVersion, address)
	if config.hosted {
		for _, capturePath := range capturePaths {
			fmt.Fprintf(out, "  Capture: http://%s%s\n", address, capturePath)
		}
		return
	}
	if !noUI {
		fmt.Fprintf(out, "  UI:   http://%s%s/\n", address, uiPrefix)
		if managementToken != "" && showManagementURL {
			fmt.Fprintf(out, "  Manage: http://%s%s/#manage=%s\n", address, uiPrefix, managementToken)
		}
	}
	fmt.Fprintf(out, "  Echo: curl http://%s/hello?x=1\n", address)
}

// newTorrap turns torrap.New's panic on an invalid UI prefix into an error.
func newTorrap(o torrap.Options) (t *torrap.Torrap, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return torrap.New(o), nil
}

// displayAddr turns a listener address into something clickable.
func displayAddr(a net.Addr) string {
	host, port, err := net.SplitHostPort(a.String())
	if err != nil {
		return a.String()
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}
