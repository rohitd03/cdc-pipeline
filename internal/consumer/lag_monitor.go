package consumer

import (
	"context"
	"fmt"
	"time"

	"github.com/rohit/cdc-pipeline/internal/metrics"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"
)

const lagPollInterval = 15 * time.Second

// kafkaQuerier is the subset of kafka.Client that lagMonitor needs.
// Keeping it as an interface makes the monitor unit-testable without a real broker.
type kafkaQuerier interface {
	Metadata(ctx context.Context, req *kafka.MetadataRequest) (*kafka.MetadataResponse, error)
	ListOffsets(ctx context.Context, req *kafka.ListOffsetsRequest) (*kafka.ListOffsetsResponse, error)
	OffsetFetch(ctx context.Context, req *kafka.OffsetFetchRequest) (*kafka.OffsetFetchResponse, error)
}

// lagMonitor polls the Kafka broker on a fixed interval to calculate the true
// consumer group lag per partition (latest offset - committed offset) and
// records it on the KafkaConsumerLag gauge.
type lagMonitor struct {
	client  kafkaQuerier
	groupID string
	topic   string
	metrics *metrics.Metrics
	logger  *zap.Logger
}

func newLagMonitor(brokers []string, groupID, topic string, m *metrics.Metrics, logger *zap.Logger) *lagMonitor {
	return &lagMonitor{
		client: &kafka.Client{
			Addr:    kafka.TCP(brokers...),
			Timeout: 10 * time.Second,
		},
		groupID: groupID,
		topic:   topic,
		metrics: m,
		logger:  logger,
	}
}

func (lm *lagMonitor) run(ctx context.Context) {
	ticker := time.NewTicker(lagPollInterval)
	defer ticker.Stop()

	lm.updateLag(ctx) // populate immediately on startup, don't wait for first tick

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			lm.updateLag(ctx)
		}
	}
}

func (lm *lagMonitor) updateLag(ctx context.Context) {
	partitions, err := lm.fetchPartitions(ctx)
	if err != nil {
		lm.logger.Warn("lag monitor: could not fetch partitions", zap.Error(err))
		return
	}

	latestOffsets, err := lm.fetchLatestOffsets(ctx, partitions)
	if err != nil {
		lm.logger.Warn("lag monitor: could not fetch latest offsets", zap.Error(err))
		return
	}

	committedOffsets, err := lm.fetchCommittedOffsets(ctx, partitions)
	if err != nil {
		lm.logger.Warn("lag monitor: could not fetch committed offsets", zap.Error(err))
		return
	}

	for partition, latest := range latestOffsets {
		committed, ok := committedOffsets[partition]
		if !ok {
			continue
		}

		lag := latest - committed
		if lag < 0 {
			lag = 0
		}

		lm.metrics.KafkaConsumerLag.WithLabelValues(
			lm.topic,
			fmt.Sprintf("%d", partition),
		).Set(float64(lag))

		lm.logger.Debug("consumer lag updated",
			zap.String("topic", lm.topic),
			zap.Int("partition", partition),
			zap.Int64("latest_offset", latest),
			zap.Int64("committed_offset", committed),
			zap.Int64("lag", lag),
		)
	}
}

// fetchPartitions returns the list of partition IDs for the topic.
func (lm *lagMonitor) fetchPartitions(ctx context.Context) ([]int, error) {
	resp, err := lm.client.Metadata(ctx, &kafka.MetadataRequest{
		Topics: []string{lm.topic},
	})
	if err != nil {
		return nil, fmt.Errorf("metadata request: %w", err)
	}

	for _, t := range resp.Topics {
		if t.Name != lm.topic {
			continue
		}
		if t.Error != nil {
			return nil, fmt.Errorf("topic metadata error: %w", t.Error)
		}
		partitions := make([]int, len(t.Partitions))
		for i, p := range t.Partitions {
			partitions[i] = p.ID
		}
		return partitions, nil
	}

	return nil, fmt.Errorf("topic %q not found in metadata response", lm.topic)
}

// fetchLatestOffsets returns the end (high-watermark) offset for each partition.
func (lm *lagMonitor) fetchLatestOffsets(ctx context.Context, partitions []int) (map[int]int64, error) {
	requests := make([]kafka.OffsetRequest, len(partitions))
	for i, p := range partitions {
		requests[i] = kafka.OffsetRequest{
			Partition: p,
			Timestamp: kafka.LastOffset,
		}
	}

	resp, err := lm.client.ListOffsets(ctx, &kafka.ListOffsetsRequest{
		Topics: map[string][]kafka.OffsetRequest{
			lm.topic: requests,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("list offsets request: %w", err)
	}

	result := make(map[int]int64, len(partitions))
	for _, po := range resp.Topics[lm.topic] {
		if po.Error != nil {
			lm.logger.Warn("lag monitor: partition latest offset error",
				zap.Int("partition", po.Partition),
				zap.Error(po.Error),
			)
			continue
		}
		result[po.Partition] = po.LastOffset
	}

	return result, nil
}

// fetchCommittedOffsets returns the committed consumer group offset for each partition.
// A committed offset of -1 means the group has never committed for that partition;
// we treat it as 0 so lag equals the full end offset.
func (lm *lagMonitor) fetchCommittedOffsets(ctx context.Context, partitions []int) (map[int]int64, error) {
	resp, err := lm.client.OffsetFetch(ctx, &kafka.OffsetFetchRequest{
		GroupID: lm.groupID,
		Topics:  map[string][]int{lm.topic: partitions},
	})
	if err != nil {
		return nil, fmt.Errorf("offset fetch request: %w", err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("offset fetch response: %w", resp.Error)
	}

	result := make(map[int]int64, len(partitions))
	for _, po := range resp.Topics[lm.topic] {
		if po.Error != nil {
			lm.logger.Warn("lag monitor: partition committed offset error",
				zap.Int("partition", po.Partition),
				zap.Error(po.Error),
			)
			continue
		}
		committed := po.CommittedOffset
		if committed < 0 {
			committed = 0
		}
		result[po.Partition] = committed
	}

	return result, nil
}
