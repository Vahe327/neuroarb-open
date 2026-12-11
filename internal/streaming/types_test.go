package streaming

import (
	"errors"
	"testing"
)

func TestEventTypeConstants(t *testing.T) {
	if EventTypeSync == "" {
		t.Error("EventTypeSync should not be empty")
	}
	if EventTypeSwap == "" {
		t.Error("EventTypeSwap should not be empty")
	}
	if EventTypeSync == EventTypeSwap {
		t.Error("EventTypeSync and EventTypeSwap should be different")
	}
}

func TestStreamHandlerFunc(t *testing.T) {
	called := false
	var handler StreamHandler = StreamHandlerFunc(func(event *StreamEvent) error {
		called = true
		if event == nil {
			return errors.New("nil event")
		}
		return nil
	})

	err := handler.HandleStreamEvent(&StreamEvent{Chain: "bsc"})
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if !called {
		t.Error("handler was not called")
	}

	err = handler.HandleStreamEvent(nil)
	if err == nil {
		t.Error("expected error for nil event")
	}
}
