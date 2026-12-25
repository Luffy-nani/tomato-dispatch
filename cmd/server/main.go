package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/auth"
	"github.com/Luffy-nani/tomato-dispatch/internal/dispatch"
	"github.com/Luffy-nani/tomato-dispatch/internal/eval"
	"github.com/Luffy-nani/tomato-dispatch/internal/orders"
	"github.com/Luffy-nani/tomato-dispatch/internal/payments"
	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
	"github.com/Luffy-nani/tomato-dispatch/internal/riders"
	"github.com/Luffy-nani/tomato-dispatch/internal/support"
	"github.com/Luffy-nani/tomato-dispatch/internal/tracking"
	"github.com/redis/go-redis/v9"
)

func main() {
	role := flag.String("role", "all", "server role: all, api, or worker")
	flag.Parse()

	if !validRole(*role) {
		fmt.Fprintf(os.Stderr, "invalid --role %q: must be all, api, or worker\n", *role)
		os.Exit(2)
	}

	if err := run(*role); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func validRole(role string) bool {
	switch role {
	case "all", "api", "worker":
		return true
	default:
		return false
	}
}

func run(role string) error {
	cfg, err := platform.LoadConfig()
	if err != nil {
		return err
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)})))
	if cfg.EnableEval {
		slog.Warn("eval endpoints enabled, do not use in production")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := platform.NewPostgresPool(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	if role == "all" || role == "api" {
		if _, err := platform.RunMigrations(ctx, cfg.DatabaseURL); err != nil {
			return err
		}
		issuer := auth.NewTokenIssuer(cfg.JWTSecret)
		if err := auth.NewService(pool, issuer).SeedAdmin(ctx, cfg.AdminEmail, cfg.AdminPassword); err != nil {
			return fmt.Errorf("seed admin user: %w", err)
		}
	}
	migrationVersion, err := platform.GetMigrationVersion(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}

	redisClient, err := platform.NewRedisClient(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = redisClient.Close() }()
	rateLimiter := platform.NewRateLimiter(redisClient, cfg.RateLimitEnabled, cfg.TrustProxy, map[string]platform.RateLimitPolicy{
		platform.RateLimitGeneral:         cfg.RateLimitGeneral,
		platform.RateLimitLocation:        cfg.RateLimitLocation,
		platform.RateLimitUnauthenticated: cfg.RateLimitUnauthenticated,
		platform.RateLimitSupport:         cfg.RateLimitSupport,
	})
	locationStore := riders.NewLocationStore(redisClient, cfg.LocationCity)
	trackingPublisher := tracking.NewOrderChangeNotifier(redisClient)
	trackingHub := tracking.NewHub(tracking.NewRedisSubscriber(redisClient))
	defer trackingHub.Close()

	slog.Info("application starting",
		"role", role,
		"port", cfg.Port,
		"eval_enabled", cfg.EnableEval,
		"migration_version", migrationVersion,
	)
	runWorker := role == "all" || role == "worker"
	runAPI := role == "all" || role == "api"
	var workerCancel context.CancelFunc
	var workerDone chan struct{}
	if runWorker {
		workerCtx, cancel := context.WithCancel(context.Background())
		workerCancel = cancel
		workerDone = make(chan struct{})
		go func() {
			defer close(workerDone)
			slog.Info("worker started")
			var workers sync.WaitGroup
			workers.Add(2)
			go func() {
				defer workers.Done()
				riders.NewSweeper(pool, locationStore, cfg.OfflineAfterSeconds, cfg.SweepIntervalSeconds, time.Now).Run(workerCtx)
			}()
			go func() {
				defer workers.Done()
				dispatch.NewWorker(pool, redisClient, locationStore, dispatch.Settings{
					RadiusMeters: cfg.DispatchRadiusMeters, MaxRadiusMeters: cfg.DispatchMaxRadiusMeters,
					BatchingEnabled: cfg.BatchingEnabled, BatchMaxPickupKM: cfg.BatchMaxPickupKM,
					BatchMaxDropKM: cfg.BatchMaxDropKM, SurgeEnabled: cfg.SurgeEnabled,
					SurgeThreshold: cfg.SurgeThreshold, SurgeMaxMultiplier: cfg.SurgeMaxMultiplier,
					OfferTTL:   time.Duration(cfg.OfferTTLSeconds) * time.Second,
					Candidates: cfg.DispatchCandidates, Concurrency: cfg.WorkerConcurrency,
					ReconcileInterval: time.Duration(cfg.ReconcileIntervalSeconds) * time.Second,
				}).Run(workerCtx)
			}()
			workers.Wait()
		}()
	}

	var server *http.Server
	serverErrors := make(chan error, 1)
	var runErr error
	if runAPI {
		var evalHandler http.Handler
		issuer := auth.NewTokenIssuer(cfg.JWTSecret)
		if cfg.EnableEval {
			evalHandler = eval.NewHandler(pool, issuer)
		}
		server = &http.Server{
			Addr: ":" + cfg.Port,
			Handler: platform.NewRouter(platform.Dependencies{
				Postgres:    pool,
				Redis:       redisHealth{client: redisClient},
				AuthHandler: auth.NewHandler(pool, issuer, rateLimiter),
				OrdersHandler: orders.NewHandler(pool, issuer, orders.NewRedisEnqueuer(redisClient),
					orders.WithETASpeed(cfg.ETASpeedKMH), orders.WithTrackingLocations(locationStore),
					orders.WithOrderChangeSink(trackingPublisher), orders.WithRateLimiter(rateLimiter)),
				TrackingHandler: tracking.NewHandler(orders.NewService(pool), locationStore, issuer, trackingHub, cfg.ETASpeedKMH),
				SupportHandler: support.NewHandler(pool, issuer, locationStore, support.Settings{
					ETASpeedKMH: cfg.ETASpeedKMH, LLMAPIKey: cfg.LLMAPIKey,
					LLMBaseURL: cfg.LLMBaseURL, LLMModel: cfg.LLMModel,
					LLMTimeout: time.Duration(cfg.LLMTimeoutSeconds) * time.Second,
				}, support.WithRateLimiter(rateLimiter)),
				PaymentsHandler: payments.NewHandler(pool, cfg.WebhookSecret, trackingPublisher),
				RiderHandler: riders.NewHandler(pool, issuer, locationStore, riders.NewRedisPublisher(redisClient),
					riders.WithOrderChangeSink(trackingPublisher), riders.WithRateLimiter(rateLimiter)),
				DispatchSurgeHandler: dispatch.NewSurgeHandler(redisClient, issuer, dispatch.Settings{
					SurgeEnabled: cfg.SurgeEnabled,
				}, rateLimiter),
				EvalHandler:     evalHandler,
				MigrationsReady: true,
			}),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       15 * time.Second,
			IdleTimeout:       120 * time.Second,
			WriteTimeout:      30 * time.Second,
		}
		go func() {
			serverErrors <- server.ListenAndServe()
		}()
	}

	if server == nil {
		<-ctx.Done()
	} else {
		select {
		case err := <-serverErrors:
			if err != nil && err != http.ErrServerClosed {
				runErr = err
			}
		case <-ctx.Done():
			slog.Info("graceful shutdown started")
		}

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := server.Shutdown(shutdownCtx); err != nil {
			slog.Error("http server shutdown failed", "error", err)
			_ = server.Close()
		}
		cancel()
	}

	if workerCancel != nil {
		workerCancel()
		<-workerDone
	}
	return runErr
}

func logLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

type redisHealth struct {
	client *redis.Client
}

func (r redisHealth) Ping(ctx context.Context) error {
	return r.client.Ping(ctx).Err()
}
