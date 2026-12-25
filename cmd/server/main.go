package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/redis/go-redis/v9"

	"github.com/Saransh123344/tomato-live/internal/ai"
	"github.com/Saransh123344/tomato-live/internal/auth"
	"github.com/Saransh123344/tomato-live/internal/dispatch"
	"github.com/Saransh123344/tomato-live/internal/location"
	"github.com/Saransh123344/tomato-live/internal/order"
	"github.com/Saransh123344/tomato-live/internal/payment"
	"github.com/Saransh123344/tomato-live/internal/ratelimit"
	"github.com/Saransh123344/tomato-live/internal/realtime"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	port := envOr("PORT", "8080")
	dbURL := os.Getenv("DATABASE_URL")
	redisAddr := envOr("REDIS_ADDR", "localhost:6379")
	webDist := envOr("WEB_DIST_DIR", "./web/dist")
	migrationsDir := envOr("MIGRATIONS_DIR", "./migrations")
	openapiPath := envOr("OPENAPI_PATH", "./openapi.yaml")
	jwtSecret := envOr("JWT_SECRET", "dev-only-jwt-secret-change-me")
	webhookSecret := envOr("WEBHOOK_SECRET", "whsec_aiopen_r2_test")
	llmBaseURL := envOr("LLM_BASE_URL", "https://models.github.ai/inference")
	llmAPIKey := envOr("LLM_API_KEY", os.Getenv("GEMINI_API_KEY"))
	llmModel := envOr("LLM_MODEL", "openai/gpt-4o-mini")

	evalEnabled := strings.EqualFold(os.Getenv("EVAL_ENABLED"), "true")

	if err := runMigrations(dbURL, migrationsDir); err != nil {
		logger.Error("migrations failed", "err", err)
		os.Exit(1)
	}

	pool, err := newDBPool(ctx, dbURL)
	if err != nil {
		logger.Error("postgres connect failed", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := auth.SeedDemoUsers(ctx, pool); err != nil {
		logger.Error("seed demo users failed", "err", err)
		os.Exit(1)
	}

	rdb := redis.NewClient(&redis.Options{
		Addr:         redisAddr,
		DialTimeout:  3 * time.Second,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	defer rdb.Close()

	limiter := ratelimit.New(rdb)
	jwtMgr := auth.NewJWTManager(jwtSecret)
	authHandler := auth.NewHandler(pool, rdb, jwtMgr, evalEnabled)
	paymentHandler := payment.NewHandler(pool, webhookSecret)

	// Wire realtime hub hooks across location, order, and dispatch.
	var rtHub *realtime.Hub
	locationSvc := location.NewService(rdb, func(riderID string, lat, lng float64) {
		if rtHub != nil {
			rtHub.OnRiderPing(riderID, lat, lng)
		}
	})
	locationSvc.StartSweeper(ctx)

	rtHub = realtime.NewHub(pool, locationSvc)
	orderHandler := order.NewHandler(pool, rtHub.OnOrderStatus)
	dispatchSvc := dispatch.NewService(pool, locationSvc, rtHub.OnRiderAssigned)
	dispatchSvc.StartWorkers(ctx)

	aiSvc := ai.NewService(pool, rtHub, llmBaseURL, llmAPIKey, llmModel)

	healthCheck := func(reqCtx context.Context) error {
		checkCtx, cancel := context.WithTimeout(reqCtx, 2*time.Second)
		defer cancel()
		if err := pool.Ping(checkCtx); err != nil {
			return err
		}
		return rdb.Ping(checkCtx).Err()
	}

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           newRouter(healthCheck, limiter, jwtMgr, authHandler, orderHandler, paymentHandler, locationSvc, dispatchSvc, rtHub, aiSvc, webDist, openapiPath),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server listening", "addr", srv.Addr, "eval_enabled", evalEnabled)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "err", err)
		}
	case err := <-errCh:
		logger.Error("server exited with error", "err", err)
		os.Exit(1)
	}
}

func runMigrations(dbURL, dir string) error {
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}
	return goose.Up(db, dir)
}

func newDBPool(ctx context.Context, dbURL string) (*pgxpool.Pool, error) {
	if dbURL == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 15
	cfg.MinConns = 2
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func newRouter(
	healthCheck func(context.Context) error,
	limiter *ratelimit.Limiter,
	jwtMgr *auth.JWTManager,
	authHandler *auth.Handler,
	orderHandler *order.Handler,
	paymentHandler *payment.Handler,
	locationSvc *location.Service,
	dispatchSvc *dispatch.Service,
	rtHub *realtime.Hub,
	aiSvc *ai.Service,
	webDist string,
	openapiPath string,
) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)

	r.Get("/healthz", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := healthCheck(req.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "degraded"})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})

	r.Get("/openapi.yaml", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		http.ServeFile(w, req, openapiPath)
	})

	r.Get("/docs", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Tomato Live API Docs</title>
<link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css"/></head>
<body><div id="swagger-ui"></div>
<script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>SwaggerUIBundle({url:'/openapi.yaml',dom_id:'#swagger-ui'});</script></body></html>`))
	})

	r.Route("/api", func(r chi.Router) {
		if authHandler != nil {
			r.With(limiter.PerIP("auth", 60, time.Minute)).Post("/auth/register", authHandler.Register)
			r.With(limiter.PerIP("auth", 60, time.Minute)).Post("/auth/login", authHandler.Login)
			r.Post("/eval/actors", authHandler.EvalActors)
		}
		if paymentHandler != nil {
			r.Post("/payments/webhook", paymentHandler.Webhook)
		}

		if jwtMgr != nil {
			r.Group(func(r chi.Router) {
				r.Use(jwtMgr.Authenticate)
				r.Use(limiter.PerUser("api", 180, time.Minute))

				if authHandler != nil {
					r.Get("/auth/me", authHandler.Me)
				}
				if orderHandler != nil {
					r.Get("/restaurants", orderHandler.ListRestaurants)
					r.Get("/orders", orderHandler.List)
					r.With(auth.RequireRoles(auth.RoleCustomer)).Post("/orders", orderHandler.Create)
					r.With(auth.RequireRoles(auth.RoleCustomer, auth.RoleAdmin)).Post("/orders/{id}/pay", orderHandler.Pay)
					r.Get("/orders/{id}", orderHandler.Get)
					r.Post("/orders/{id}/status", orderHandler.UpdateStatus)
				}
				if rtHub != nil {
					r.Get("/orders/{id}/track", rtHub.TrackOrder)
				}
				if locationSvc != nil {
					r.With(auth.RequireSelfRider).Post("/riders/{id}/location", locationSvc.UpdateLocation)
				}
				if dispatchSvc != nil {
					r.With(auth.RequireSelfRider).Get("/riders/{id}/offers", dispatchSvc.ListRiderOffers)
					r.With(auth.RequireSelfRider).Post("/riders/{id}/offers/{offerId}/accept", dispatchSvc.AcceptOffer)
					r.With(auth.RequireRoles(auth.RoleAdmin)).Get("/ops/surge", dispatchSvc.OpsSurge)
				}
				if aiSvc != nil {
					r.Post("/support/ask", aiSvc.AskSupport)
					r.With(auth.RequireRoles(auth.RoleAdmin)).Get("/ops/delays", aiSvc.OpsDelays)
				}
			})
		}

		r.NotFound(func(w http.ResponseWriter, req *http.Request) {
			auth.WriteError(w, http.StatusNotFound, "NOT_FOUND", "route not found", nil)
		})
	})

	r.NotFound(spaHandler(webDist))
	return r
}

func spaHandler(distDir string) http.HandlerFunc {
	fileServer := http.FileServer(http.Dir(distDir))
	return func(w http.ResponseWriter, r *http.Request) {
		clean := filepath.Clean(r.URL.Path)
		if strings.HasPrefix(clean, "/api") {
			http.NotFound(w, r)
			return
		}
		fullPath := filepath.Join(distDir, clean)
		if info, err := os.Stat(fullPath); err == nil && !info.IsDir() {
			fileServer.ServeHTTP(w, r)
			return
		}
		indexPath := filepath.Join(distDir, "index.html")
		if _, err := os.Stat(indexPath); err == nil {
			http.ServeFile(w, r, indexPath)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Tomato Live API is running."))
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
