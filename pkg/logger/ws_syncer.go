package logger

import (
	"encoding/json"
	"sync/atomic"
)

// LogEntry represents a structured log entry for WebSocket broadcasting.
type LogEntry struct {
	Timestamp string                 `json:"timestamp"`
	Level     string                 `json:"level"`
	Message   string                 `json:"message"`
	Caller    string                 `json:"caller"`
	Fields    map[string]interface{} `json:"fields"`
}

// WSWriteSyncer implements zapcore.WriteSyncer.
// It parses JSON-encoded log lines produced by the JSON encoder
// and pushes structured LogEntry values into a buffered channel
// for consumption by the WebSocket broadcaster.
type WSWriteSyncer struct {
	entryChan chan LogEntry
	active    atomic.Bool
}

// NewWSWriteSyncer creates a new WSWriteSyncer with the given buffer size.
func NewWSWriteSyncer(bufSize int) *WSWriteSyncer {
	ws := &WSWriteSyncer{
		entryChan: make(chan LogEntry, bufSize),
	}
	ws.active.Store(true)
	return ws
}

// Write implements zapcore.WriteSyncer. It parses the JSON log line
// and sends the resulting LogEntry to the channel (non-blocking).
func (w *WSWriteSyncer) Write(p []byte) (n int, err error) {
	if !w.active.Load() {
		return len(p), nil
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(p, &raw); err != nil {
		// Not valid JSON — skip silently (e.g. console encoder output)
		return len(p), nil
	}

	entry := LogEntry{
		Timestamp: stringFromMap(raw, "timestamp"),
		Level:     stringFromMap(raw, "level"),
		Message:   stringFromMap(raw, "message"),
		Caller:    stringFromMap(raw, "caller"),
		Fields:    make(map[string]interface{}),
	}

	// Everything except well-known keys goes into fields
	knownKeys := map[string]bool{
		"timestamp": true, "level": true, "message": true,
		"caller": true, "stacktrace": true, "logger": true,
	}
	for k, v := range raw {
		if !knownKeys[k] {
			entry.Fields[k] = v
		}
	}

	// Non-blocking send — drop if channel is full to prevent logger backpressure
	select {
	case w.entryChan <- entry:
	default:
	}

	return len(p), nil
}

// Sync implements zapcore.WriteSyncer.
func (w *WSWriteSyncer) Sync() error {
	return nil
}

// EntryChan returns the read-only channel of log entries for the WS broadcaster.
func (w *WSWriteSyncer) EntryChan() <-chan LogEntry {
	return w.entryChan
}

// Close deactivates the syncer and closes the channel.
func (w *WSWriteSyncer) Close() {
	w.active.Store(false)
	close(w.entryChan)
}

func stringFromMap(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}
