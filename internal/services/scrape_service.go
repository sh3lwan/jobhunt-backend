package services

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/sh3lwan/jobhunter/internal/mq"
)

// ScrapeService dispatches scraping requests to jobscrapper's Kafka topic.
// The worker on the other side upserts the task record, so requests enqueued
// here show up in job_fetch_tasks like any other.
type ScrapeService struct {
	producer *mq.Producer
}

func NewScrapeService(producer *mq.Producer) *ScrapeService {
	return &ScrapeService{producer: producer}
}

// Dispatch enqueues one scraping request and returns its task id.
func (s *ScrapeService) Dispatch(platform string, skills []string, location string, sizeBands, industries, stages []string) (string, error) {
	if s.producer == nil && !httpDispatch() {
		return "", fmt.Errorf("scrape dispatch is not configured")
	}

	taskID := uuid.New().String()

	request := map[string]any{
		"taskId":   taskID,
		"platform": platform,
		"skills":   skills,
	}

	if location != "" {
		request["location"] = location
	}

	if len(sizeBands) > 0 {
		request["sizeBands"] = sizeBands
	}
	if len(industries) > 0 {
		request["industries"] = industries
	}
	if len(stages) > 0 {
		request["stages"] = stages
	}

	payload, err := json.Marshal(request)

	if err != nil {
		return "", fmt.Errorf("failed to marshal scrape request: %w", err)
	}

	if httpDispatch() {
		if err := postScrapeRequest(payload); err != nil {
			return "", err
		}

		return taskID, nil
	}

	if err := s.producer.Send([]byte(taskID), payload); err != nil {
		return "", fmt.Errorf("failed to enqueue scrape request: %w", err)
	}

	return taskID, nil
}

// postScrapeRequest hands the request to jobscrapper's standalone worker, which
// answers 202 and scrapes in the background — the same fire-and-forget contract
// the topic provided, so the caller still just gets a task id back.
func postScrapeRequest(payload []byte) error {
	client := &http.Client{Timeout: 30 * time.Second}

	resp, err := client.Post(scraperBaseURL()+"/api/v1/scrape", "application/json", bytes.NewReader(payload))

	if err != nil {
		return fmt.Errorf("failed to dispatch scrape request to scraper: %w", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("scraper rejected request (status %d): %s", resp.StatusCode, body)
	}

	return nil
}
