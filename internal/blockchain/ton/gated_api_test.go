package ton

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/ton"

	"neuroarb/internal/txgate"
)

type fakeAPI struct {
	ton.APIClientWrapped
	sent *int
}

func (f fakeAPI) SendExternalMessage(context.Context, *tlb.ExternalMessage) error {
	*f.sent++
	return nil
}
func (f fakeAPI) WithRetry(...int) ton.APIClientWrapped          { return f }
func (f fakeAPI) WithTimeout(time.Duration) ton.APIClientWrapped { return f }
func (f fakeAPI) WaitForBlock(uint32) ton.APIClientWrapped       { return f }

func TestGatedAPIAndDerivedClients(t *testing.T) {
	t.Cleanup(txgate.Shutdown)
	sent := 0
	api := gateAPI(fakeAPI{sent: &sent})
	clients := []ton.APIClientWrapped{api, api.WithRetry(), api.WithTimeout(time.Second), api.WaitForBlock(1)}

	txgate.Shutdown()
	for i, c := range clients {
		if err := c.SendExternalMessage(context.Background(), nil); !errors.Is(err, txgate.ErrClosed) {
			t.Errorf("client %d: want ErrClosed, got %v", i, err)
		}
	}
	w := &Wallet{api: api}
	if err := w.Send(context.Background(), nil); !errors.Is(err, txgate.ErrClosed) {
		t.Errorf("Wallet.Send: want ErrClosed, got %v", err)
	}
	if sent != 0 {
		t.Fatalf("%d messages sent with the gate closed", sent)
	}

	if err := txgate.Init("auto", ""); err != nil {
		t.Fatal(err)
	}
	if err := api.SendExternalMessage(context.Background(), nil); err != nil || sent != 1 {
		t.Fatalf("open gate: sent=%d err=%v", sent, err)
	}
}
