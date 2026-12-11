package streaming

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// StreamEvent represents a decoded event from a QuickNode Stream or Yellowstone.
type StreamEvent struct {
	Chain     string         `json:"chain"`
	DEX       string         `json:"dex"`
	Pool      common.Address `json:"pool"`
	Token0    common.Address `json:"token0"`
	Token1    common.Address `json:"token1"`
	Reserve0  *big.Int       `json:"reserve0"`
	Reserve1  *big.Int       `json:"reserve1"`
	BlockNum  uint64         `json:"block_num"`
	TxHash    common.Hash    `json:"tx_hash"`
	LogIndex  uint           `json:"log_index"`
	EventType EventType      `json:"event_type"`
	Timestamp time.Time      `json:"timestamp"`
}

// EventType identifies the type of stream event.
type EventType string

const (
	EventTypeSync EventType = "sync"
	EventTypeSwap EventType = "swap"
)

// StreamHandler processes decoded stream events.
type StreamHandler interface {
	HandleStreamEvent(event *StreamEvent) error
}

// StreamHandlerFunc is a function adapter for StreamHandler.
type StreamHandlerFunc func(event *StreamEvent) error

func (f StreamHandlerFunc) HandleStreamEvent(event *StreamEvent) error {
	return f(event)
}

// StreamConfig holds configuration for a single chain's stream.
type StreamConfig struct {
	ChainName string
	StreamID  string
	Token     string
	Factories []common.Address // Factory addresses to filter events
}

// StreamStats holds statistics for a stream connection.
type StreamStats struct {
	ChainName       string        `json:"chain_name"`
	Connected       bool          `json:"connected"`
	EventsReceived  uint64        `json:"events_received"`
	EventsProcessed uint64        `json:"events_processed"`
	Errors          uint64        `json:"errors"`
	LastEvent       time.Time     `json:"last_event"`
	Uptime          time.Duration `json:"uptime"`
}
