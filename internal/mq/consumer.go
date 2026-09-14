package mq

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	"github.com/segmentio/kafka-go"

	"github.com/sh3lwan/jobhunter/internal/models"
	"github.com/sh3lwan/jobhunter/internal/observability"
	"github.com/sh3lwan/jobhunter/internal/repository"
)

type Consumer struct {
	Reader  *kafka.Reader
	Pool    *pgxpool.Pool
	Queries *repository.Queries

	// ScrapeProducer publishes scraping requests (jobscrapper's
	// job-scraping-requests topic) when a CV finishes analysis, so job
	// crawling follows the skills found in the CV. Optional — nil disables.
	ScrapeProducer  *Producer
	ScrapePlatforms []string
}

func NewConsumer(
	q *repository.Queries,
	p *pgxpool.Pool,
	topic,
	broker string,
) *Consumer {
	return &Consumer{
		Queries: q,
		Pool:    p,
		Reader: kafka.NewReader(kafka.ReaderConfig{
			Topic:   topic,
			GroupID: "cv-result-group",
			Brokers: []string{broker},
		}),
	}
}

func (c *Consumer) Consume() error {
	defer c.Reader.Close()

	ctx := context.Background()

	for {
		msg, err := c.Reader.ReadMessage(context.Background())

		if err != nil {
			fmt.Printf("Error reading message: %s\n", err)

			continue
		}

		keyStr := string(msg.Key)
		flowID := kafkaHeader(msg, "flow_id")
		if flowID == "" {
			flowID = keyStr
		}

		key, err := strconv.ParseInt(keyStr, 10, 64)

		if err != nil {
			observability.Event(ctx, slog.LevelError, "kafka.message.rejected", "failure", "Kafka result had a non-numeric entity key",
				"flow_id", flowID,
				"topic", msg.Topic,
				"message_key", keyStr,
				"error", err.Error(),
			)
			continue
		}

		var body models.EmbeddingResponse
		err = json.Unmarshal(msg.Value, &body)

		if err != nil {
			observability.Event(ctx, slog.LevelError, "kafka.message.rejected", "failure", "Kafka result payload was invalid",
				"flow_id", flowID,
				"entity_id", key,
				"topic", msg.Topic,
				"error", err.Error(),
			)
			c.handleDLQ(ctx, msg, fmt.Errorf("Error decoding message: %s", err))
			_ = c.Reader.CommitMessages(ctx, msg)
			continue
		}

		observability.Event(ctx, slog.LevelInfo, "kafka.message.received", "received", "Kafka result received",
			"flow_id", flowID,
			"entity_id", key,
			"job_type", body.Type,
			"topic", msg.Topic,
		)

		// Process with bounded retries per round; a round that fails while
		// the database is unreachable does not count — the consumer pauses
		// until the DB is back and retries the same message, so an outage
		// delays results instead of losing them.
		const maxAttempts = 5
		var lastErr error
		for {
			lastErr = nil
			for attempt := 1; attempt <= maxAttempts; attempt++ {
				log.Printf("Processing message with key %d (attempt %d/%d)\n", key, attempt, maxAttempts)
				if err := c.processMessage(ctx, key, flowID, body, msg.Value); err != nil {
					lastErr = err
					observability.Event(ctx, slog.LevelWarn, "kafka.message.retrying", "retry", "Kafka result processing will retry",
						"flow_id", flowID,
						"entity_id", key,
						"job_type", body.Type,
						"attempt", attempt,
						"max_attempts", maxAttempts,
						"error", err.Error(),
					)
					// exponential-ish backoff: 1s, 2s, 4s, 8s, 16s
					time.Sleep(time.Second << (attempt - 1))
					continue
				}
				lastErr = nil
				break
			}

			if lastErr == nil {
				break
			}

			if c.Pool.Ping(ctx) != nil {
				log.Printf("database unreachable — pausing consumer until it returns (key %d)", key)
				for c.Pool.Ping(ctx) != nil {
					time.Sleep(15 * time.Second)
				}
				log.Printf("database is back — retrying message with key %d", key)
				continue
			}

			// DB is healthy and the message still fails → treat as poison.
			break
		}

		if lastErr != nil {
			// Couldn’t process → send to DLQ (include error in headers)
			if err := c.handleDLQ(ctx, msg, lastErr); err != nil {
				// If DLQ also fails, DO NOT COMMIT → message will be retried after restart
				fmt.Printf("dlq failed; not committing offset: %v\n", err)
				continue
			}
			observability.Event(ctx, slog.LevelError, "kafka.message.dead_lettered", "failure", "Kafka result moved to dead letter handling",
				"flow_id", flowID,
				"entity_id", key,
				"job_type", body.Type,
				"error", lastErr.Error(),
			)
		} else {
			observability.Event(ctx, slog.LevelInfo, "kafka.message.processed", "success", "Kafka result processed",
				"flow_id", flowID,
				"entity_id", key,
				"job_type", body.Type,
			)
		}

		// Mark message as handled (success or DLQ’d)
		if err := c.Reader.CommitMessages(ctx, msg); err != nil {
			fmt.Printf("commit failed (will be retried): %v\n", err)
			// Not committing means it can be redelivered; make your handler idempotent
		}

	}
}

func (c *Consumer) handleDLQ(ctx context.Context, msg kafka.Message, err error) error {
	fmt.Printf("Handling DLQ for message with key %s: %s\n", string(msg.Key), err)

	return nil
}

func (c *Consumer) processMessage(ctx context.Context, key int64, flowID string, body models.EmbeddingResponse, rawValue []byte) error {
	observability.Event(ctx, slog.LevelInfo, "embedding.persistence.started", "processing", "Embedding persistence started",
		"flow_id", flowID,
		"entity_id", key,
		"job_type", body.Type,
	)

	tx, err := c.Pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.ReadCommitted, // sane default; tweak if needed
		AccessMode: pgx.ReadWrite,
	})

	if err != nil {
		return fmt.Errorf("Error starting transaction: %s\n", err)
	}

	defer func() { _ = tx.Rollback(ctx) }() // safe if already committed

	qtx := c.Queries.WithTx(tx)

	var analyzedCV map[string]any

	switch body.Type {
	case models.JobEmbeddingType:
		log.Printf("Processing Job embedding for Job ID %d\n", key)
		params := repository.InsertJobEmbeddingParams{
			JobID: key,
			CanonicalText: pgtype.Text{
				String: body.CanonicalText,
				Valid:  true,
			},
			SkillsText: pgtype.Text{
				String: body.SkillsText,
				Valid:  true,
			},
			ResponsibilitiesText: pgtype.Text{
				String: body.ResponsibilitiesText,
				Valid:  true,
			},
			CanonicalTextEmbeddings:        createOrEmptyVector(body.CanonicalTextEmbeddings),
			SkillsTextEmbeddings:           createOrEmptyVector(body.SkillsTextEmbeddings),
			ResponsibilitiesTextEmbeddings: createOrEmptyVector(body.ResponsibilitiesTextEmbeddings),
		}

		if err := qtx.InsertJobEmbedding(
			ctx,
			params,
		); err != nil {
			return fmt.Errorf("Error inserting job embedding into database: %s\n", err)
		}

		fmt.Printf("Inserted job embedding for job ID %d\n", key)

	default:
		log.Printf("Processing CV embedding for CV ID %d\n", key)

		structured, cvFields := stripEmbeddingFields(rawValue)

		if err := qtx.UpdateCVStructuredJSON(
			ctx,
			repository.UpdateCVStructuredJSONParams{
				ID:             key,
				StructuredJson: structured,
			}); err != nil {
			return fmt.Errorf("Error updating CV structured JSON: %s\n", err)
		}

		// if has canonical text embeddings, insert/update embeddings
		if body.CanonicalTextEmbeddings != nil {
			if err := qtx.InsertCVEmbedding(
				ctx,
				repository.InsertCVEmbeddingParams{
					CvID: key,
					CanonicalText: pgtype.Text{
						String: body.CanonicalText,
						Valid:  true,
					},
					SkillsText: pgtype.Text{
						String: body.SkillsText,
						Valid:  true,
					},
					ResponsibilitiesText: pgtype.Text{
						String: body.ResponsibilitiesText,
						Valid:  true,
					},
					CanonicalTextEmbeddings:        createOrEmptyVector(body.CanonicalTextEmbeddings),
					SkillsTextEmbeddings:           createOrEmptyVector(body.SkillsTextEmbeddings),
					ResponsibilitiesTextEmbeddings: createOrEmptyVector(body.ResponsibilitiesTextEmbeddings),
				},
			); err != nil {
				return fmt.Errorf("Error inserting CV embedding into database: %s\n", err)
			}
		}

		// The CV is fully analyzed — crawl jobs matching its profile once the
		// transaction commits.
		analyzedCV = cvFields
	}

	if err := tx.Commit(ctx); err != nil {
		log.Printf("Error committing transaction: %s\n", err)
		return fmt.Errorf("Error committing transaction: %s\n", err)
	}

	if analyzedCV != nil {
		c.dispatchScrapeForCV(key, flowID, analyzedCV)
	}

	// Materialize match scores for any new cv/job embedding pairs. Idempotent:
	// only missing pairs are inserted, so running after every message is safe.
	if count, err := c.Queries.InsertAllMissingCvJobPairs(ctx); err != nil {
		log.Printf("Error computing cv-job matches: %s\n", err)
	} else if count > 0 {
		log.Printf("Computed %d new cv-job match pairs", count)
	}

	observability.Event(ctx, slog.LevelInfo, "embedding.persistence.completed", "success", "Embedding persisted and matches materialized",
		"flow_id", flowID,
		"entity_id", key,
		"job_type", body.Type,
	)

	return nil
}

func createOrEmptyVector(vector []float32) pgvector.Vector {
	if len(vector) == 0 || vector == nil {
		zeros := make([]float32, 768)
		return pgvector.NewVector(zeros)
	}
	return pgvector.NewVector(vector)
}

// stripEmbeddingFields removes the bulky embedding vectors from the analysis
// result before it is stored as the CV's structured_json, and returns the
// decoded fields for downstream use. Falls back to the raw payload if it
// cannot be decoded.
func stripEmbeddingFields(rawValue []byte) ([]byte, map[string]any) {
	var fields map[string]any

	if err := json.Unmarshal(rawValue, &fields); err != nil {
		return rawValue, nil
	}

	delete(fields, "canonical_text_embeddings")
	delete(fields, "skills_text_embeddings")
	delete(fields, "responsibilities_text_embeddings")

	cleaned, err := json.Marshal(fields)
	if err != nil {
		return rawValue, fields
	}

	return cleaned, fields
}

// dispatchScrapeForCV enqueues scraping requests based on what the CV
// contains: search keywords chosen by the parser when available, otherwise
// the top technologies/skills.
func (c *Consumer) dispatchScrapeForCV(cvID int64, parentFlowID string, cvFields map[string]any) {
	if c.ScrapeProducer == nil || len(c.ScrapePlatforms) == 0 || cvFields == nil {
		return
	}

	keywords := extractSearchKeywords(cvFields)

	if len(keywords) == 0 {
		log.Printf("CV %d analyzed but no search keywords found — skipping crawl dispatch", cvID)
		return
	}

	location, _ := cvFields["location_preference"].(string)

	// Company-type preferences for this CV's owner narrow the crawl. Best-effort
	// — an error just means "no filter" (all companies).
	prefs, err := c.Queries.GetPreferencesByCvId(context.Background(), cvID)
	if err != nil {
		log.Printf("CV %d: could not load company preferences (%v) — crawling all", cvID, err)
	}

	for _, platform := range c.ScrapePlatforms {
		taskID := uuid.New().String()
		request := map[string]any{
			"taskId":   taskID,
			"platform": platform,
			"skills":   keywords,
		}
		if parentFlowID != "" {
			request["parentFlowId"] = parentFlowID
		}

		if location != "" {
			request["location"] = location
		}

		if len(prefs.PreferredCompanySizes) > 0 {
			request["sizeBands"] = prefs.PreferredCompanySizes
		}
		if len(prefs.PreferredIndustries) > 0 {
			request["industries"] = prefs.PreferredIndustries
		}
		if len(prefs.PreferredStages) > 0 {
			request["stages"] = prefs.PreferredStages
		}

		payload, err := json.Marshal(request)
		if err != nil {
			log.Printf("Error marshalling scrape request for CV %d: %s", cvID, err)
			continue
		}

		if err := c.ScrapeProducer.Send([]byte(taskID), payload); err != nil {
			log.Printf("Error dispatching %s scrape for CV %d: %s", platform, cvID, err)
			continue
		}

		observability.Event(context.Background(), slog.LevelInfo, "scraper.request.dispatched", "queued", "CV analysis dispatched a scrape flow",
			"flow_id", taskID,
			"parent_flow_id", parentFlowID,
			"entity_id", cvID,
			"platform", platform,
			"skill_count", len(keywords),
		)
	}
}

func kafkaHeader(message kafka.Message, key string) string {
	for _, header := range message.Headers {
		if header.Key == key {
			return string(header.Value)
		}
	}
	return ""
}

// extractSearchKeywords picks the terms to crawl with, preferring the
// parser-provided search_keywords, then technologies, then skills.
func extractSearchKeywords(fields map[string]any) []string {
	const maxKeywords = 6

	for _, source := range []string{"search_keywords", "technologies", "skills"} {
		raw, ok := fields[source].([]any)
		if !ok {
			continue
		}

		var keywords []string
		for _, item := range raw {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				continue
			}
			keywords = append(keywords, strings.TrimSpace(s))
			if len(keywords) == maxKeywords {
				break
			}
		}

		if len(keywords) > 0 {
			return keywords
		}
	}

	return nil
}
