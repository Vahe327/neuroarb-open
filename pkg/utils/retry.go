package utils

import (
	"context"
	"errors"
	"math"
	"math/rand"
	"time"

	"neuroarb/pkg/logger"
)

// RetryConfig holds configuration for retry operations
type RetryConfig struct {
	MaxAttempts     int
	InitialDelay    time.Duration
	MaxDelay        time.Duration
	Multiplier      float64
	Jitter          bool
	RetryableErrors []error
}

// DefaultRetryConfig returns default retry configuration
func DefaultRetryConfig() RetryConfig {
	return RetryConfig{
		MaxAttempts:  3,
		InitialDelay: 100 * time.Millisecond,
		MaxDelay:     10 * time.Second,
		Multiplier:   2.0,
		Jitter:       true,
	}
}

// RetryableFunc is a function that can be retried
type RetryableFunc func(ctx context.Context) error

// RetryableFuncWithResult is a function that returns a result and can be retried
type RetryableFuncWithResult[T any] func(ctx context.Context) (T, error)

// Retry executes a function with exponential backoff retry
func Retry(ctx context.Context, cfg RetryConfig, fn RetryableFunc) error {
	var lastErr error
	delay := cfg.InitialDelay

	for attempt := 1; attempt <= cfg.MaxAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		err := fn(ctx)
		if err == nil {
			return nil
		}

		lastErr = err

		// Check if error is retryable
		if !isRetryable(err, cfg.RetryableErrors) {
			return err
		}

		if attempt < cfg.MaxAttempts {
			logger.Debug("Retry attempt failed",
				logger.Int("attempt", attempt),
				logger.Int("max_attempts", cfg.MaxAttempts),
				logger.Err(err),
			)

			// Calculate delay with optional jitter
			sleepDuration := delay
			if cfg.Jitter {
				jitter := time.Duration(rand.Int63n(int64(delay) / 2))
				sleepDuration = delay + jitter
			}

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(sleepDuration):
			}

			// Exponential backoff
			delay = time.Duration(float64(delay) * cfg.Multiplier)
			if delay > cfg.MaxDelay {
				delay = cfg.MaxDelay
			}
		}
	}

	return lastErr
}

// RetryWithResult executes a function with exponential backoff retry and returns result
func RetryWithResult[T any](ctx context.Context, cfg RetryConfig, fn RetryableFuncWithResult[T]) (T, error) {
	var lastErr error
	var zero T
	delay := cfg.InitialDelay

	for attempt := 1; attempt <= cfg.MaxAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		default:
		}

		result, err := fn(ctx)
		if err == nil {
			return result, nil
		}

		lastErr = err

		// Check if error is retryable
		if !isRetryable(err, cfg.RetryableErrors) {
			return zero, err
		}

		if attempt < cfg.MaxAttempts {
			logger.Debug("Retry attempt failed",
				logger.Int("attempt", attempt),
				logger.Int("max_attempts", cfg.MaxAttempts),
				logger.Err(err),
			)

			sleepDuration := delay
			if cfg.Jitter {
				jitter := time.Duration(rand.Int63n(int64(delay) / 2))
				sleepDuration = delay + jitter
			}

			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-time.After(sleepDuration):
			}

			delay = time.Duration(float64(delay) * cfg.Multiplier)
			if delay > cfg.MaxDelay {
				delay = cfg.MaxDelay
			}
		}
	}

	return zero, lastErr
}

// isRetryable checks if an error should be retried
func isRetryable(err error, retryableErrors []error) bool {
	if len(retryableErrors) == 0 {
		// If no specific errors defined, retry all errors
		return true
	}

	for _, retryableErr := range retryableErrors {
		if errors.Is(err, retryableErr) {
			return true
		}
	}

	return false
}

// RetryWithBackoff is a simplified retry with exponential backoff
func RetryWithBackoff(ctx context.Context, maxAttempts int, initialDelay time.Duration, fn RetryableFunc) error {
	cfg := RetryConfig{
		MaxAttempts:  maxAttempts,
		InitialDelay: initialDelay,
		MaxDelay:     30 * time.Second,
		Multiplier:   2.0,
		Jitter:       true,
	}
	return Retry(ctx, cfg, fn)
}

// RetryImmediate retries without delay between attempts
func RetryImmediate(ctx context.Context, maxAttempts int, fn RetryableFunc) error {
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		err := fn(ctx)
		if err == nil {
			return nil
		}
		lastErr = err
	}

	return lastErr
}

// ExponentialBackoff calculates the delay for a given attempt
func ExponentialBackoff(attempt int, initialDelay, maxDelay time.Duration, multiplier float64) time.Duration {
	delay := float64(initialDelay) * math.Pow(multiplier, float64(attempt-1))
	if delay > float64(maxDelay) {
		return maxDelay
	}
	return time.Duration(delay)
}

// JitterDuration adds random jitter to a duration
func JitterDuration(d time.Duration, jitterFraction float64) time.Duration {
	jitter := time.Duration(rand.Float64() * jitterFraction * float64(d))
	return d + jitter
}
