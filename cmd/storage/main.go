// Command storage runs the Baseveo storage service: files in buckets, with access decided by
// Postgres policies.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/baseveo/baseveo-go/callerrole"
	"github.com/baseveo/baseveo-go/gatewayauth"
	"github.com/baseveo/baseveo-go/readiness"
	"github.com/baseveo/baseveo-go/requestid"
	"github.com/baseveo/baseveo-storage/internal/config"
	"github.com/baseveo/baseveo-storage/internal/disk"
	"github.com/baseveo/baseveo-storage/internal/health"
	"github.com/baseveo/baseveo-storage/internal/objects"
	"github.com/baseveo/baseveo-storage/internal/postgres"
	"github.com/baseveo/baseveo-storage/internal/s3"
)

// version is set at build time (-ldflags "-X main.version=v1.2.3") by the release image, and
// reported by /healthz and /readyz.
var version = "dev"

const (
	readHeaderTimeout = 5 * time.Second
	shutdownTimeout   = 10 * time.Second
	// orphanSweepInterval spaces the searches for orphan files, after the one at start.
	orphanSweepInterval = 24 * time.Hour
	// removalInterval spaces the deletions of the files whose objects are gone.
	removalInterval = 5 * time.Minute
)

func main() {
	// Every log line written with a request's context carries the gateway's request ID. The
	// default handler cannot be wrapped: it writes through the log package, which SetDefault
	// sends back to slog.
	slog.SetDefault(slog.New(requestid.LogHandler(slog.NewTextHandler(os.Stderr, nil))))
	// "storage healthcheck" tells whether the service running in the same container is ready: the
	// image holds no other program to ask it.
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if err := readiness.Probe(context.Background(), config.Port(os.LookupEnv)); err != nil {
			slog.Error("healthcheck", "error", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("service stopped", "error", err)
		os.Exit(1)
	}
}

// checkedFiles is a store that can tell whether it works.
type checkedFiles interface {
	objects.Files
	Check(ctx context.Context) error
}

// Without it, the search for orphan files would trust any database with the bucket.
var _ objects.MarkedFiles = (*s3.Files)(nil)

// openFiles returns the store of the settings. A remote one may be out of reach at start: /readyz
// tells, and the service recovers with it.
func openFiles(settings config.Config) (checkedFiles, error) {
	local, err := disk.New(settings.StoragePath)
	if err != nil {
		return nil, err
	}
	if settings.Backend == config.BackendS3 {
		return s3.New(s3.Settings(settings.S3), local), nil
	}
	return local, nil
}

func run() error {
	settings, err := config.Load(os.LookupEnv)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}

	signalContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ownerPool, err := pgxpool.New(signalContext, settings.OwnerDatabaseURL)
	if err != nil {
		return fmt.Errorf("create owner database pool: %w", err)
	}
	defer ownerPool.Close()
	if err := postgres.Migrate(signalContext, ownerPool); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	requestPool, err := pgxpool.New(signalContext, settings.DatabaseURL)
	if err != nil {
		return fmt.Errorf("create database pool: %w", err)
	}
	defer requestPool.Close()
	// Requests run the project's policies: a RESET ROLE in them must not reach the owner.
	if err := callerrole.CheckLoginRole(signalContext, requestPool); err != nil {
		return fmt.Errorf("DATABASE_URL: %w", err)
	}

	files, err := openFiles(settings)
	if err != nil {
		return err
	}
	logger := slog.Default()
	service := objects.NewService(objects.Dependencies{
		Metadata:  postgres.NewMetadata(requestPool, ownerPool, settings.StatementTimeout),
		Files:     files,
		NewFileID: disk.NewFileID,
		NewSecret: newSecret,
		// The gateway secret is the service's own, so signed URLs need no setting of their own.
		SigningSecret: []byte(settings.GatewaySecret),
		MaxFileSize:   settings.MaxFileSize,
		MaxOrphans:    (*objects.OrphanLimit)(settings.MaxOrphans),
		Now:           time.Now,
		Logger:        logger,
	})

	guard, err := gatewayauth.New(settings.GatewaySecret)
	if err != nil {
		return fmt.Errorf("create gateway guard: %w", err)
	}

	// Health checks stay outside the guard: they carry no identity and reveal nothing but the
	// version.
	router := http.NewServeMux()
	router.Handle("GET /healthz", health.NewHandler("storage", version))
	router.Handle("GET "+readiness.Path, readiness.NewHandler("storage", version, logger,
		readiness.Check{Name: "database", Run: func(ctx context.Context) error {
			return errors.Join(requestPool.Ping(ctx), ownerPool.Ping(ctx))
		}},
		readiness.Check{Name: "files", Run: files.Check},
	))
	router.Handle("/", guard.Wrap(objects.NewHandler(service, settings.MaxFileSize, logger).Routes()))

	address := ":" + settings.Port
	server := &http.Server{
		Addr:              address,
		Handler:           requestid.Middleware(router),
		ReadHeaderTimeout: readHeaderTimeout,
	}

	go removeOrphansPeriodically(signalContext, service, logger)
	go removeDeletedPeriodically(signalContext, service, logger)

	serverErrors := make(chan error, 1)
	go func() {
		slog.Info("listening", "address", address, "backend", settings.Backend, "storage_path", settings.StoragePath)
		serverErrors <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-signalContext.Done():
	}

	// A fresh context: the signal context is already cancelled at this point.
	shutdownContext, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return server.Shutdown(shutdownContext)
}

// removeOrphansPeriodically deletes orphan files at start, which follows any hard stop that
// left some, then once a day for removals that failed while the service ran.
func removeOrphansPeriodically(ctx context.Context, service *objects.Service, logger *slog.Logger) {
	ticker := time.NewTicker(orphanSweepInterval)
	defer ticker.Stop()
	for {
		started := time.Now()
		report, err := service.RemoveOrphanFiles(ctx)
		attributes := []any{
			"checked", report.Checked, "removed", report.Removed, "skipped", report.Skipped,
			"failed", report.Failed, "duration", time.Since(started).Round(time.Millisecond),
		}
		switch {
		case ctx.Err() != nil:
			logger.Info("search for orphan files interrupted, it starts over with the service", attributes...)
			return
		case errors.Is(err, objects.ErrOrphansKept):
			logger.Error("orphan files kept, the files of the store do not match the database", append(attributes, "error", err)...)
		case err != nil:
			logger.Error("orphan files not all removed, the next search tries again", append(attributes, "error", err)...)
		case report.Removed > 0:
			logger.Info("removed orphan files", attributes...)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// removeDeletedPeriodically deletes the contents of replaced and deleted objects, once the
// downloads that may still read them had time to end.
func removeDeletedPeriodically(ctx context.Context, service *objects.Service, logger *slog.Logger) {
	ticker := time.NewTicker(removalInterval)
	defer ticker.Stop()
	for {
		report, err := service.RemoveDeletedFiles(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logger.Error("deleted files not all removed, the next pass tries again",
				"removed", report.Removed, "failed", report.Failed, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// newSecret returns an upload token: 256 random bits, as text for URLs.
func newSecret() string {
	return rand.Text() + rand.Text()
}
