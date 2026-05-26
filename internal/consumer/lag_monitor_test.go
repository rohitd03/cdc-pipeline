package consumer

import (
	"context"
	"errors"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/rohit/cdc-pipeline/internal/metrics"
	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"go.uber.org/zap"
)

// mockKafkaQuerier satisfies kafkaQuerier using testify/mock.
type mockKafkaQuerier struct {
	mock.Mock
}

func (m *mockKafkaQuerier) Metadata(ctx context.Context, req *kafka.MetadataRequest) (*kafka.MetadataResponse, error) {
	args := m.Called(ctx, req)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*kafka.MetadataResponse), args.Error(1)
}

func (m *mockKafkaQuerier) ListOffsets(ctx context.Context, req *kafka.ListOffsetsRequest) (*kafka.ListOffsetsResponse, error) {
	args := m.Called(ctx, req)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*kafka.ListOffsetsResponse), args.Error(1)
}

func (m *mockKafkaQuerier) OffsetFetch(ctx context.Context, req *kafka.OffsetFetchRequest) (*kafka.OffsetFetchResponse, error) {
	args := m.Called(ctx, req)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*kafka.OffsetFetchResponse), args.Error(1)
}

// gaugeValue reads the current value of a labelled gauge.
func gaugeValue(t *testing.T, m *metrics.Metrics, topic, partition string) float64 {
	t.Helper()
	g, err := m.KafkaConsumerLag.GetMetricWithLabelValues(topic, partition)
	assert.NoError(t, err)
	var d dto.Metric
	assert.NoError(t, g.Write(&d))
	return d.GetGauge().GetValue()
}

// newTestMonitor builds a lagMonitor wired to a mock client and fresh metrics.
func newTestMonitor(client kafkaQuerier) (*lagMonitor, *metrics.Metrics) {
	m := metrics.NewMetrics()
	logger := zap.NewNop()
	return &lagMonitor{
		client:  client,
		groupID: "test-group",
		topic:   "test-topic",
		metrics: m,
		logger:  logger,
	}, m
}

// --- helpers to build kafka response structs ---

func metadataResp(topic string, partitionIDs ...int) *kafka.MetadataResponse {
	parts := make([]kafka.Partition, len(partitionIDs))
	for i, id := range partitionIDs {
		parts[i] = kafka.Partition{ID: id}
	}
	return &kafka.MetadataResponse{
		Topics: []kafka.Topic{{Name: topic, Partitions: parts}},
	}
}

func listOffsetsResp(topic string, partitionOffsets map[int]int64) *kafka.ListOffsetsResponse {
	pos := make([]kafka.PartitionOffsets, 0, len(partitionOffsets))
	for p, last := range partitionOffsets {
		pos = append(pos, kafka.PartitionOffsets{Partition: p, LastOffset: last})
	}
	return &kafka.ListOffsetsResponse{
		Topics: map[string][]kafka.PartitionOffsets{topic: pos},
	}
}

func offsetFetchResp(topic string, committed map[int]int64) *kafka.OffsetFetchResponse {
	parts := make([]kafka.OffsetFetchPartition, 0, len(committed))
	for p, off := range committed {
		parts = append(parts, kafka.OffsetFetchPartition{Partition: p, CommittedOffset: off})
	}
	return &kafka.OffsetFetchResponse{
		Topics: map[string][]kafka.OffsetFetchPartition{topic: parts},
	}
}

// --- tests ---

func TestLagMonitor_SinglePartition_NormalLag(t *testing.T) {
	client := new(mockKafkaQuerier)
	monitor, m := newTestMonitor(client)

	client.On("Metadata", mock.Anything, mock.Anything).
		Return(metadataResp("test-topic", 0), nil)
	client.On("ListOffsets", mock.Anything, mock.Anything).
		Return(listOffsetsResp("test-topic", map[int]int64{0: 100}), nil)
	client.On("OffsetFetch", mock.Anything, mock.Anything).
		Return(offsetFetchResp("test-topic", map[int]int64{0: 90}), nil)

	monitor.updateLag(context.Background())

	assert.Equal(t, float64(10), gaugeValue(t, m, "test-topic", "0"))
	client.AssertExpectations(t)
}

func TestLagMonitor_MultiplePartitions(t *testing.T) {
	client := new(mockKafkaQuerier)
	monitor, m := newTestMonitor(client)

	client.On("Metadata", mock.Anything, mock.Anything).
		Return(metadataResp("test-topic", 0, 1), nil)
	client.On("ListOffsets", mock.Anything, mock.Anything).
		Return(listOffsetsResp("test-topic", map[int]int64{0: 200, 1: 150}), nil)
	client.On("OffsetFetch", mock.Anything, mock.Anything).
		Return(offsetFetchResp("test-topic", map[int]int64{0: 180, 1: 150}), nil)

	monitor.updateLag(context.Background())

	assert.Equal(t, float64(20), gaugeValue(t, m, "test-topic", "0"))
	assert.Equal(t, float64(0), gaugeValue(t, m, "test-topic", "1"))
	client.AssertExpectations(t)
}

func TestLagMonitor_NoCommittedOffset(t *testing.T) {
	// committed = -1 means consumer group has never started; lag should equal latest
	client := new(mockKafkaQuerier)
	monitor, m := newTestMonitor(client)

	client.On("Metadata", mock.Anything, mock.Anything).
		Return(metadataResp("test-topic", 0), nil)
	client.On("ListOffsets", mock.Anything, mock.Anything).
		Return(listOffsetsResp("test-topic", map[int]int64{0: 50}), nil)
	client.On("OffsetFetch", mock.Anything, mock.Anything).
		Return(offsetFetchResp("test-topic", map[int]int64{0: -1}), nil)

	monitor.updateLag(context.Background())

	assert.Equal(t, float64(50), gaugeValue(t, m, "test-topic", "0"))
	client.AssertExpectations(t)
}

func TestLagMonitor_ConsumerCaughtUp(t *testing.T) {
	client := new(mockKafkaQuerier)
	monitor, m := newTestMonitor(client)

	client.On("Metadata", mock.Anything, mock.Anything).
		Return(metadataResp("test-topic", 0), nil)
	client.On("ListOffsets", mock.Anything, mock.Anything).
		Return(listOffsetsResp("test-topic", map[int]int64{0: 100}), nil)
	client.On("OffsetFetch", mock.Anything, mock.Anything).
		Return(offsetFetchResp("test-topic", map[int]int64{0: 100}), nil)

	monitor.updateLag(context.Background())

	assert.Equal(t, float64(0), gaugeValue(t, m, "test-topic", "0"))
	client.AssertExpectations(t)
}

func TestLagMonitor_MetadataError_NoUpdate(t *testing.T) {
	// If metadata fails, ListOffsets and OffsetFetch must NOT be called.
	client := new(mockKafkaQuerier)
	monitor, _ := newTestMonitor(client)

	client.On("Metadata", mock.Anything, mock.Anything).
		Return(nil, errors.New("broker unavailable"))

	monitor.updateLag(context.Background())

	client.AssertNotCalled(t, "ListOffsets")
	client.AssertNotCalled(t, "OffsetFetch")
}

func TestLagMonitor_ListOffsetsError_NoUpdate(t *testing.T) {
	client := new(mockKafkaQuerier)
	monitor, _ := newTestMonitor(client)

	client.On("Metadata", mock.Anything, mock.Anything).
		Return(metadataResp("test-topic", 0), nil)
	client.On("ListOffsets", mock.Anything, mock.Anything).
		Return(nil, errors.New("timeout"))

	monitor.updateLag(context.Background())

	client.AssertNotCalled(t, "OffsetFetch")
}

func TestLagMonitor_OffsetFetchError_NoUpdate(t *testing.T) {
	client := new(mockKafkaQuerier)
	monitor, _ := newTestMonitor(client)

	client.On("Metadata", mock.Anything, mock.Anything).
		Return(metadataResp("test-topic", 0), nil)
	client.On("ListOffsets", mock.Anything, mock.Anything).
		Return(listOffsetsResp("test-topic", map[int]int64{0: 100}), nil)
	client.On("OffsetFetch", mock.Anything, mock.Anything).
		Return(nil, errors.New("group coordinator not found"))

	monitor.updateLag(context.Background())

	// No panic, test just completes cleanly
	client.AssertExpectations(t)
}
