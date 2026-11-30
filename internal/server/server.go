package server

import (
	"context"
	"net/http"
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
	"era/booru/internal/storage"
	embedworker "era/booru/internal/workers/embedworker"
	mediaworker "era/booru/internal/workers/mediaworker"
	"era/booru/internal/workers/tagworker"

	"github.com/riverqueue/river"
)

// Server bundles initialized services and the Gin router.
type Server struct {
	Router  *gin.Engine
	Store   *storage.Store
	Cfg     *config.Config
	Queue   *river.Client[pgx.Tx]
	DBPool  *pgxpool.Pool
	ctx     context.Context
	cancel  context.CancelFunc
	batcher *processing.FrameBatcher
}

// New constructs a Server and starts its background media processor.
func New(ctx context.Context, cfg *config.Config) (*Server, error) {
	store, err := storage.New(cfg.MediaRoot)
	if err != nil {
		return nil, err
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}

	srvCtx, cancel := context.WithCancel(ctx)
	success := false
	defer func() {
		if !success {
			cancel()
		}
	}()
	workers := river.NewWorkers()
	river.AddWorker(workers, &tagworker.SyncWorker{DB: pool})
	river.AddWorker(workers, &tagworker.FitWorker{DB: pool})
	river.AddWorker(workers, &tagworker.RebuildWorker{DB: pool})
	river.AddWorker(workers, &mediaworker.CleanupWorker{Store: store, DB: pool})
	inference := processing.NewInferenceLimiter(cfg.InferenceConcurrency)
	decode := processing.NewLimiter(cfg.DecodeConcurrency)
	river.AddWorker(workers, &mediaworker.ProcessWorker{Store: store, DB: pool, Decode: decode})
	var batcher *processing.FrameBatcher
	if embed.Available() {
		batcher = processing.NewFrameBatcher(srvCtx, inference, cfg.EmbeddingBatchSize, time.Duration(cfg.EmbeddingBatchTargetMS)*time.Millisecond, embed.VisionEmbeddingsRGB24)
		river.AddWorker(workers, &embedworker.ImageEmbedWorker{Store: store, DB: pool, Batcher: batcher, Decode: decode})
	}

	riverClient, err := queue.NewClient(ctx, pool, workers, cfg.IngestConcurrency, cfg.EmbeddingConcurrency)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if err := riverClient.Start(ctx); err != nil {
		pool.Close()
		return nil, err
	}

	r := gin.New()
	r.Use(api.GinLogger(), gin.Recovery(), api.CORSMiddleware())
	r.GET("/health", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.GET("/api/stats", api.MediaStatsHandler(pool))
	api.RegisterMediaRoutes(r, pool, store, riverClient, inference)
	api.RegisterTagRoutes(r, pool)
	api.RegisterAdminRoutes(r, pool, store, riverClient)
	api.RegisterSettingsRoutes(r, pool)
	api.RegisterTagLearningRoutes(r, pool, riverClient)
	api.RegisterStaticRoutes(r)

	s := &Server{
		Router:  r,
		Store:   store,
		Cfg:     cfg,
		Queue:   riverClient,
		DBPool:  pool,
		ctx:     srvCtx,
		cancel:  cancel,
		batcher: batcher,
	}
	success = true
	return s, nil
}

// Run starts serving using Gin's Run.
func (s *Server) Run(ctx context.Context, addr string) error {
	httpServer := &http.Server{Addr: addr, Handler: s.Router}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()
	return httpServer.ListenAndServe()
}

// Close shuts down background resources.
func (s *Server) Close() {
	s.cancel()
	if s.Queue != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.Queue.Stop(ctx)
	}
	if s.batcher != nil {
		s.batcher.Wait()
	}
	if s.DBPool != nil {
		s.DBPool.Close()
	}
}
