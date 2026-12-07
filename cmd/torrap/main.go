// SPDX-License-Identifier: AGPL-3.0-or-later

// Command torrap runs a tiny HTTP request-echo server with a live web UI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BonfireTrunk/torrap"
)

// version is overridden at build time: -ldflags "-X main.version=v1.2.3".
var version = "dev"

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

func envBool(key string) bool {
	b, _ := strconv.ParseBool(os.Getenv(key))
	return b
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
	fs := flag.NewFlagSet("torrap", flag.ContinueOnError)
	var (
		addr      = fs.String("addr", envOr("TORRAP_ADDR", ":8080"), "listen address [TORRAP_ADDR]")
		maxBody   = fs.String("max-body", envOr("TORRAP_MAX_BODY", "1MiB"), "max captured body size, e.g. 512KiB, 1MiB [TORRAP_MAX_BODY]")
		history   = fs.Int("history", atoiOr(os.Getenv("TORRAP_HISTORY"), torrap.DefaultHistory), "requests kept in memory; negative disables [TORRAP_HISTORY]")
		uiPrefix  = fs.String("ui-prefix", envOr("TORRAP_UI_PREFIX", torrap.DefaultUIPrefix), "URL prefix for the UI and API [TORRAP_UI_PREFIX]")
		noUI      = fs.Bool("no-ui", envBool("TORRAP_NO_UI"), "disable the web UI and API [TORRAP_NO_UI]")
		quiet     = fs.Bool("quiet", envBool("TORRAP_QUIET"), "do not log requests [TORRAP_QUIET]")
		logFormat = fs.String("log-format", envOr("TORRAP_LOG_FORMAT", "text"), "log format: text or json [TORRAP_LOG_FORMAT]")
		showVer   = fs.Bool("version", false, "print version and exit")
	)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVer {
		fmt.Println("torrap", version)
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

	t, err := newTorrap(torrap.Options{
		UIPrefix:     *uiPrefix,
		DisableUI:    *noUI,
		MaxBodyBytes: size,
		History:      *history,
		Logger:       logger,
	})
	if err != nil {
		return fmt.Errorf("-ui-prefix: %v", err)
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
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler:           t,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: SSE streams are long-lived and _delay may take up
		// to 30s. The stream handler also clears per-connection deadlines.
		MaxHeaderBytes: 1 << 20,
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	fmt.Fprintf(os.Stderr, "torrap %s listening on %s\n", version, ln.Addr())
	if !*noUI {
		fmt.Fprintf(os.Stderr, "  UI:   http://%s%s/\n", displayAddr(ln.Addr()), t.UIPrefix())
	}
	fmt.Fprintf(os.Stderr, "  Echo: curl http://%s/hello?x=1\n", displayAddr(ln.Addr()))

	select {
	case err := <-errc:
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

// newTorrap turns torrap.New's panic on an invalid UI prefix into an error.
func newTorrap(o torrap.Options) (t *torrap.Torrap, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return torrap.New(o), nil
}

func atoiOr(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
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
