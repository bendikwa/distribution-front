package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type config struct {
	address               string
	registryURL           string
	registryTimeout       time.Duration
	registryPageSize      int
	registryDeleteEnabled bool
	logLevel              slog.Level
}

func loadConfig() (config, error) {
	cfg := config{
		address:          envOrDefault("APP_ADDR", ":8080"),
		registryURL:      envOrDefault("REGISTRY_URL", "http://localhost:5000"),
		registryTimeout:  10 * time.Second,
		registryPageSize: 100,
		logLevel:         slog.LevelInfo,
	}

	if value := os.Getenv("REGISTRY_TIMEOUT"); value != "" {
		timeout, err := time.ParseDuration(value)
		if err != nil || timeout <= 0 {
			return config{}, fmt.Errorf("REGISTRY_TIMEOUT must be a positive duration")
		}
		cfg.registryTimeout = timeout
	}

	if value := os.Getenv("REGISTRY_PAGE_SIZE"); value != "" {
		pageSize, err := strconv.Atoi(value)
		if err != nil || pageSize < 1 || pageSize > 1000 {
			return config{}, fmt.Errorf("REGISTRY_PAGE_SIZE must be an integer from 1 to 1000")
		}
		cfg.registryPageSize = pageSize
	}

	if value := os.Getenv("REGISTRY_DELETE_ENABLED"); value != "" {
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return config{}, fmt.Errorf("REGISTRY_DELETE_ENABLED must be a boolean")
		}
		cfg.registryDeleteEnabled = enabled
	}

	if value := os.Getenv("LOG_LEVEL"); value != "" {
		level, err := parseLogLevel(value)
		if err != nil {
			return config{}, err
		}
		cfg.logLevel = level
	}

	if _, err := newRegistry(cfg.registryURL, cfg.registryTimeout, cfg.registryPageSize); err != nil {
		return config{}, fmt.Errorf("invalid REGISTRY_URL: %w", err)
	}

	return cfg, nil
}

func parseLogLevel(value string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("LOG_LEVEL must be one of debug, info, warn, or error")
	}
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func main() {
	logger := newLogger(os.Stdout, slog.LevelInfo)
	cfg, err := loadConfig()
	if err != nil {
		logger.Error("invalid application configuration", "error", err)
		os.Exit(1)
	}
	logger = newLogger(os.Stdout, cfg.logLevel)
	if cfg.registryDeleteEnabled {
		logger.Warn("registry image deletion is enabled", "warning", "protect this frontend with authenticated access controls")
	}

	registry, err := newRegistry(cfg.registryURL, cfg.registryTimeout, cfg.registryPageSize)
	if err != nil {
		logger.Error("initialize registry client", "error", err)
		os.Exit(1)
	}

	server := &http.Server{
		Addr:              cfg.address,
		Handler:           newApp(registry, logger, cfg.registryDeleteEnabled),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	listener, err := net.Listen("tcp", cfg.address)
	if err != nil {
		logger.Error("listen HTTP server failed", "address", cfg.address, "error", err)
		os.Exit(1)
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	serverErrors := make(chan error, 1)
	go func() {
		serverErrors <- server.Serve(listener)
	}()
	logger.Info("HTTP server listening", "address", listener.Addr().String())

	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server stopped unexpectedly", "error", err)
			os.Exit(1)
		}
	case sig := <-signals:
		logger.Info("shutdown requested", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
			if closeErr := server.Close(); closeErr != nil {
				logger.Error("force closing HTTP server failed", "error", closeErr)
			}
		} else {
			logger.Info("shutdown complete")
		}
	}
}

func newLogger(output io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(output, &slog.HandlerOptions{Level: level}))
}

func newApp(registry *registryClient, logger *slog.Logger, deleteEnabled bool) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/static/", http.FileServer(http.FS(embeddedAssets)))
	browse := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if isDeleteActionPath(r.URL.Path) {
				handleDeleteConfirmation(w, r, registry, logger, deleteEnabled)
				return
			}
			handleBrowse(w, r, registry, logger, deleteEnabled)
		case http.MethodPost:
			handleDelete(w, r, registry, logger, deleteEnabled)
		default:
			w.Header().Set("Allow", "GET, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	mux.Handle("/", browse)
	mux.Handle("/repositories/", browse)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return requestLogging(logger, securityHeaders(mux))
}

type responseStatusWriter struct {
	http.ResponseWriter
	statusCode int
}

func (w *responseStatusWriter) WriteHeader(statusCode int) {
	if w.statusCode != 0 {
		return
	}
	w.statusCode = statusCode
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *responseStatusWriter) Write(body []byte) (int, error) {
	if w.statusCode == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *responseStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func requestLogging(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &responseStatusWriter{ResponseWriter: w}
		next.ServeHTTP(recorder, r)
		status := recorder.statusCode
		if status == 0 {
			status = http.StatusOK
		}

		level := slog.LevelInfo
		if status >= http.StatusInternalServerError {
			level = slog.LevelError
		} else if status >= http.StatusBadRequest {
			level = slog.LevelWarn
		}
		logger.Log(r.Context(), level, "HTTP request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func requestErrorMessage(err error) string {
	var registryErr *registryError
	if errors.As(err, &registryErr) {
		switch registryErr.statusCode {
		case http.StatusNotFound:
			return "The requested repository or tag was not found."
		case http.StatusUnauthorized, http.StatusForbidden:
			return "The registry requires authorization that this frontend does not provide."
		case http.StatusMethodNotAllowed:
			return "The registry does not permit deletion. Enable registry delete support and verify its access policy."
		}
	}
	return "Could not load registry data. Check the registry connection and server logs."
}

func logRequestError(logger *slog.Logger, operation string, err error) {
	logger.Error("registry operation failed", "operation", operation, "error", err)
}

func invalidRequest(w http.ResponseWriter, logger *slog.Logger, message string) {
	logger.Warn("invalid request", "reason", message)
	w.WriteHeader(http.StatusBadRequest)
	if err := errorPage.Execute(w, pageError{Title: "Invalid request", Message: message}); err != nil {
		logger.Error("render invalid request page", "error", err)
	}
}
