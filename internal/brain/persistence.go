package brain

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// brainBirthData holds the persistent birth time
type brainBirthData struct {
	BirthTime time.Time `json:"birth_time"`
}

// LoadBirthTime loads the brain birth time from a JSON file.
// Returns zero time if file doesn't exist (first run).
func LoadBirthTime(path string) (time.Time, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return time.Time{}, nil
		}
		return time.Time{}, fmt.Errorf("read birth time file: %w", err)
	}

	var bd brainBirthData
	if err := json.Unmarshal(data, &bd); err != nil {
		return time.Time{}, fmt.Errorf("unmarshal birth time: %w", err)
	}

	return bd.BirthTime, nil
}

// SaveBirthTime saves the brain birth time to a JSON file atomically.
func SaveBirthTime(path string, birthTime time.Time) error {
	bd := brainBirthData{BirthTime: birthTime}
	data, err := json.Marshal(bd)
	if err != nil {
		return fmt.Errorf("marshal birth time: %w", err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dir for birth time: %w", err)
	}

	// Atomic write: tmp file + rename
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		return fmt.Errorf("write tmp birth time: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename birth time file: %w", err)
	}

	return nil
}
