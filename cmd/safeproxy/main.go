// Command safeproxy is a credential-isolating HTTP proxy for OpenAI-compatible
// subscription and API providers.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Nikita-prog-art/safeproxy/internal/config"
	"github.com/Nikita-prog-art/safeproxy/internal/proxy"
	"github.com/Nikita-prog-art/safeproxy/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(runHealthcheck(os.Args[2:]))
	}
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	flags := flag.NewFlagSet("safeproxy", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	configPath := flags.String("config", envOr("SAFEPROXY_CONFIG", ""), "path to the YAML configuration")
	listenAddr := flags.String("listen", "", "override listen.addr")
	logLevel := flags.String("log-level", "", "override log.level (debug, info, warn, error)")
	logFormat := flags.String("log-format", "", "override log.format (text or json)")
	check := flags.Bool("check", false, "validate the configuration and exit")
	showVersion := flags.Bool("version", false, "print the build identity and exit")
	flags.Usage = func() {
		fmt.Fprintf(flags.Output(), "safeproxy %s\n\n", version.String())
		fmt.Fprintf(flags.Output(), "Usage: safeproxy [flags]\n       safeproxy healthcheck [--url URL]\n\n")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVersion {
		fmt.Println("safeproxy " + version.String())
		return 0
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "safeproxy:", err)
		return 1
	}
	if *listenAddr != "" {
		cfg.Listen.Addr = *listenAddr
	}
	if *logLevel != "" {
		cfg.Log.Level = *logLevel
	}
	if *logFormat != "" {
		cfg.Log.Format = *logFormat
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, "safeproxy:", err)
		return 1
	}

	logger := newLogger(cfg)
	handler, err := proxy.New(cfg, logger, version.Version)
	if err != nil {
		logger.Error("could not build the proxy", "error", err)
		return 1
	}
	defer handler.Close()

	if *check {
		fmt.Println("configuration ok")
		fmt.Println("listen:", cfg.Listen.Addr)
		fmt.Println("upstream proxy:", handler.ProxyMode())
		if cfg.Catalog.Enabled {
			fmt.Println("model catalogue:", cfg.Catalog.URL)
		} else {
			fmt.Println("model catalogue: disabled")
		}
		for _, line := range handler.Describe() {
			fmt.Println("upstream:", line)
		}
		for _, warning := range cfg.Warnings() {
			fmt.Println("warning:", warning)
		}
		return 0
	}

	logger.Info("starting safeproxy", "version", version.String(), "listen", cfg.Listen.Addr, "upstream_proxy", handler.ProxyMode())
	for _, line := range handler.Describe() {
		logger.Info("upstream configured", "route", line)
	}
	for _, warning := range cfg.Warnings() {
		logger.Warn(warning)
	}

	catalogCtx, stopCatalog := context.WithCancel(context.Background())
	defer stopCatalog()
	if err := handler.StartCatalog(catalogCtx); err != nil {
		logger.Warn("model metadata unavailable; /v1/models stays unenriched", "error", err)
	}

	server := &http.Server{
		Addr:              cfg.Listen.Addr,
		Handler:           handler,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout.Std(),
		IdleTimeout:       cfg.Server.IdleTimeout.Std(),
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	listener, err := net.Listen("tcp", cfg.Listen.Addr)
	if err != nil {
		logger.Error("could not listen", "addr", cfg.Listen.Addr, "error", err)
		return 1
	}
	logger.Info("listening", "addr", listener.Addr().String())

	shutdownSignal, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-shutdownSignal.Done()
		logger.Info("shutting down")
		ctx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout.Std())
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			logger.Warn("graceful shutdown did not finish", "error", err)
			_ = server.Close()
		}
	}()

	if cfg.Listen.TLSCert != "" {
		err = server.ServeTLS(listener, cfg.Listen.TLSCert, cfg.Listen.TLSKey)
	} else {
		err = server.Serve(listener)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server stopped", "error", err)
		stop()
		<-shutdownDone
		return 1
	}
	stop()
	<-shutdownDone
	logger.Info("stopped")
	return 0
}

func newLogger(cfg *config.Config) *slog.Logger {
	var level slog.Level
	switch strings.ToLower(cfg.Log.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	options := &slog.HandlerOptions{Level: level}
	var handler slog.Handler
	if strings.EqualFold(cfg.Log.Format, "json") {
		handler = slog.NewJSONHandler(os.Stderr, options)
	} else {
		handler = slog.NewTextHandler(os.Stderr, options)
	}
	return slog.New(handler).With("service", "safeproxy")
}

func runHealthcheck(args []string) int {
	flags := flag.NewFlagSet("safeproxy healthcheck", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	url := flags.String("url", "http://127.0.0.1:8787/healthz", "health endpoint URL")
	timeout := flags.Duration("timeout", 5*time.Second, "request timeout")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	// The healthcheck always talks to the local listener. Ignore
	// HTTP_PROXY/HTTPS_PROXY even when the host has them set for egress.
	client := &http.Client{
		Timeout:   *timeout,
		Transport: &http.Transport{Proxy: nil},
	}
	response, err := client.Get(*url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "safeproxy healthcheck:", err)
		return 1
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "safeproxy healthcheck: %s returned %s\n", *url, response.Status)
		return 1
	}
	return 0
}

func envOr(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}
