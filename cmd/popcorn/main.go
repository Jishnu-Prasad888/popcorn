// Command popcorn runs the Popcorn server: the JSON API, background workers, and
// the embedded web frontend, in a single process.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/audit"
	"github.com/Jishnu-Prasad888/popcorn/internal/auth"
	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
	"github.com/Jishnu-Prasad888/popcorn/internal/backups"
	"github.com/Jishnu-Prasad888/popcorn/internal/config"
	"github.com/Jishnu-Prasad888/popcorn/internal/crypto"
	"github.com/Jishnu-Prasad888/popcorn/internal/db"
	"github.com/Jishnu-Prasad888/popcorn/internal/httpapi"
	"github.com/Jishnu-Prasad888/popcorn/internal/indexer"
	"github.com/Jishnu-Prasad888/popcorn/internal/library"
	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
	"github.com/Jishnu-Prasad888/popcorn/internal/logging"
	"github.com/Jishnu-Prasad888/popcorn/internal/mediajobs"
	"github.com/Jishnu-Prasad888/popcorn/internal/metrics"
	"github.com/Jishnu-Prasad888/popcorn/internal/probe"
	"github.com/Jishnu-Prasad888/popcorn/internal/stream"
	"github.com/Jishnu-Prasad888/popcorn/internal/userdata"
	"github.com/Jishnu-Prasad888/popcorn/internal/version"
	"github.com/Jishnu-Prasad888/popcorn/internal/webui"
)

func main() {
	// `popcorn --version` prints the release and exits; the installer uses it
	// to tell what is installed and to check a download before replacing it.
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version" || os.Args[1] == "version") {
		info := version.Get()
		fmt.Println(info.Version)
		fmt.Printf("commit %s, built %s, %s, %s\n", info.Commit, info.BuildDate, info.GoVersion, info.Platform)
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "popcorn:", err)
		os.Exit(1)
	}
}

// run wires the application together and blocks until the server shuts down.
// It is separated from main so shutdown paths can be exercised and so logging
// stays off stdout.
func run() error {
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	logger := logging.New(cfg.LogLevel)
	info := version.Get()
	logger.Info("starting popcorn",
		"version", info.Version,
		"commit", info.Commit,
		"build_date", info.BuildDate,
		"go_version", info.GoVersion,
		"platform", info.Platform,
		"data_dir", cfg.DataDir,
		"http_addr", cfg.HTTPAddr,
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Server-level database.
	pool, err := db.Open(cfg.DatabasePath())
	if err != nil {
		return err
	}
	defer func() {
		// Keeps the query planner's statistics current for the next run.
		if _, err := pool.Exec(`PRAGMA optimize`); err != nil {
			logger.Warn("optimize database", "error", err)
		}
		_ = pool.Close()
	}()

	if err := db.Migrate(pool); err != nil {
		return fmt.Errorf("apply database migrations: %w", err)
	}

	// Audit and authentication from the server database.
	auditSvc := audit.New(pool, logger)
	authSvc := auth.NewService(pool, logger, auditSvc)
	pruneCtx, cancelPrune := context.WithTimeout(ctx, 15*time.Second)
	if err := authSvc.PruneExpired(pruneCtx, time.Now().UTC()); err != nil {
		cancelPrune()
		return err
	}
	cancelPrune()
	go pruneDaily(ctx, logger, pool, authSvc, auditSvc)

	// Resource-based authorization (ADR-0005): grants and public shares over
	// registered libraries. Backed by the server database and audit log.
	authzSvc := authz.NewService(pool, logger, auditSvc)

	// Registered storage libraries; reconcile connectivity at startup so a
	// disconnected disk is surfaced as offline immediately.
	keys := crypto.NewKeys(cfg.EncryptionPassphrase)
	if keys.Enabled() {
		logger.Info("at-rest metadata encryption enabled")
	}
	libraries := library.NewManager(pool, logger, auditSvc, keys)
	refreshCtx, cancelRefresh := context.WithTimeout(ctx, 15*time.Second)
	if err := libraries.RefreshAll(refreshCtx); err != nil {
		cancelRefresh()
		return err
	}
	cancelRefresh()

	// Incremental indexer: manages per-library scan jobs. Each library gets a
	// background job worker (index scans + media processing) once it is
	// registered; workers for already-registered libraries are started below.
	idxManager := indexer.NewIndexManager(logger)
	idxManager.SetBaseContext(ctx)
	idxManager.SetMediaWorkers(cfg.MediaWorkers)

	// The media pipeline: after each scan, videos are sorted into movies and
	// shows, probed with ffprobe, matched to TMDB/OMDb metadata and given
	// artwork, all as persistent background jobs in the library.
	mediaSettings := mediajobs.NewSettings(pool, mediajobs.MetadataSettings{
		TMDbKey: cfg.TMDbAPIKey, OMDbKey: cfg.OMDbAPIKey,
		Language: cfg.MetadataLanguage, Region: cfg.MetadataRegion,
		Auto: true, GenerateThumbs: true,
	})
	idxManager.SetPipeline(&mediajobs.Pipeline{
		Logger:   logger,
		Settings: mediaSettings,
		KindOf: func(c context.Context, id string) string {
			if l, err := libraries.Get(c, id); err == nil {
				return l.Kind
			}
			return library.KindMixed
		},
	})
	if !probe.Available() {
		logger.Warn("ffprobe not found: videos are catalogued without stream details; install ffmpeg")
	}
	if !stream.Available() {
		logger.Warn("ffmpeg not found: only direct play is available; install ffmpeg to remux and transcode")
	}
	transcoder := stream.NewTranscoder(stream.Config{
		MaxTranscodes: cfg.MaxTranscodes, VideoEncoder: cfg.VideoEncoder,
		Preset: cfg.TranscodePreset, HWDevice: cfg.HWDevice,
		HLSDir: cfg.HLSDir, HLSMaxBytes: int64(cfg.HLSMaxMB) << 20,
	}, logger)

	// Recover persisted scan and media-processing jobs after a restart:
	// start one job worker per registered library. Offline libraries are
	// skipped and gain their worker on the next index trigger.
	if libs, err := libraries.List(ctx); err == nil {
		idxManager.StartWorkers(ctx, libs)
	} else {
		logger.Warn("list libraries for job workers", "error", err)
	}

	// Pick up files added or removed outside Popcorn: rescan on a timer.
	idxManager.StartAutoScan(ctx, time.Duration(cfg.ScanIntervalSeconds)*time.Second,
		func(c context.Context) ([]library.Library, error) {
			if err := libraries.RefreshAll(c); err != nil {
				logger.Warn("refresh libraries before scan", "error", err)
			}
			return libraries.List(c)
		})

	// Backups: one-shot, scheduled, size-triggered and restore operations
	// over the server database and every registered library, to a local or
	// mounted directory or an SFTP/FTP/SMB server. The destination and
	// schedule come from POPCORN_BACKUP_* unless an administrator set them on
	// the Backups page.
	backupMgr := backups.NewManager(pool, logger, libraries, backups.Config{
		Dir:        cfg.BackupDir,
		Keep:       cfg.BackupKeep,
		Passphrase: cfg.BackupPassphrase,
		Interval:   time.Duration(cfg.BackupIntervalMinutes) * time.Minute,
		DataDir:    cfg.DataDir,
	}, cfg.DatabasePath())
	if err := backupMgr.Load(ctx); err != nil {
		return err
	}
	// Size triggers re-check as soon as a scan has indexed new files.
	idxManager.AfterScan = backupMgr.AfterScan
	backupMgr.Start(ctx)

	// Frontend: the embedded build by default, an on-disk build in development.
	webHandler, err := webui.Handler(cfg.WebDistDir)
	if err != nil {
		logger.Warn("frontend unavailable", "error", err)
		webHandler = nil
	}

	api := httpapi.New(httpapi.Dependencies{
		Logger:         logger,
		DB:             pool,
		Auth:           authSvc,
		Authz:          authzSvc,
		Libraries:      libraries,
		Indexer:        idxManager,
		Backups:        backupMgr,
		Keys:           keys,
		SecureCookies:  cfg.CookieSecure,
		MaxUploadBytes: cfg.MaxUploadBytes,
		TrustedProxies: cfg.TrustedProxyPrefixes(),
		MetricsToken:   cfg.MetricsToken,
		// On-demand thumbnails share the CPU budget of background processing.
		ThumbnailWorkers: cfg.MediaWorkers,
		WebUI:            webHandler,
		Metrics:          metrics.New(),
		UserData:         userdata.New(pool),
		MediaSettings:    mediaSettings,
		Transcoder:       transcoder,
		DataDir:          cfg.DataDir,
	})

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		// No write timeout: video streams last as long as the film. Slow
		// clients are bounded by IdleTimeout and the transcoder's own limits.
		WriteTimeout:   0,
		IdleTimeout:    90 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "addr", cfg.HTTPAddr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Flip /ready to 503 before draining so proxies and orchestrators stop
	// sending new traffic while in-flight requests finish.
	api.MarkNotReady()
	// Streams last as long as the film, so they are ended rather than waited
	// for. Again after draining, for any that started meanwhile.
	transcoder.StopAll()
	shutdownErr := srv.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		_ = srv.Close() // cut what is left, and clean up all the same
		shutdownErr = fmt.Errorf("graceful shutdown: %w", shutdownErr)
	}
	transcoder.StopAll()
	workCtx, cancelWork := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWork()
	idxManager.Close(workCtx)
	librarydb.CloseShared()
	logger.Info("server stopped")
	return shutdownErr
}

// pruneDaily keeps the server database from growing without bound on a server
// that runs for months.
func pruneDaily(ctx context.Context, logger *slog.Logger, pool *sql.DB, authSvc *auth.Service, auditSvc *audit.Service) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		now := time.Now().UTC()
		if err := authSvc.PruneExpired(ctx, now); err != nil && ctx.Err() == nil {
			logger.Warn("prune sessions", "error", err)
		}
		if err := auditSvc.Prune(ctx, now.Add(-audit.Retention)); err != nil && ctx.Err() == nil {
			logger.Warn("prune audit log", "error", err)
		}
		if _, err := pool.ExecContext(ctx, `PRAGMA optimize=0x10002`); err != nil && ctx.Err() == nil {
			logger.Warn("optimize database", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
