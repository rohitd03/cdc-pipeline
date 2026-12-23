package consumer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/rohit/cdc-pipeline/internal/config"
	"github.com/rohit/cdc-pipeline/internal/metrics"
	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// fakeReader mimics how kafka.Reader treats a single partition: fetching always
// advances, regardless of commits, and committing a message commits everything
// before it too.
type fakeReader struct {
	mu        sync.Mutex
	messages  []kafka.Message
	next      int
	committed int64 // next offset the group would resume from after a restart
}

func (r *fakeReader) FetchMessage(ctx context.Context) (kafka.Message, error) {
	r.mu.Lock()
	if r.next < len(r.messages) {
		defer r.mu.Unlock()
		msg := r.messages[r.next]
		r.next++
		return msg, nil
	}
	r.mu.Unlock()

	<-ctx.Done()
	return kafka.Message{}, ctx.Err()
}

func (r *fakeReader) CommitMessages(_ context.Context, msgs ...kafka.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, msg := range msgs {
		if msg.Offset+1 > r.committed {
			r.committed = msg.Offset + 1
		}
	}
	return nil
}

func (r *fakeReader) committedOffset() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.committed
}

func (r *fakeReader) fetchCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.next
}

func (r *fakeReader) Stats() kafka.ReaderStats { return kafka.ReaderStats{} }
func (r *fakeReader) Close() error             { return nil }

// fakeDLQ rejects the first `failures` writes; a negative value rejects all.
type fakeDLQ struct {
	mu       sync.Mutex
	failures int
	attempts int
	keys     []string
}

func (w *fakeDLQ) WriteMessages(_ context.Context, msgs ...kafka.Message) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.attempts++
	if w.failures < 0 || w.attempts <= w.failures {
		return errors.New("dlq unavailable")
	}
	for _, msg := range msgs {
		w.keys = append(w.keys, string(msg.Key))
	}
	return nil
}

func (w *fakeDLQ) Close() error { return nil }

func (w *fakeDLQ) attemptCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.attempts
}

func (w *fakeDLQ) writtenKeys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.keys...)
}

// rejectBadHandler fails every message whose value is "bad".
type rejectBadHandler struct{}

func (rejectBadHandler) HandleMessage(_ context.Context, message []byte) error {
	if string(message) == "bad" {
		return errors.New("cannot process")
	}
	return nil
}

// blockingHandler blocks until shutdown, then fails like an interrupted ES call.
type blockingHandler struct{ started chan struct{} }

func (h blockingHandler) HandleMessage(ctx context.Context, _ []byte) error {
	close(h.started)
	<-ctx.Done()
	return fmt.Errorf("request aborted: %w", ctx.Err())
}

// signallingHandler always fails and reports each call.
type signallingHandler struct{ called chan struct{} }

func (h signallingHandler) HandleMessage(context.Context, []byte) error {
	h.called <- struct{}{}
	return errors.New("cannot process")
}

// blockingDLQ blocks each write until its context is cancelled.
type blockingDLQ struct{ started chan struct{} }

func (w blockingDLQ) WriteMessages(ctx context.Context, _ ...kafka.Message) error {
	close(w.started)
	<-ctx.Done()
	return ctx.Err()
}

func (w blockingDLQ) Close() error { return nil }

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// dlqErrorCount reads the failed-DLQ-write counter. Metrics are a process-wide
// singleton, so tests must compare against a starting value.
func dlqErrorCount(t *testing.T) float64 {
	t.Helper()
	var d dto.Metric
	require.NoError(t, metrics.NewMetrics().KafkaProcessingErrors.
		WithLabelValues("test-topic", "dlq_error").Write(&d))
	return d.GetCounter().GetValue()
}

// startTestConsumer runs the real consume loop over a bad message at offset 0
// followed by a good one at offset 1. The returned stop function cancels the
// consumer and fails the test if it does not shut down.
func startTestConsumer(t *testing.T, handler MessageHandler, dlq messageWriter, maxRetries, retryBaseMs int) (reader *fakeReader, stop func()) {
	t.Helper()

	reader = &fakeReader{messages: []kafka.Message{
		{Topic: "test-topic", Offset: 0, Key: []byte("bad-key"), Value: []byte("bad")},
		{Topic: "test-topic", Offset: 1, Key: []byte("good-key"), Value: []byte("good")},
	}}

	querier := new(mockKafkaQuerier)
	querier.On("Metadata", mock.Anything, mock.Anything).
		Return(nil, errors.New("no broker in tests"))
	monitor, _ := newTestMonitor(querier)

	c := &Consumer{
		reader:  reader,
		writer:  dlq,
		handler: handler,
		metrics: metrics.NewMetrics(),
		logger:  zap.NewNop(),
		config: &config.KafkaConfig{
			Topic:       "test-topic",
			GroupID:     "test-group",
			DLQTopic:    "test-topic.dlq",
			MaxRetries:  maxRetries,
			RetryBaseMs: retryBaseMs,
		},
		lagMonitor: monitor,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()

	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Error("consumer did not shut down after cancellation")
			}
		})
	}
	t.Cleanup(stop)
	return reader, stop
}

func TestConsumer_DLQUnavailable_DoesNotCommitPastFailedMessage(t *testing.T) {
	dlq := &fakeDLQ{failures: -1}
	reader, stop := startTestConsumer(t, rejectBadHandler{}, dlq, 0, 1)

	require.Eventually(t, func() bool { return dlq.attemptCount() > 0 },
		5*time.Second, 5*time.Millisecond, "DLQ write was never attempted")

	// Message 0 is in neither Elasticsearch nor the DLQ, so a restart must
	// resume from it, even though a good message follows it.
	assert.Never(t, func() bool { return reader.committedOffset() > 0 },
		300*time.Millisecond, 5*time.Millisecond, "committed past a message that was never stored")

	assert.Equal(t, 1, reader.fetchCount(), "fetched another message before the failed one was stored")

	// Shutting down mid-outage must not commit it either.
	stop()
	assert.Equal(t, int64(0), reader.committedOffset())
}

func TestConsumer_DLQRecovers_StoresFailedMessageThenContinues(t *testing.T) {
	dlq := &fakeDLQ{failures: 2}
	errorsBefore := dlqErrorCount(t)
	reader, _ := startTestConsumer(t, rejectBadHandler{}, dlq, 0, 1)

	require.Eventually(t, func() bool { return reader.committedOffset() == 2 },
		5*time.Second, 5*time.Millisecond, "consumer did not get past the failed message")

	assert.Equal(t, []string{"bad-key"}, dlq.writtenKeys(),
		"failed message must reach the DLQ exactly once")
	assert.Equal(t, float64(2), dlqErrorCount(t)-errorsBefore, "each failed DLQ write must be counted")
}

func TestConsumer_ShutdownDuringProcessing_DoesNotCommitOrSendToDLQ(t *testing.T) {
	handler := blockingHandler{started: make(chan struct{})}
	dlq := &fakeDLQ{} // healthy, so a write would succeed if attempted
	reader, stop := startTestConsumer(t, handler, dlq, 3, 1)

	waitFor(t, handler.started, "processing to start")
	stop()

	assert.Equal(t, int64(0), reader.committedOffset(), "interrupted message must not be committed")
	assert.Equal(t, 0, dlq.attemptCount(), "interrupted message must not go to the DLQ")
	assert.Equal(t, 1, reader.fetchCount())
}

// The backoffs below (60s, or 30s once capped for the DLQ) exceed the shutdown limit in stop, so these
// tests fail if shutdown waits for a backoff to finish.

func TestConsumer_ShutdownDuringProcessingBackoff_StopsImmediately(t *testing.T) {
	handler := signallingHandler{called: make(chan struct{}, 10)}
	dlq := &fakeDLQ{}
	reader, stop := startTestConsumer(t, handler, dlq, 3, 60_000)

	waitFor(t, handler.called, "first processing attempt")
	time.Sleep(20 * time.Millisecond) // let it enter the backoff
	stop()

	assert.Equal(t, int64(0), reader.committedOffset())
	assert.Equal(t, 0, dlq.attemptCount())
}

func TestConsumer_ShutdownDuringDLQBackoff_StopsImmediately(t *testing.T) {
	dlq := &fakeDLQ{failures: -1}
	reader, stop := startTestConsumer(t, rejectBadHandler{}, dlq, 0, 60_000)

	require.Eventually(t, func() bool { return dlq.attemptCount() == 1 },
		5*time.Second, 5*time.Millisecond)
	time.Sleep(20 * time.Millisecond) // let it enter the backoff
	stop()

	assert.Equal(t, int64(0), reader.committedOffset())
	assert.Equal(t, 1, dlq.attemptCount())
}

func TestConsumer_ShutdownDuringDLQWrite_DoesNotCommit(t *testing.T) {
	dlq := blockingDLQ{started: make(chan struct{})}
	reader, stop := startTestConsumer(t, rejectBadHandler{}, dlq, 0, 1)

	waitFor(t, dlq.started, "DLQ write to start")
	stop()

	assert.Equal(t, int64(0), reader.committedOffset())
	assert.Equal(t, 1, reader.fetchCount())
}

func TestNewConsumer_DLQWriterWaitsForAcks(t *testing.T) {
	cfg := &config.KafkaConfig{
		Brokers:  []string{"127.0.0.1:1"}, // nothing listens here
		GroupID:  "test-group",
		Topic:    "test-topic",
		DLQTopic: "test-topic.dlq",
	}
	c := NewConsumer(cfg, rejectBadHandler{}, metrics.NewMetrics(), zap.NewNop())
	t.Cleanup(func() { _ = c.Close() })

	writer, ok := c.writer.(*kafka.Writer)
	require.True(t, ok)
	assert.Equal(t, kafka.RequireAll, writer.RequiredAcks,
		"without acks a rejected DLQ write looks successful and the message is lost")
}
