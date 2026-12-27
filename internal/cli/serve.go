package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/logging"
	"github.com/schmenniooo/proxie/internal/proxy"
	"github.com/schmenniooo/proxie/internal/server"
	"github.com/schmenniooo/proxie/internal/tenants"
)

// ServeCmd runs the proxy until ctx is cancelled.
type ServeCmd struct{}

// Run starts the server with logging and graceful shutdown.
func (ServeCmd) Run(ctx context.Context, cfg *config.Config, stdout io.Writer) error {
	if err := cfg.Complete(os.Environ()); err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}

	var store tenants.Store
	if cfg.AuditEnabled {
		pg, err := tenants.OpenPostgres(ctx, cfg.TenantStoreURL.String())
		if err != nil {
			return fmt.Errorf("invalid configuration:\n%w", err)
		}
		defer func() { _ = pg.Close() }()
		store = pg
	}
	directory, err := tenants.NewDirectory(ctx, cfg.Tenants, store, cfg.UpstreamURL.URL)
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

	var emitter *audit.BatchEmitter
	if cfg.AuditEnabled {
		priv, err := audit.LoadHostKey(cfg.AuditHostKeyFile, cfg.AuditHostKey)
		if err != nil {
			return fmt.Errorf("invalid configuration:\naudit host key: %w", err)
		}
		signer, err := audit.NewSigner(priv)
		if err != nil {
			return fmt.Errorf("invalid configuration:\naudit host key: %w", err)
		}
		emitter, err = audit.NewEmitter(audit.Options{
			BackendURL:        cfg.AuditBackendURL.URL,
			IngestKey:         cfg.AuditIngestKey,
			RegisterToken:     cfg.AuditRegisterToken,
			Signer:            signer,
			BufferSize:        cfg.AuditBufferSize,
			BatchSize:         cfg.AuditBatchSize,
			HeartbeatInterval: cfg.AuditHeartbeatInterval,
			Logger:            logger,
		})
		if err != nil {
			return fmt.Errorf("audit emitter: %w", err)
		}
	}

	fwd := proxy.New(proxy.Options{
		Timeout:                cfg.UpstreamTimeout,
		StreamFirstByteTimeout: cfg.StreamFirstByteTimeout,
		StreamIdleTimeout:      cfg.StreamIdleTimeout,
	})

	var (
		trips  server.RoundTripper
		pinger server.Pinger
	)
	if cfg.CacheEnabled {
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
		// Caching is the default purpose of proxie: refuse to start if Redis
		// is not reachable. After startup, Redis errors still fail open.
		if err := c.Ping(ctx); err != nil {
			logger.Error("redis unreachable", slog.Any("error", err))
			return exitCode(1)
		}
		trips = cache.NewLayer(logger, c, fwd, cache.LayerOptions{
			TTL:           cfg.CacheTTL,
			MaxEntryBytes: cfg.MaxEntryBytes,
			KeyHeaders:    cfg.KeyHeaders,
			IgnoreFields:  cfg.IgnoreFields,
		})
		pinger = c
	} else {
		trips = server.NewPassThrough(fwd)
	}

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
	if emitter != nil {
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
			defer cancel()
			if err := emitter.Close(closeCtx); err != nil {
				logger.Warn("audit flush incomplete")
			}
		}()
	}
	if err := server.RunAll(ctx, []server.Endpoint{
		{Listener: proxyLn, Handler: server.New(logger, directory, trips, cfg.MaxRequestBytes, metrics)},
		{Listener: adminLn, Handler: server.NewAdmin(logger, server.AdminOptions{
			Config:       cfg,
			Token:        adminToken,
			Pinger:       pinger,
			RedisTimeout: cfg.RedisTimeout,
			Metrics:      metrics,
			Directory:    directory,
		})},
	}, logger, cfg.ShutdownTimeout); err != nil {
		logger.Error("server stopped with error", slog.Any("error", err))
		return exitCode(1)
	}
	logger.Info("proxie stopped")
	return nil
}
