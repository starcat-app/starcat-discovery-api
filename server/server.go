// Package server 导出 discovery-api 的可装配 HTTP 服务。
//
// 单仓部署走 cmd/server；聚合部署（starcat-api）import 本包并挂到网关。
// 业务实现仍在 internal/，本包负责配置装配、路由、sync scheduler 与 star-history 生命周期。
package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	kitmetrics "github.com/starcat-app/starcat-api-kit/metrics"
	"github.com/starcat-app/starcat-discovery-api/internal/awesome"
	"github.com/starcat-app/starcat-discovery-api/internal/config"
	"github.com/starcat-app/starcat-discovery-api/internal/github"
	"github.com/starcat-app/starcat-discovery-api/internal/handler"
	"github.com/starcat-app/starcat-discovery-api/internal/ingest"
	"github.com/starcat-app/starcat-discovery-api/internal/linuxdo"
	"github.com/starcat-app/starcat-discovery-api/internal/middleware"
	"github.com/starcat-app/starcat-discovery-api/internal/scheduler"
	"github.com/starcat-app/starcat-discovery-api/internal/starhistory"
	"github.com/starcat-app/starcat-discovery-api/internal/store"
	"github.com/starcat-app/starcat-discovery-api/internal/tokenpool"
	"github.com/starcat-app/starcat-discovery-api/internal/version"
	"github.com/starcat-app/starcat-discovery-api/internal/xprojects"
)

const defaultPort = "5006"

// Service 是已装配的 discovery HTTP 服务。
type Service struct {
	cfg                config.Config
	handler            http.Handler
	store              *store.SQLiteStore
	scheduler          *scheduler.Scheduler
	linuxDoScheduler   *scheduler.LinuxDoScheduler
	xProjectsCron      *cron.Cron
	xProjectsCancel    context.CancelFunc
	starHistoryService *starhistory.Service
	metrics            *kitmetrics.Collector

	closeOnce sync.Once
}

// Name 返回聚合网关识别用的稳定服务名。
func Name() string { return "discovery" }

// DefaultPort 返回单仓默认监听端口。
func DefaultPort() string { return defaultPort }

// FromEnv 从环境变量装配服务（缺失必填项时返回 error）。
func FromEnv() (*Service, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	return New(cfg)
}

// New 按配置装配服务；若 SyncEnabled 则启动 cron。
func New(cfg config.Config) (*Service, error) {
	if cfg.Port == "" {
		cfg.Port = defaultPort
	}
	if cfg.MetricsStoreFile == "" {
		cfg.MetricsStoreFile = ":memory:"
	}

	apiAuth := middleware.NewBearerAuth("api", cfg.APIKeys)
	adminAuth := middleware.NewBearerAuth("admin", cfg.AdminAPIKeys)

	sqliteStore, err := store.NewSQLiteStore(context.Background(), cfg.StoreFile)
	if err != nil {
		return nil, fmt.Errorf("initialize SQLite: %w", err)
	}
	metricsStore, err := kitmetrics.OpenSQLite(cfg.MetricsStoreFile)
	if err != nil {
		_ = sqliteStore.Close()
		return nil, fmt.Errorf("initialize metrics SQLite: %w", err)
	}
	metricsCollector, err := kitmetrics.NewCollector(kitmetrics.Config{Service: Name(), Store: metricsStore})
	if err != nil {
		_ = metricsStore.Close()
		_ = sqliteStore.Close()
		return nil, fmt.Errorf("initialize metrics collector: %w", err)
	}
	metricsHandler := kitmetrics.NewHandler(Name(), metricsCollector.Store())

	pool := tokenpool.New(cfg.GitHubTokens)
	githubClient := github.NewClient(pool, cfg.RateLimitFloor)
	xProjectsService, xScheduler, xCancel, err := assembleXProjects(cfg, sqliteStore, githubClient)
	if err != nil {
		_ = metricsCollector.Close()
		_ = sqliteStore.Close()
		return nil, err
	}
	xProjectsHandler := handler.NewXProjectsHandler(sqliteStore, xProjectsService)
	ingestService := ingest.NewService(sqliteStore, githubClient, cfg.FeedTargetSize)
	discoveryHandler := handler.NewDiscoveryHandler(sqliteStore)
	bulkCache := handler.NewBulkCache(time.Duration(cfg.CacheTTLSeconds) * time.Second)
	// Awesome 复用现有 CACHE_TTL_SECONDS 运维入口，并用独立容量上限保护进程内存。
	awesomeCache := handler.NewAwesomeResponseCache(
		time.Duration(cfg.CacheTTLSeconds)*time.Second,
		64,
		64<<20,
	)
	awesomeService := awesome.NewService(sqliteStore, githubClient, awesomeCache)
	awesomeHandler := handler.NewAwesomeHandler(awesomeService, awesomeCache)
	awesomeAdminHandler := handler.NewAwesomeAdminHandler(awesomeService)
	linuxDoCache := handler.NewLinuxDoResponseCache(30 * time.Minute)
	linuxDoService := linuxdo.NewService(sqliteStore, githubClient, cfg.LinuxDoEnabled, linuxDoCache)
	linuxDoHandler := handler.NewLinuxDoHandler(linuxDoService, linuxDoCache)

	var starHistoryService *starhistory.Service
	if cfg.StarHistoryEnabled {
		runner, runnerErr := starhistory.NewAuthorizedBigQueryRESTRunner(
			context.Background(),
			[]byte(cfg.GCPCredentialsJSON),
		)
		if runnerErr != nil {
			_ = metricsCollector.Close()
			_ = sqliteStore.Close()
			return nil, fmt.Errorf("initialize BigQuery credentials: %w", runnerErr)
		}
		provider, providerErr := starhistory.NewGHArchiveBigQueryProvider(cfg.GCPProjectID, runner)
		if providerErr != nil {
			_ = metricsCollector.Close()
			_ = sqliteStore.Close()
			return nil, fmt.Errorf("initialize star history provider: %w", providerErr)
		}
		starHistoryService, err = starhistory.NewService(
			sqliteStore,
			provider,
			starhistory.ServiceConfig{
				CacheTTL:           time.Duration(cfg.StarHistoryCacheTTL) * time.Second,
				NegativeCacheTTL:   time.Duration(cfg.StarHistoryNegativeTTL) * time.Second,
				BuildTimeout:       time.Duration(cfg.StarHistoryBuildTimeout) * time.Second,
				WorkerConcurrency:  cfg.StarHistoryWorkers,
				QueueCapacity:      cfg.StarHistoryQueue,
				MaximumPoints:      cfg.StarHistoryMaxPoints,
				MaximumBytesBilled: cfg.BigQueryMaxBytesBilled,
				DailyMaximumBytes:  cfg.StarHistoryDailyBudget,
			},
		)
		if err != nil {
			_ = metricsCollector.Close()
			_ = sqliteStore.Close()
			return nil, fmt.Errorf("initialize star history service: %w", err)
		}
	}

	starHistoryHandler := handler.NewStarHistoryHandler(
		starHistoryService,
		githubClient,
		cfg.StarHistoryEnabled,
	)

	var sch *scheduler.Scheduler
	var linuxDoScheduler *scheduler.LinuxDoScheduler
	if cfg.SyncEnabled {
		sch = scheduler.New(ingestService, cfg.SyncCron, cfg.FullSyncCron, bulkCache, awesomeService)
		sch.Start()
	}
	if cfg.LinuxDoEnabled {
		linuxDoScheduler = scheduler.NewLinuxDo(linuxDoService)
		linuxDoScheduler.Start()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthzHandler)
	mux.Handle("GET /api/v1/ping", apiAuth.Wrap(handler.HandlePingV1(version.Service, version.Version)))
	mux.Handle("GET /api/v1/discovery/feed", apiAuth.Wrap(http.HandlerFunc(discoveryHandler.HandleFeed)))
	mux.Handle("GET /api/v1/discovery/categories/most-popular", apiAuth.Wrap(http.HandlerFunc(discoveryHandler.HandleMostPopular)))
	mux.Handle("GET /api/v1/discovery/categories/new-releases", apiAuth.Wrap(http.HandlerFunc(discoveryHandler.HandleNewReleases)))
	mux.Handle("GET /api/v1/discovery/summary", apiAuth.Wrap(http.HandlerFunc(discoveryHandler.HandleSummary)))
	mux.Handle("GET /api/v1/discovery/bulk", apiAuth.Wrap(discoveryHandler.HandleBulk(bulkCache)))
	mux.Handle("GET /api/v1/discovery/linuxdo/bulk", apiAuth.Wrap(http.HandlerFunc(linuxDoHandler.HandlePublic)))
	mux.Handle("GET /api/v1/discovery/linuxdo/provenance", apiAuth.Wrap(http.HandlerFunc(linuxDoHandler.HandlePublic)))
	mux.Handle("GET /api/v1/discovery/linuxdo/repos/{gh_repo_id}/topics", apiAuth.Wrap(http.HandlerFunc(linuxDoHandler.HandlePublic)))
	mux.Handle("GET /api/v1/discovery/x-projects/bulk", apiAuth.Wrap(http.HandlerFunc(xProjectsHandler.Catalog)))
	mux.Handle("GET /api/v1/discovery/x-projects/repos/{gh_repo_id}/sources", apiAuth.Wrap(http.HandlerFunc(xProjectsHandler.Sources)))
	mux.Handle("POST /internal/sync/x-projects", adminAuth.Wrap(http.HandlerFunc(xProjectsHandler.Sync)))
	mux.Handle("POST /internal/sync/linuxdo", adminAuth.Wrap(http.HandlerFunc(linuxDoHandler.HandleSync)))
	mux.Handle("GET /internal/discovery/linuxdo/candidates", adminAuth.Wrap(http.HandlerFunc(linuxDoHandler.HandleCandidates)))
	mux.Handle("GET /api/v1/discovery/languages", apiAuth.Wrap(http.HandlerFunc(discoveryHandler.HandleLanguages)))
	mux.Handle("GET /api/v1/discovery/topics", apiAuth.Wrap(http.HandlerFunc(discoveryHandler.HandleTopics)))
	mux.Handle("GET /api/v1/discovery/platforms", apiAuth.Wrap(http.HandlerFunc(discoveryHandler.HandlePlatforms)))
	mux.Handle("GET /api/v1/discovery/awesome/sources", apiAuth.Wrap(http.HandlerFunc(awesomeHandler.HandleSources)))
	mux.Handle("GET /api/v1/discovery/awesome/sources/{source_id}/entries", apiAuth.Wrap(http.HandlerFunc(awesomeHandler.HandleEntries)))
	mux.Handle(
		"GET /api/v1/repos/{owner}/{repo}/star-history",
		apiAuth.Wrap(http.HandlerFunc(starHistoryHandler.HandleStarHistory)),
	)
	mux.Handle("GET /internal/discovery/trending-candidates", adminAuth.Wrap(http.HandlerFunc(discoveryHandler.HandleTrending)))
	mux.Handle("GET /internal/stats", apiAuth.Wrap(handler.HandleOperationalStats(sqliteStore)))
	mux.Handle("GET /internal/sync-runs", adminAuth.Wrap(handler.HandleSyncRuns(sqliteStore)))
	mux.Handle("GET /internal/metrics/summary", apiAuth.Wrap(http.HandlerFunc(metricsHandler.HandleSummary)))
	mux.Handle("GET /internal/metrics/timeseries", apiAuth.Wrap(http.HandlerFunc(metricsHandler.HandleTimeseries)))
	mux.Handle("GET /internal/metrics/routes", apiAuth.Wrap(http.HandlerFunc(metricsHandler.HandleRoutes)))
	mux.Handle("GET /internal/metrics/status-codes", apiAuth.Wrap(http.HandlerFunc(metricsHandler.HandleStatusCodes)))
	mux.Handle("POST /internal/sync/discovery", adminAuth.Wrap(handler.HandleAdminSyncDiscovery(ingestService, bulkCache)))
	mux.Handle("GET /internal/discovery/awesome/sources", adminAuth.Wrap(http.HandlerFunc(awesomeAdminHandler.HandleList)))
	mux.Handle("POST /internal/discovery/awesome/sources", adminAuth.Wrap(http.HandlerFunc(awesomeAdminHandler.HandleCreate)))
	mux.Handle("PATCH /internal/discovery/awesome/sources/{source_id}", adminAuth.Wrap(http.HandlerFunc(awesomeAdminHandler.HandleUpdate)))
	mux.Handle("POST /internal/discovery/awesome/sources/{source_id}/sync", adminAuth.Wrap(http.HandlerFunc(awesomeAdminHandler.HandleSync)))
	mux.Handle("POST /internal/discovery/awesome/sources/{source_id}/publish", adminAuth.Wrap(http.HandlerFunc(awesomeAdminHandler.HandlePublish)))
	mux.Handle("POST /internal/discovery/awesome/sources/{source_id}/archive", adminAuth.Wrap(http.HandlerFunc(awesomeAdminHandler.HandleArchive)))
	mux.Handle("GET /internal/discovery/awesome/sources/{source_id}/sync-runs", adminAuth.Wrap(http.HandlerFunc(awesomeAdminHandler.HandleSyncRuns)))

	log.Printf("starcat-discovery-api %s endpoints ready", version.Version)
	if xScheduler != nil {
		xScheduler.Start()
	}

	return &Service{
		cfg:                cfg,
		handler:            metricsCollector.Wrap(middleware.CORS(mux)),
		store:              sqliteStore,
		scheduler:          sch,
		linuxDoScheduler:   linuxDoScheduler,
		xProjectsCron:      xScheduler,
		xProjectsCancel:    xCancel,
		starHistoryService: starHistoryService,
		metrics:            metricsCollector,
	}, nil
}

// Handler 返回已包 CORS 的根 handler。
func (s *Service) Handler() http.Handler { return s.handler }

// Addr 返回建议监听地址。
func (s *Service) Addr() string { return ":" + s.cfg.Port }

// Close 停止 scheduler / star-history 并关闭 SQLite。
func (s *Service) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		if s.scheduler != nil {
			s.scheduler.Stop()
		}
		if s.linuxDoScheduler != nil {
			s.linuxDoScheduler.Stop()
		}
		if s.xProjectsCron != nil {
			s.xProjectsCancel()
			<-s.xProjectsCron.Stop().Done()
		}
		if s.starHistoryService != nil {
			s.starHistoryService.Close()
		}
		if s.store != nil {
			closeErr = s.store.Close()
		}
		if s.metrics != nil {
			if err := s.metrics.Close(); closeErr == nil {
				closeErr = err
			}
		}
	})
	return closeErr
}

// assembleXProjects does not create a collector without explicit authorization
// and bounded inputs; an additional cron value opts into recurring paid calls.
func assembleXProjects(cfg config.Config, database *store.SQLiteStore, gitHub *github.Client) (*xprojects.Service, *cron.Cron, context.CancelFunc, error) {
	if !cfg.XProjectsEnabled {
		if cfg.XProjectsCron != "" {
			return nil, nil, nil, fmt.Errorf("X_PROJECTS_SYNC_CRON requires X_PROJECTS_COLLECTION_ENABLED")
		}
		return xprojects.NewService(database, nil), nil, nil, nil
	}
	if cfg.XProjectsBearerToken == "" || len(cfg.XProjectsAccounts) == 0 ||
		cfg.XProjectsRetentionHours <= 0 || cfg.XProjectsRetentionHours > 24*365 {
		return nil, nil, nil, fmt.Errorf("X collection requires a bearer token, allowlist and explicit retention")
	}
	collector, err := xprojects.NewCollector(xprojects.NewTimelineClient(cfg.XProjectsBearerToken), gitHub, cfg.XProjectsAccounts,
		time.Duration(cfg.XProjectsRetentionHours)*time.Hour, cfg.XProjectsMaxPages)
	if err != nil {
		return nil, nil, nil, err
	}
	service := xprojects.NewService(database, collector)
	if cfg.XProjectsCron == "" {
		return service, nil, nil, nil
	}
	schedule, err := cron.ParseStandard(cfg.XProjectsCron)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("invalid X_PROJECTS_SYNC_CRON: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	scheduler := cron.New(cron.WithLocation(time.UTC), cron.WithChain(cron.SkipIfStillRunning(cron.DefaultLogger)))
	scheduler.Schedule(schedule, cron.FuncJob(func() {
		run, stop := context.WithTimeout(ctx, xprojects.RunTimeout)
		defer stop()
		revision, err := service.Sync(run)
		if err != nil {
			log.Print("[scheduler] X project collection did not publish; previous catalog retained")
		} else {
			log.Printf("[scheduler] X project catalog published revision=%d", revision)
		}
	}))
	return service, scheduler, cancel, nil
}

func healthzHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}
