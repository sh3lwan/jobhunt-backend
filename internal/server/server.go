package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sh3lwan/jobhunter/internal/handlers"
	"github.com/sh3lwan/jobhunter/internal/middleware"
	"github.com/sh3lwan/jobhunter/internal/mq"
	"github.com/sh3lwan/jobhunter/internal/repository"
	"github.com/sh3lwan/jobhunter/internal/router"
	"github.com/sh3lwan/jobhunter/internal/schedular"
	"github.com/sh3lwan/jobhunter/internal/services"
)

type Config struct {
	Addr        string
	DatabaseURL string
	KafkaBroker string
	CVTopic     string
	ResultTopic string
	JwtSecret   string

	// ScraperTopic is jobscrapper's request topic; CV analysis completion
	// dispatches skill-based scraping requests to it for ScrapePlatforms.
	ScraperTopic    string
	ScrapePlatforms []string

	// ParserURL is the jobparser HTTP base (LLM rerank endpoint).
	ParserURL string

	// CandidateConstraints describes the candidate's location and
	// work-authorization situation for the rerank eligibility gate
	// (e.g. "Based in Cairo, Egypt; needs visa sponsorship for
	// country-restricted roles"). Empty = eligibility treated as unknown.
	CandidateConstraints string

	// CandidateHomeRegions lists the regions the candidate can work in
	// without sponsorship (comma-separated: "egypt,brazil"; "none" disables).
	// Postings scoped to them skip the rerank geo cap. jobscrapper reads the
	// same CANDIDATE_HOME_REGIONS variable for its ingest gate.
	CandidateHomeRegions string

	// Google OAuth (optional). When client ID/secret are empty, the Google
	// sign-in button degrades to a "not configured" message.
	GoogleClientID     string
	GoogleClientSecret string
	GoogleRedirectURL  string
	FrontendURL        string

	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration
}

type Server struct {
	config   *Config
	server   *http.Server
	producer *mq.Producer
	consumer *mq.Consumer
	db       *pgxpool.Pool
	logger   *log.Logger
}

func NewServer(config *Config, logger *log.Logger) (*Server, error) {

	// Create a connection pool
	db, err := createDBPool(config.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to create database pool: %w", err)
	}

	// Create message queue components
	producer := mq.NewProducer(config.KafkaBroker, config.CVTopic)

	// Create repository
	queries := repository.New(db)

	// Create consumer
	consumer := mq.NewConsumer(queries, db, config.ResultTopic, config.KafkaBroker)

	if config.ScraperTopic != "" && len(config.ScrapePlatforms) > 0 {
		consumer.ScrapeProducer = mq.NewProducer(config.KafkaBroker, config.ScraperTopic)
		consumer.ScrapePlatforms = config.ScrapePlatforms
	}

	// Create services
	authService := services.NewAuthService(config.JwtSecret, queries)

	rerankService := services.NewRerankService(queries, config.ParserURL, config.CandidateConstraints, config.CandidateHomeRegions)

	var scrapeService *services.ScrapeService
	if config.ScraperTopic != "" {
		scrapeService = services.NewScrapeService(mq.NewProducer(config.KafkaBroker, config.ScraperTopic))
	} else {
		scrapeService = services.NewScrapeService(nil)
	}

	googleService := services.NewGoogleOAuthService(
		config.GoogleClientID,
		config.GoogleClientSecret,
		config.GoogleRedirectURL,
		config.FrontendURL,
		authService,
		queries,
	)

	h := handlers.NewHandler(queries, producer, authService, rerankService, scrapeService, googleService)

	authMiddleware := middleware.NewAuthMiddleware(authService)

	mux := router.NewRouter(h, authMiddleware)

	handler := middleware.RequestLogger(middleware.CORS(mux))

	// Ensure uploads directory exists
	err = os.MkdirAll("storage/uploads", 0o755)
	if err != nil {
		return nil, fmt.Errorf("failed to create storage directory: %w", err)
	}

	// Create HTTP server with timeouts
	httpServer := &http.Server{
		Addr:         config.Addr,
		Handler:      handler,
		ReadTimeout:  config.ReadTimeout,
		WriteTimeout: config.WriteTimeout,
		IdleTimeout:  config.IdleTimeout,
	}

	return &Server{
		config:   config,
		server:   httpServer,
		consumer: consumer,
		producer: producer,
		db:       db,
		logger:   logger,
	}, nil
}

func createDBPool(databaseURL string) (*pgxpool.Pool, error) {
	ctx := context.Background()

	pool, err := pgxpool.New(ctx, databaseURL)

	if err != nil {
		return nil, err
	}

	// Test the connection
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	return pool, nil
}

// Start starts the server and handles graceful shutdown
func (s *Server) Start(ctx context.Context) error {
	// Close kafka producer on shutdown
	defer s.producer.Close()

	// DISABLE_BACKGROUND=true runs the API only — no Kafka consumer, no cron
	// scheduler. Used on the VPS, where the Mac remains the pipeline driver
	// (avoids duplicate rerank/embedding work: the queries have no SKIP LOCKED).
	background := strings.ToLower(os.Getenv("DISABLE_BACKGROUND")) != "true"

	if background {
		// Start consumer in a goroutine
		go func() {
			if err := s.consumer.Consume(); err != nil {
				s.logger.Printf("Consumer error: %v", err)
			}
		}()
	}

	// Start server in a goroutine
	serverErrChan := make(chan error, 1)
	go func() {
		s.logger.Printf("Starting server at %s", s.config.Addr)
		if err := s.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErrChan <- err
		}
	}()

	if background {
		queries := repository.New(s.db)

		embeddingSvc := services.NewEmbeddingService(s.producer, queries)

		rerankSvc := services.NewRerankService(queries, s.config.ParserURL, s.config.CandidateConstraints, s.config.CandidateHomeRegions)

		schedular.StartSchedular(queries, embeddingSvc, rerankSvc, ctx)
	}

	// Wait for shutdown signal or server error
	select {
	case err := <-serverErrChan:
		return fmt.Errorf("server error: %w", err)
	case <-ctx.Done():
		s.logger.Println("Shutting down server...")
		return s.shutdown()
	}
}

// Shutdown gracefully shuts down the server
func (s *Server) shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Shutdown HTTP server
	if err := s.server.Shutdown(ctx); err != nil {
		s.logger.Printf("Server shutdown error: %v", err)
	}

	// Close database connection
	s.db.Close()

	// Close producer
	if err := s.producer.Close(); err != nil {
		s.logger.Printf("Producer close error: %v", err)
	}

	s.logger.Println("Server shutdown complete")

	return nil
}
