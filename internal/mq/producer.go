package mq

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/segmentio/kafka-go"

	"github.com/sh3lwan/jobhunter/internal/observability"
)

type Producer struct {
	Writer *kafka.Writer
}

func NewProducer(broker string, topic string) *Producer {
	return &Producer{
		Writer: &kafka.Writer{
			Addr:         kafka.TCP(broker),
			Topic:        topic,
			Balancer:     &kafka.LeastBytes{},
			RequiredAcks: kafka.RequireAll,
		},
	}
}

func (p *Producer) Send(key, body []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)

	defer cancel()

	msg := kafka.Message{Key: key, Value: body}

	// Parse only correlation metadata. Logging the full envelope would expose
	// CV text and entire job descriptions while also making logs unusably large.
	var envelope struct {
		JobID        string `json:"job_id"`
		JobType      string `json:"job_type"`
		EntityID     string `json:"key"`
		TaskID       string `json:"taskId"`
		Platform     string `json:"platform"`
		ParentFlowID string `json:"parentFlowId"`
	}
	_ = json.Unmarshal(body, &envelope)
	flowID := envelope.JobID
	if flowID == "" {
		flowID = envelope.TaskID
	}

	err := p.Writer.WriteMessages(ctx, msg)
	if err != nil {
		observability.Event(ctx, slog.LevelError, "kafka.message.publish_failed", "failure", "Kafka message publish failed",
			"flow_id", flowID,
			"parent_flow_id", envelope.ParentFlowID,
			"entity_id", envelope.EntityID,
			"job_type", envelope.JobType,
			"platform", envelope.Platform,
			"topic", p.Writer.Topic,
			"message_key", string(key),
			"error", err.Error(),
		)
		return err
	}

	observability.Event(ctx, slog.LevelInfo, "kafka.message.published", "queued", "Kafka message published",
		"flow_id", flowID,
		"parent_flow_id", envelope.ParentFlowID,
		"entity_id", envelope.EntityID,
		"job_type", envelope.JobType,
		"platform", envelope.Platform,
		"topic", p.Writer.Topic,
		"message_key", string(key),
	)
	return nil
}

func (p *Producer) Close() error {
	return p.Writer.Close()
}
