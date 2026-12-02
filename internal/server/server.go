package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"era/booru/internal/api"
	"era/booru/internal/config"
	"era/booru/internal/db"
	embed "era/booru/internal/embeddings"
	"era/booru/internal/processing"
	"era/booru/internal/queue"
	"era/booru/internal/search"
	"era/booru/internal/storage"
	embedworker "era/booru/internal/workers/embedworker"
	mediaworker "era/booru/internal/workers/mediaworker"
	"era/booru/internal/workers/tagworker"

	"github.com/riverqueue/river"
)

// Server bundles initialized services and the Gin router.
type Server struct {
	Router    *gin.Engine
	Store     *storage.Store
	Cfg       *config.Config
	Queue     *river.Client[pgx.Tx]
	DBPool    *pgxpool.Pool
	Engine    *embed.Engine
	cancel    context.CancelFunc
	batcher   *processing.FrameBatcher
	tagRunner *tagworker.Runner
	closeOnce sync.Once
	closeErr  error
	modelDone <-chan struct{}
}

// New constructs a Server and starts its background media processor.
func New(ctx context.Context, cfg *config.Config) (*Server, error) {
	processing.ConfigureThreads(cfg.VipsConcurrency, cfg.FFmpegThreads)
	store, err := storage.New(cfg.MediaRoot)
	if err != nil {
		return nil, err
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}

	workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var batcher *processing.FrameBatcher
	var tagRunner *tagworker.Runner
	success := false
	defer func() {
		if !success {
			cancel()
			tagRunner.Wait()
			if batcher != nil {
				batcher.Wait()
			}
			pool.Close()
		}
	}()
	engine := embed.NewEngine(cfg.OnnxIntraThreads)
	var vectorStore *search.VectorStore
	if cfg.VectorSearchCache {
		vectorStore = search.NewVectorStore()
	}
	filterCache := api.NewHiddenFilterCache()
	tagScorer := db.NewTagScorer(pool)
	tagRunner = tagworker.NewRunner(pool, tagworker.WithScorer(tagScorer, func() []string {
		if id := engine.ActiveProfile().ID; id != "" {
			return []string{id}
		}
		return nil
	}))
	workers := river.NewWorkers()
	river.AddWorker(workers, &tagworker.RebuildWorker{
		DB:     pool,
		Runner: tagRunner,
		ActiveProfile: func() (string, int) {
			p := engine.ActiveProfile()
			return p.ID, p.Dimensions
		},
	})
	river.AddWorker(workers, &mediaworker.CleanupWorker{Store: store, DB: pool})
	river.AddWorker(workers, &mediaworker.RepairWorker{Store: store, DB: pool, TagSync: tagRunner, EmbedEnabled: engine.Available()})
	inference := processing.NewInferenceLimiter(cfg.InferenceConcurrency)
	decode := processing.NewLimiter(cfg.DecodeConcurrency)
	river.AddWorker(workers, &mediaworker.ProcessWorker{Store: store, DB: pool, Decode: decode, TagSync: tagRunner, EmbedEnabled: engine.Available()})
	if engine.Available() {
		batcher = processing.NewFrameBatcher(workCtx, inference, cfg.EmbeddingBatchSize, time.Duration(cfg.EmbeddingBatchTargetMS)*time.Millisecond, engine.NormalizeVisionFrame, engine.VisionEmbeddingsNormalized)
		river.AddWorker(workers, &embedworker.ImageEmbedWorker{Store: store, DB: pool, Engine: engine, Batcher: batcher, Decode: decode, TagSync: tagRunner})
	}

	riverClient, err := queue.NewClient(ctx, pool, workers, cfg.IngestConcurrency, cfg.EmbeddingConcurrency)
	if err != nil {
		return nil, err
	}
	if err := riverClient.Start(workCtx); err != nil {
		return nil, err
	}
	tagRunner.Start(workCtx)

	r := gin.New()
	r.Use(api.GinLogger(), gin.Recovery(), api.CORSMiddleware())
	health := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	ready := func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
		defer cancel()
		if !engine.Ready() || pool.Ping(ctx) != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Status(http.StatusNoContent)
	}
	r.GET("/health", health)
	r.HEAD("/health", health)
	r.GET("/ready", ready)
	r.HEAD("/ready", ready)
	r.GET("/api/stats", api.MediaStatsHandler(pool))
	api.RegisterMediaRoutes(r, pool, store, riverClient, engine, vectorStore, inference, tagRunner, filterCache, cfg.MaxUploadBytes, cfg.DevMode)
	api.RegisterTagRoutes(r, pool, engine, vectorStore)
	api.RegisterAdminRoutes(r, pool, riverClient, tagRunner, cfg.MetadataImport)
	api.RegisterSettingsRoutes(r, pool, filterCache)
	api.RegisterTagLearningRoutes(r, pool, riverClient, tagRunner, tagScorer, engine)
	api.RegisterStaticRoutes(r, cfg.DevMode)

	s := &Server{
		Router:    r,
		Store:     store,
		Cfg:       cfg,
		Queue:     riverClient,
		DBPool:    pool,
		Engine:    engine,
		cancel:    cancel,
		batcher:   batcher,
		tagRunner: tagRunner,
	}
	success = true
	return s, nil
}

// Run serves HTTP while the models load and waits for HTTP shutdown.
func (s *Server) Run(ctx context.Context, addr string) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return s.serve(ctx, listener)
}

func (s *Server) serve(ctx context.Context, listener net.Listener) error {
	httpServer := &http.Server{
		Handler:           s.Router,
		ReadHeaderTimeout: config.ReadHeaderTimeout,
		IdleTimeout:       config.IdleTimeout,
	}
	served := make(chan error, 1)
	go func() {
		served <- httpServer.Serve(listener)
	}()

	runCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	if s.Engine != nil && s.Engine.Available() {
		initialized := make(chan struct{})
		s.modelDone = initialized
		var modelCfg config.ModelConfig
		if s.Cfg != nil {
			modelCfg = s.Cfg.Model
		}
		go func() {
			defer close(initialized)
			modelCtx, cancel := context.WithTimeout(runCtx, 15*time.Minute)
			defer cancel()
			if err := s.Engine.Initialize(modelCtx, modelCfg); err != nil && runCtx.Err() == nil {
				stop(fmt.Errorf("initialize embeddings: %w", err))
			}
		}()
	}

	var serveErr error
	serveExited := false
	select {
	case serveErr = <-served:
		serveExited = true
	case <-runCtx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	shutdownErr := httpServer.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		shutdownErr = errors.Join(shutdownErr, httpServer.Close())
	}
	if !serveExited {
		serveErr = <-served
	}
	if !errors.Is(serveErr, http.ErrServerClosed) {
		shutdownErr = errors.Join(shutdownErr, serveErr)
	}
	cause := context.Cause(runCtx)
	if cause != context.Canceled {
		shutdownErr = errors.Join(shutdownErr, cause)
	}
	return shutdownErr
}

// Close shuts down background resources.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := s.Queue.Stop(ctx)
		cancel()
		if err != nil {
			forceCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			forceErr := s.Queue.StopAndCancel(forceCtx)
			cancel()
			if forceErr != nil {
				s.closeErr = errors.Join(s.closeErr, fmt.Errorf("stop River workers: %w", forceErr))
			}
		}
		s.cancel()
		s.tagRunner.Wait()
		if s.batcher != nil {
			s.batcher.Wait()
		}
		if s.modelDone != nil {
			<-s.modelDone
			if s.Engine != nil {
				s.closeErr = errors.Join(s.closeErr, s.Engine.Close())
			}
		}
		s.DBPool.Close()
	})
	return s.closeErr
}
