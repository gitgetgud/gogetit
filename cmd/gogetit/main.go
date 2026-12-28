// Command gogetit is a self-hosted download server with a web UI and a
// companion browser extension.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"gogetit/internal/api"
	"gogetit/internal/auth"
	"gogetit/internal/config"
	"gogetit/internal/downloader"
	"gogetit/internal/store"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `gogetit %s - self-hosted download server

Usage:
  gogetit              start the server
  gogetit healthcheck  exit 0 if a local server answers (used by Docker)
  gogetit version      print the version

Environment:
  GOGETIT_LISTEN          listen address                        (default ":8080")
  GOGETIT_DOWNLOAD_DIR    where downloads are stored            (default "./downloads")
  GOGETIT_DATA_DIR        where state is stored                 (default "./data")
  GOGETIT_PASSWORD        protect the web UI with this password (default: none)
  GOGETIT_MAX_CONCURRENT  initial downloads at once, 1-20       (default 3)
  GOGETIT_CONNECTIONS     initial connections per download, 1-16 (default 1)
`

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(healthcheck())
		case "version", "-version", "--version":
			fmt.Println(version)
			return
		default:
			fmt.Printf(usage, version)
			if os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help" {
				return
			}
			os.Exit(2)
		}
	}
	if err := run(); err != nil {
		slog.Error("gogetit stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("data directory: %w", err)
	}
	if err := os.MkdirAll(cfg.DownloadDir, 0o755); err != nil {
		return fmt.Errorf("download directory: %w", err)
	}
	if err := writable(cfg.DataDir); err != nil {
		return fmt.Errorf("data directory is not writable: %w", err)
	}
	if err := writable(cfg.DownloadDir); err != nil {
		return fmt.Errorf("download directory is not writable: %w", err)
	}

	a, err := auth.New(store.New(filepath.Join(cfg.DataDir, "devices.json")), cfg.Password)
	if err != nil {
		return fmt.Errorf("loading devices: %w", err)
	}
	dl, err := downloader.New(downloader.Options{
		Dir:      cfg.DownloadDir,
		Jobs:     store.New(filepath.Join(cfg.DataDir, "jobs.json")),
		Settings: store.New(filepath.Join(cfg.DataDir, "settings.json")),
		Defaults: downloader.Settings{MaxConcurrent: cfg.MaxConcurrent, DefaultConnections: cfg.Connections},
	})
	if err != nil {
		return err
	}
	defer dl.Close()

	app := api.New(a, dl, version)
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	srv.RegisterOnShutdown(app.Shutdown)

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	slog.Info("gogetit is running",
		"version", version,
		"listen", ln.Addr().String(),
		"downloads", cfg.DownloadDir,
		"data", cfg.DataDir,
		"password", a.PasswordRequired(),
	)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-serveErr:
		return err
	case sig := <-stop:
		slog.Info("shutting down", "signal", sig.String())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// writable fails early, with a clear message, when a directory cannot be
// written to (a common result of volume ownership mix-ups).
func writable(dir string) error {
	f, err := os.CreateTemp(dir, ".gogetit-write-test-*")
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(f.Name())
}

// healthcheck asks the local server for /healthz.
func healthcheck() int {
	cfg, err := config.FromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot parse GOGETIT_LISTEN:", err)
		return 1
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "unexpected status:", resp.Status)
		return 1
	}
	return 0
}
