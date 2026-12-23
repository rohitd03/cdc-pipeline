package model

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sampleRow returns a fully populated row as Debezium would emit it.
func sampleRow() *OrderDBRow {
	return &OrderDBRow{
		ID:            "order-1",
		CustomerID:    "cust-1",
		CustomerName:  "John Doe",
		CustomerEmail: "john@example.com",
		ProductName:   "Laptop",
		ProductSKU:    "LT-001",
		Quantity:      2,
		Amount:        1999.98,
		Currency:      "USD",
		Status:        "pending",
		ShippingAddr:  "123 Main St",
		Notes:         "Leave at door",
		CreatedAt:     "2024-01-15T10:30:00.123456Z",
		UpdatedAt:     "2024-01-15T11:45:30Z",
	}
}

// sampleEventJSON is a flat Debezium event (schemas.enable=false), the same
// shape DebeziumHandler.HandleMessage unmarshals.
var sampleEventJSON = []byte(`{
	"before": null,
	"after": {
		"id": "order-1",
		"customer_id": "cust-1",
		"customer_name": "John Doe",
		"customer_email": "john@example.com",
		"product_name": "Laptop",
		"product_sku": "LT-001",
		"quantity": 2,
		"amount": 1999.98,
		"currency": "USD",
		"status": "pending",
		"shipping_address": "123 Main St",
		"notes": "Leave at door",
		"created_at": "2024-01-15T10:30:00.123456Z",
		"updated_at": "2024-01-15T11:45:30Z"
	},
	"source": {
		"version": "2.5.0.Final",
		"connector": "postgresql",
		"name": "cdc",
		"ts_ms": 1705315800000,
		"snapshot": "false",
		"db": "orders_db",
		"schema": "public",
		"table": "orders",
		"txId": 12345,
		"lsn": 67890
	},
	"op": "c",
	"ts_ms": 1705315800123,
	"transaction": null
}`)

// ---------------------------------------------------------------------------
// Unit tests
// ---------------------------------------------------------------------------

func TestOrderDBRow_ToOrder(t *testing.T) {
	row := sampleRow()

	order := row.ToOrder()

	assert.Equal(t, row.ID, order.ID)
	assert.Equal(t, row.CustomerID, order.CustomerID)
	assert.Equal(t, row.CustomerName, order.CustomerName)
	assert.Equal(t, row.CustomerEmail, order.CustomerEmail)
	assert.Equal(t, row.ProductName, order.ProductName)
	assert.Equal(t, row.ProductSKU, order.ProductSKU)
	assert.Equal(t, row.Quantity, order.Quantity)
	assert.Equal(t, row.Amount, order.Amount)
	assert.Equal(t, row.Currency, order.Currency)
	assert.Equal(t, StatusPending, order.Status)
	assert.Equal(t, row.ShippingAddr, order.ShippingAddr)
	assert.Equal(t, row.Notes, order.Notes)
	assert.Equal(t, time.Date(2024, 1, 15, 10, 30, 0, 123456000, time.UTC), order.CreatedAt)
	assert.Equal(t, time.Date(2024, 1, 15, 11, 45, 30, 0, time.UTC), order.UpdatedAt)
}

func TestOrderDBRow_ToOrder_InvalidTimestamps(t *testing.T) {
	row := sampleRow()
	row.CreatedAt = ""
	row.UpdatedAt = "not-a-time"

	order := row.ToOrder()

	assert.True(t, order.CreatedAt.IsZero())
	assert.True(t, order.UpdatedAt.IsZero())
	assert.Equal(t, row.ID, order.ID, "other fields still mapped")
}

func TestParseTime(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  time.Time
	}{
		{
			name:  "RFC3339 without fraction",
			input: "2024-01-15T10:30:00Z",
			want:  time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
		},
		{
			name:  "microsecond precision (Postgres TIMESTAMPTZ)",
			input: "2024-01-15T10:30:00.123456Z",
			want:  time.Date(2024, 1, 15, 10, 30, 0, 123456000, time.UTC),
		},
		{
			name:  "nanosecond precision",
			input: "2024-01-15T10:30:00.123456789Z",
			want:  time.Date(2024, 1, 15, 10, 30, 0, 123456789, time.UTC),
		},
		{
			name:  "with offset",
			input: "2024-01-15T16:00:00+05:30",
			want:  time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
		},
		{name: "empty string", input: "", want: time.Time{}},
		{name: "date only", input: "2024-01-15", want: time.Time{}},
		{name: "garbage", input: "not-a-time", want: time.Time{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseTime(tt.input)
			// time.Equal compares instants, ignoring *time.Location differences.
			assert.True(t, tt.want.Equal(got), "want %v, got %v", tt.want, got)
		})
	}
}

func TestDebeziumPayload_Unmarshal(t *testing.T) {
	var event DebeziumPayload
	require.NoError(t, json.Unmarshal(sampleEventJSON, &event))

	assert.Equal(t, "c", event.Op)
	assert.Nil(t, event.Before)
	require.NotNil(t, event.After)
	assert.Equal(t, "order-1", event.After.ID)
	assert.Equal(t, "orders", event.Source.Table)
	assert.Equal(t, int64(67890), event.Source.LSN)
	assert.Equal(t, int64(1705315800123), event.TsMs)
}

// ---------------------------------------------------------------------------
// Benchmarks
//
// Run with:
//   go test ./internal/model -run=^$ -bench=. -benchmem
//
// -run=^$   skips the unit tests so only benchmarks run
// -bench=.  runs every Benchmark* func (it's a regex)
// -benchmem reports allocations (same as calling b.ReportAllocs())
// ---------------------------------------------------------------------------

// sink stops the compiler from optimising away a call whose result is unused.
// Without it, a benchmark can measure an empty loop and report ~0.3 ns/op.
var sink any

// BenchmarkToOrder is the simplest possible benchmark: the testing package
// calls this func with growing b.N (1, 100, 10000, ...) until the loop runs
// long enough (~1s by default) to give a stable ns/op figure.
func BenchmarkToOrder(b *testing.B) {
	row := sampleRow() // setup: outside the loop, so it isn't measured

	b.ReportAllocs()
	b.ResetTimer() // discard time spent on setup above

	for i := 0; i < b.N; i++ {
		sink = row.ToOrder()
	}
}

// BenchmarkParseTime uses sub-benchmarks (b.Run) to compare inputs side by
// side, the same way t.Run works for table-driven tests. The failure path is
// interesting because time.Parse builds an error value on every failure.
func BenchmarkParseTime(b *testing.B) {
	inputs := []struct {
		name  string
		value string
	}{
		{"seconds", "2024-01-15T10:30:00Z"},
		{"micros", "2024-01-15T10:30:00.123456Z"},
		{"offset", "2024-01-15T16:00:00+05:30"},
		{"empty", ""},
		{"invalid", "not-a-time"},
	}

	for _, in := range inputs {
		b.Run(in.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				sink = parseTime(in.value)
			}
		})
	}
}

// BenchmarkDecodeAndConvert measures the real per-event cost in
// DebeziumHandler.HandleMessage before the ES call: JSON decode + ToOrder.
// b.SetBytes makes the output include MB/s throughput.
func BenchmarkDecodeAndConvert(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(sampleEventJSON)))

	for i := 0; i < b.N; i++ {
		var event DebeziumPayload
		if err := json.Unmarshal(sampleEventJSON, &event); err != nil {
			b.Fatal(err)
		}
		sink = event.After.ToOrder()
	}
}

// BenchmarkDecodeAndConvert_Parallel runs the same work from multiple
// goroutines (GOMAXPROCS by default) to see how it scales across cores,
// which is relevant if the consumer ever processes partitions concurrently.
func BenchmarkDecodeAndConvert_Parallel(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(sampleEventJSON)))

	b.RunParallel(func(pb *testing.PB) {
		var local *Order // per-goroutine; writing the shared sink would race
		for pb.Next() {
			var event DebeziumPayload
			if err := json.Unmarshal(sampleEventJSON, &event); err != nil {
				b.Error(err)
				return
			}
			local = event.After.ToOrder()
		}
		_ = local
	})
}
