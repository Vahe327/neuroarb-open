package evm_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"neuroarb/internal/txgate"
)

func TestSendFollowsGateState(t *testing.T) {
	url, sends := fakeRPC(t)
	client := newClient(t, url)
	tx := signedTx(t)
	t.Cleanup(txgate.Shutdown)

	send := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := client.SendTransaction(ctx, tx)
		if err == nil {
			err = client.SendTransactionDirect(ctx, tx)
		}
		return err
	}

	for name, closeGate := range map[string]func(){
		"dry_run":   func() { txgate.SetMode("dry_run") },
		"alert":     func() { txgate.SetMode("alert") },
		"unknown":   func() { txgate.SetMode("AUTO") },
		"pause":     txgate.Pause,
		"emergency": txgate.EmergencyStop,
		"shutdown":  txgate.Shutdown,
	} {
		if err := txgate.Init("auto", ""); err != nil {
			t.Fatal(err)
		}
		before := sends.Load()
		if err := send(); err != nil {
			t.Fatalf("%s: open gate refused: %v", name, err)
		}
		if sends.Load() != before+2 {
			t.Fatalf("%s: open gate did not send", name)
		}
		closeGate()
		before = sends.Load()
		if err := send(); !errors.Is(err, txgate.ErrClosed) {
			t.Errorf("%s: want ErrClosed, got %v", name, err)
		}
		if sends.Load() != before {
			t.Errorf("%s: transaction reached the node", name)
		}
	}
}
