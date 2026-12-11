package utils

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetryImmediate_Success(t *testing.T) {
	calls := 0
	err := RetryImmediate(context.Background(), 3, func(ctx context.Context) error {
		calls++
		if calls < 2 {
			return errors.New("temporary")
		}
		return nil
	})
	if err != nil {
		t.Errorf("expected nil error, got %v", err)
	}
	if calls != 2 {
		t.Errorf("expected 2 calls, got %d", calls)
	}
}

func TestRetryImmediate_AllFail(t *testing.T) {
	calls := 0
	err := RetryImmediate(context.Background(), 3, func(ctx context.Context) error {
		calls++
		return errors.New("always fails")
	})
	if err == nil {
		t.Error("expected error")
	}
	if calls != 3 {
		t.Errorf("expected 3 calls, got %d", calls)
	}
}

func TestRetryImmediate_ContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := RetryImmediate(ctx, 10, func(ctx context.Context) error {
		return errors.New("fail")
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

func TestRetry_NonRetryableError(t *testing.T) {
	retryableErr := errors.New("retryable")
	nonRetryableErr := errors.New("non-retryable")

	cfg := RetryConfig{
		MaxAttempts:     5,
		InitialDelay:    1 * time.Millisecond,
		MaxDelay:        10 * time.Millisecond,
		Multiplier:      2.0,
		Jitter:          false,
		RetryableErrors: []error{retryableErr},
	}

	calls := 0
	err := Retry(context.Background(), cfg, func(ctx context.Context) error {
		calls++
		return nonRetryableErr
	})
	if err != nonRetryableErr {
		t.Errorf("expected non-retryable error, got %v", err)
	}
	if calls != 1 {
		t.Errorf("expected 1 call for non-retryable, got %d", calls)
	}
}

func TestRetryWithResult_Success(t *testing.T) {
	cfg := RetryConfig{
		MaxAttempts:  3,
		InitialDelay: 1 * time.Millisecond,
		MaxDelay:     10 * time.Millisecond,
		Multiplier:   2.0,
		Jitter:       false,
	}

	calls := 0
	result, err := RetryWithResult[int](context.Background(), cfg, func(ctx context.Context) (int, error) {
		calls++
		if calls < 2 {
			return 0, errors.New("retry")
		}
		return 42, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if result != 42 {
		t.Errorf("result = %d, want 42", result)
	}
}

func TestRetryWithResult_ContextTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Millisecond)
	defer cancel()

	cfg := RetryConfig{
		MaxAttempts:  100,
		InitialDelay: 100 * time.Millisecond,
		MaxDelay:     1 * time.Second,
		Multiplier:   2.0,
	}

	_, err := RetryWithResult[int](ctx, cfg, func(ctx context.Context) (int, error) {
		return 0, errors.New("always fail")
	})
	if err == nil {
		t.Error("expected error from timeout")
	}
}

func TestDefaultRetryConfig(t *testing.T) {
	cfg := DefaultRetryConfig()
	if cfg.MaxAttempts != 3 {
		t.Errorf("MaxAttempts = %d, want 3", cfg.MaxAttempts)
	}
	if cfg.Multiplier != 2.0 {
		t.Errorf("Multiplier = %f, want 2.0", cfg.Multiplier)
	}
	if !cfg.Jitter {
		t.Error("Jitter should be true by default")
	}
}

func TestExponentialBackoff(t *testing.T) {
	initial := 100 * time.Millisecond
	max := 10 * time.Second

	d1 := ExponentialBackoff(1, initial, max, 2.0)
	if d1 != 100*time.Millisecond {
		t.Errorf("attempt 1: %v, want 100ms", d1)
	}

	d2 := ExponentialBackoff(2, initial, max, 2.0)
	if d2 != 200*time.Millisecond {
		t.Errorf("attempt 2: %v, want 200ms", d2)
	}

	d3 := ExponentialBackoff(3, initial, max, 2.0)
	if d3 != 400*time.Millisecond {
		t.Errorf("attempt 3: %v, want 400ms", d3)
	}

	// Should cap at maxDelay
	d100 := ExponentialBackoff(100, initial, max, 2.0)
	if d100 != max {
		t.Errorf("attempt 100: %v, want %v (max)", d100, max)
	}
}

func TestJitterDuration(t *testing.T) {
	d := 100 * time.Millisecond
	for i := 0; i < 100; i++ {
		result := JitterDuration(d, 0.5)
		if result < d {
			t.Errorf("jitter should not decrease duration: %v < %v", result, d)
		}
		maxExpected := d + time.Duration(float64(d)*0.5)
		if result > maxExpected {
			t.Errorf("jitter too large: %v > %v", result, maxExpected)
		}
	}
}
