package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/mail"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-chi/httprate"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/001_subscribers.sql
var migrationSubscribers string

//go:embed migrations/002_previews.sql
var migrationPreviews string

//go:embed migrations/003_previews_comment.sql
var migrationPreviewsComment string

//go:embed migrations/004_preview_expired_status.sql
var migrationPreviewExpired string

//go:embed migrations/005_repo_secrets.sql
var migrationRepoSecrets string

//go:embed migrations/006_build_logs.sql
var migrationBuildLogs string

//go:embed migrations/007_kube_operations.sql
var migrationKubeOperations string

//go:embed migrations/008_kube_operation_order.sql
var migrationKubeOperationOrder string

//go:embed migrations/009_kube_pr_snapshot.sql
var migrationKubePRSnapshot string

//go:embed migrations/010_kube_github_deliveries.sql
var migrationKubeGitHubDeliveries string

//go:embed migrations/011_kube_github_delivery_time.sql
var migrationKubeGitHubDeliveryTime string

//go:embed migrations/012_kube_owner_preview_order.sql
var migrationKubeOwnerPreviewOrder string

//go:embed migrations/013_kube_owner_preview_commit.sql
var migrationKubeOwnerPreviewCommit string

//go:embed migrations/014_owner_preview_head.sql
var migrationOwnerPreviewHead string

const maxEmailLen = 254

type subscribeReq struct {
	Email string `json:"email"`
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "preview-relay":
			log.Fatal(serveDockerPreviewRelay(os.Args[2:]))
		case "preview-relay-health":
			if err := checkDockerPreviewRelay(os.Args[2:]); err != nil {
				log.Fatal(err)
			}
			return
		}
	}

	monitor, err := newErrorMonitor(os.Getenv("SENTRY_DSN"), getenv("SENTRY_ENVIRONMENT", "production"), os.Getenv("SENTRY_RELEASE"))
	if err != nil {
		log.Print("error monitoring disabled: invalid Sentry configuration")
	} else if monitor != nil {
		log.Print("error monitoring enabled")
	}
	defer monitor.flush()

	dsn := mustEnv("DATABASE_URL")
	allowedOrigin := mustEnv("ALLOWED_ORIGIN")
	githubSecret := []byte(mustEnv("GITHUB_WEBHOOK_SECRET"))
	// HATCH_ALLOWED_OWNERS is a comma-separated allowlist of GitHub owners
	// whose repos are authorised to trigger builds. The `hatchpr` App is
	// public on GitHub's marketplace; without this allowlist any stranger
	// could install it on their repo and run arbitrary Dockerfiles on our
	// host. An empty value denies every webhook and is almost certainly a
	// misconfiguration — we fail fast on startup instead of silently
	// accepting nothing.
	allowedOwners := parseAllowedOwners(mustEnv("HATCH_ALLOWED_OWNERS"))
	if len(allowedOwners) == 0 {
		log.Fatalf("HATCH_ALLOWED_OWNERS must list at least one owner (csv)")
	}
	ownerCommandOnly, err := strconv.ParseBool(getenv("HATCH_PREVIEW_OWNER_ONLY", "false"))
	if err != nil {
		log.Fatal("HATCH_PREVIEW_OWNER_ONLY must be a boolean")
	}
	hatchNetwork := getenv("HATCH_NETWORK", "hatch_public")
	hatchDomain := getenv("HATCH_DOMAIN", "localhost")
	// Bot handle used to detect @mentions in PR comments (issue_comment
	// webhook). Defaults to the public app slug.
	botHandle := getenv("HATCH_BOT_HANDLE", "hatchpr")
	port := getenv("PORT", "8080")
	ttlHours := getenvInt("PREVIEW_TTL_HOURS", 168)
	reaperMinutes := getenvInt("PREVIEW_REAPER_INTERVAL_MINUTES", 60)
	// Cap parallel deploys to keep sunny from thrashing when a burst of
	// PR events lands (reopens, synchronises, or a collaborator opening
	// many PRs at once). Excess calls queue on Deployer.deploySem.
	maxConcurrent := getenvInt("HATCH_MAX_CONCURRENT_DEPLOYS", 3)

	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}
	defer pool.Close()

	if err := waitDB(ctx, pool); err != nil {
		log.Fatalf("db ping: %v", err)
	}
	for _, m := range []string{migrationSubscribers, migrationPreviews, migrationPreviewsComment, migrationPreviewExpired, migrationRepoSecrets, migrationBuildLogs, migrationKubeOperations, migrationKubeOperationOrder, migrationKubePRSnapshot, migrationKubeGitHubDeliveries, migrationKubeGitHubDeliveryTime, migrationKubeOwnerPreviewOrder, migrationKubeOwnerPreviewCommit, migrationOwnerPreviewHead} {
		if _, err := pool.Exec(ctx, m); err != nil {
			log.Fatalf("migration: %v", err)
		}
	}

	deployer, err := NewDeployer(pool, hatchNetwork, hatchDomain, maxConcurrent)
	if err != nil {
		log.Fatalf("deployer init: %v", err)
	}
	switch runtime := getenv("HATCH_RUNTIME", "docker"); runtime {
	case "docker":
		inspectCtx, cancel := context.WithTimeout(rootCtx, 15*time.Second)
		if err := deployer.checkDockerResourceSupport(inspectCtx); err != nil {
			cancel()
			log.Fatalf("Docker preview resources: %v", err)
		}
		info, err := deployer.inspectDockerImage(inspectCtx, getenv("HATCH_DOCKER_RELAY_IMAGE", "hatch-api:local"))
		if err != nil {
			cancel()
			log.Fatalf("HATCH_DOCKER_RELAY_IMAGE must be a locally available Hatch API image: %v", err)
		}
		deployer.relayImage = info.ID
		deployer.dockerReadonlyPaths, err = deployer.prepareDockerPreviewStorage(inspectCtx)
		cancel()
		if err != nil {
			log.Fatalf("Docker preview storage: %v", err)
		}
		deployer.trustLocalDockerBuilds, err = strconv.ParseBool(getenv("HATCH_TRUST_LOCAL_DOCKER_BUILDS", "false"))
		if err != nil {
			log.Fatal("HATCH_TRUST_LOCAL_DOCKER_BUILDS must be a boolean")
		}
		if os.Getenv("HATCH_BUILDKIT_ADDR") != "" {
			deployer.kubeBuilder, err = newRemoteBuilder(false)
			if err != nil {
				log.Fatalf("Docker preview builder: %v", err)
			}
		}
	case "kubernetes":
		deployer.kube, err = newKubeRuntime()
		if err != nil {
			log.Fatalf("Kubernetes runtime: %v", err)
		}
		deployer.kubeBuilder, err = newRemoteBuilder(true)
		if err != nil {
			log.Fatalf("Kubernetes builder: %v", err)
		}
	default:
		log.Fatalf("unknown HATCH_RUNTIME %q", runtime)
	}

	var appClient *AppClient
	if strings.EqualFold(getenv("GITHUB_APP_ENABLED", "false"), "true") {
		appIDStr := mustEnv("GITHUB_APP_ID")
		appID, err := strconv.ParseInt(appIDStr, 10, 64)
		if err != nil {
			log.Fatalf("invalid GITHUB_APP_ID: %v", err)
		}
		pemPath := getenv("GITHUB_APP_PRIVATE_KEY_PATH", "/app/secrets/github-app.pem")
		appClient, err = NewAppClient(appID, pemPath)
		if err != nil {
			log.Fatalf("github app init: %v", err)
		}
		log.Printf("github app integration enabled (app_id=%d)", appID)
	} else {
		log.Printf("github app integration disabled")
	}

	deployer.SetNotifier(&prNotifier{pool: pool, app: appClient})
	deployer.SetAppClient(appClient)
	deployer.previewOwnerOnly = ownerCommandOnly
	deployer.monitor = monitor

	reconcileCtx, reconcileCancel := context.WithTimeout(rootCtx, 30*time.Second)
	if err := deployer.Reconcile(reconcileCtx, pool); err != nil {
		log.Printf("reconcile failed (non-fatal): %v", err)
	}
	reconcileCancel()

	deployer.StartTTLReaper(rootCtx, pool,
		time.Duration(ttlHours)*time.Hour,
		time.Duration(reaperMinutes)*time.Minute)
	if deployer.kube != nil {
		deployer.startKubeWorkers(rootCtx, maxConcurrent)
	}

	r := chi.NewRouter()
	clientIP, err := proxyClientIPMiddleware(os.Getenv("HATCH_TRUSTED_PROXY_CIDRS"))
	if err != nil {
		log.Fatalf("trusted proxies: %v", err)
	}
	r.Use(clientIP)
	r.Use(middleware.Recoverer)
	r.Use(monitor.httpErrors)
	r.Use(middleware.Timeout(10 * time.Second))
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins: []string{allowedOrigin},
		AllowedMethods: []string{"GET", "POST", "DELETE", "OPTIONS"},
		AllowedHeaders: []string{"Content-Type", "Authorization"},
		MaxAge:         300,
	}))

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if rootCtx.Err() != nil || pool.Ping(ctx) != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	r.Group(func(r chi.Router) {
		r.Use(httprate.Limit(5, time.Minute, httprate.WithKeyFuncs(previewRateKey)))
		r.Post("/api/subscribe", subscribeHandler(pool))
	})

	r.Group(func(r chi.Router) {
		r.Use(httprate.Limit(60, time.Minute, httprate.WithKeyFuncs(previewRateKey)))
		r.Get("/api/subscribers/count", countHandler(pool))
	})

	webhookSource, err := githubWebhookSourceMiddleware(os.Getenv("HATCH_GITHUB_WEBHOOK_CIDRS"))
	if err != nil {
		log.Fatalf("GitHub webhook source ranges: %v", err)
	}
	r.With(webhookSource).Post("/api/github/webhook", githubWebhookHandler(pool, githubSecret, deployer, appClient, allowedOwners, botHandle, ownerCommandOnly))

	// Secret store — gated by HATCH_ADMIN_TOKEN (bearer). See secrets_handlers.go.
	r.Route("/api/secrets", func(r chi.Router) {
		r.Use(requireAdminToken)
		r.Use(httprate.Limit(30, time.Minute, httprate.WithKeyFuncs(previewRateKey)))
		r.Post("/", upsertSecretHandler(pool))
		r.Get("/", listSecretsHandler(pool))
		r.Delete("/", deleteSecretHandler(pool))
		r.Get("/export", exportSecretsHandler(pool))
		r.Post("/import", importSecretsHandler(pool))
	})

	// Preview admin endpoints — gated by HATCH_ADMIN_TOKEN. See previews_handlers.go.
	r.Route("/api/previews", func(r chi.Router) {
		r.Use(requireAdminToken)
		r.Use(httprate.Limit(30, time.Minute, httprate.WithKeyFuncs(previewRateKey)))
		r.Get("/", listPreviewsHandler(pool))
		r.Get("/{owner}/{repo}/{pr}/logs", previewLogsHandler(pool, deployer))
		r.Get("/{owner}/{repo}/{pr}/logs/stream", previewLogsStreamHandler(pool, deployer))
		r.Post("/{owner}/{repo}/{pr}/redeploy", previewRedeployHandler(pool, deployer))
		r.Delete("/{owner}/{repo}/{pr}", previewDestroyHandler(pool, deployer))
	})

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.Printf("hatch api listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
		close(serverErr)
	}()

	select {
	case <-rootCtx.Done():
		log.Printf("shutdown signal received")
	case err := <-serverErr:
		if err != nil {
			log.Fatalf("server error: %v", err)
		}
		return
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown: %v", err)
	}

	// Drain in-flight async Deploy/Destroy goroutines triggered by past
	// webhooks. We give them a bounded window — a full build can take 25min
	// and we don't want SIGTERM to hang forever — but cutting them off
	// immediately would leave orphan containers / images on the host.
	deployShutdownCtx, deployCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer deployCancel()
	if err := deployer.Shutdown(deployShutdownCtx); err != nil {
		log.Printf("deployer shutdown: in-flight builds did not drain in time: %v", err)
	}

	log.Printf("hatch api stopped")
}

func getenvInt(k string, def int) int {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		log.Printf("invalid %s=%q, using default %d", k, v, def)
		return def
	}
	return n
}

func subscribeHandler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body subscribeReq
		dec := json.NewDecoder(maxRequestBody(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			http.Error(w, "invalid subscription request", http.StatusBadRequest)
			return
		}

		email := strings.ToLower(strings.TrimSpace(body.Email))
		if !validEmail(email) {
			http.Error(w, "invalid email address", http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()

		_, err := pool.Exec(ctx,
			`INSERT INTO subscribers (email) VALUES ($1) ON CONFLICT (email) DO NOTHING`,
			email,
		)
		if err != nil {
			log.Printf("insert failed: %v", err)
			http.Error(w, "subscription unavailable", http.StatusServiceUnavailable)
			return
		}
		writeOK(w)
	}
}

func countHandler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		var n int64
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM subscribers`).Scan(&n); err != nil {
			log.Printf("count failed: %v", err)
			n = 0
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=30")
		_ = json.NewEncoder(w).Encode(map[string]int64{"count": n})
	}
}

func validEmail(s string) bool {
	if s == "" || len(s) > maxEmailLen {
		return false
	}
	addr, err := mail.ParseAddress(s)
	if err != nil {
		return false
	}
	return addr.Address == s && strings.Contains(s, ".")
}

func writeOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func waitDB(ctx context.Context, pool *pgxpool.Pool) error {
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := pool.Ping(ctx); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(time.Second)
	}
	if lastErr == nil {
		lastErr = errors.New("timeout")
	}
	return lastErr
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("missing env: %s", k)
	}
	return v
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
