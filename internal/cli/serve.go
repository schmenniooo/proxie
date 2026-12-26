package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/logging"
	"github.com/schmenniooo/proxie/internal/proxy"
	"github.com/schmenniooo/proxie/internal/server"
)

// ServeCmd runs the proxy until ctx is cancelled.
type ServeCmd struct{}

// Run starts the server with logging and graceful shutdown.
func (ServeCmd) Run(ctx context.Context, cfg *config.Config, stdout io.Writer) error {
	if err := cfg.Complete(os.Environ()); err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}

	authenticator, err := auth.New(cfg.Tenants, cfg.CustomerID)
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}

	logger, logFile, err := logging.New(cfg.Log, stdout)
	if err != nil {
		return err
	}
	// Closed last, so the shutdown log lines still reach the file.
	defer func() { _ = logFile.Close() }()
	slog.SetDefault(logger)
	gin.SetMode(gin.ReleaseMode)

	logger.Info("starting proxie", slog.String("version", version), slog.Any("config", *cfg))

	c, err := cache.NewRedis(cache.RedisOptions{
		URL:      cfg.RedisURL.URL,
		Password: cfg.RedisPassword,
		Timeout:  cfg.RedisTimeout,
	})
	if err != nil {
		logger.Error("redis setup failed", slog.Any("error", err))
		return exitCode(1)
	}
	defer func() { _ = c.Close() }()
	// Fail open: an unreachable Redis only means requests go uncached.
	if err := c.Ping(ctx); err != nil {
		logger.Warn("redis unreachable, requests will not be cached until it is back", slog.Any("error", err))
	}

	fwd := proxy.New(proxy.Options{
		Timeout:                cfg.UpstreamTimeout,
		StreamFirstByteTimeout: cfg.StreamFirstByteTimeout,
		StreamIdleTimeout:      cfg.StreamIdleTimeout,
	})
	layer := cache.NewLayer(logger, c, fwd, cache.LayerOptions{
		TTL:           cfg.CacheTTL,
		MaxEntryBytes: cfg.MaxEntryBytes,
		KeyHeaders:    cfg.KeyHeaders,
		IgnoreFields:  cfg.IgnoreFields,
	})

	proxyLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Addr)
	if err != nil {
		logger.Error("listen failed", slog.String("addr", cfg.Addr), slog.Any("error", err))
		return exitCode(1)
	}
	adminLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.AdminAddr)
	if err != nil {
		_ = proxyLn.Close()
		logger.Error("listen failed", slog.String("addr", cfg.AdminAddr), slog.Any("error", err))
		return exitCode(1)
	}
	logger.Info("listening",
		slog.String("addr", proxyLn.Addr().String()),
		slog.String("admin_addr", adminLn.Addr().String()),
	)

	adminToken, err := auth.NewAdminToken(cfg.AdminAPIToken)
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	metrics := server.NewMetrics()
	if err := server.RunAll(ctx, []server.Endpoint{
		{Listener: proxyLn, Handler: server.New(logger, authenticator, layer, cfg.MaxRequestBytes, metrics)},
		{Listener: adminLn, Handler: server.NewAdmin(logger, server.AdminOptions{
			Config:       cfg,
			Token:        adminToken,
			Pinger:       c,
			RedisTimeout: cfg.RedisTimeout,
			Metrics:      metrics,
		})},
	}, logger, cfg.ShutdownTimeout); err != nil {
		logger.Error("server stopped with error", slog.Any("error", err))
		return exitCode(1)
	}
	logger.Info("proxie stopped")
	return nil
}
