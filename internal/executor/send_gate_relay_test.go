package executor

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"neuroarb/internal/txgate"
)

// The relay URLs are fixed in code, so the shared HTTP clients are tested.
func TestRelayClientsFollowGate(t *testing.T) {
	url, hits := countingServer(t)
	t.Cleanup(txgate.Shutdown)

	clients := map[string]*http.Client{
		"bsc private relay":  bscRelayHTTPClient,
		"liquidation relays": liqPrivateHTTPClient,
	}
	post := func(c *http.Client) error {
		resp, err := c.Post(url, "application/json", strings.NewReader("{}"))
		if err == nil {
			resp.Body.Close()
		}
		return err
	}

	if err := txgate.Init("auto", ""); err != nil {
		t.Fatal(err)
	}
	for name, c := range clients {
		if err := post(c); err != nil {
			t.Fatalf("%s: open gate refused: %v", name, err)
		}
	}
	txgate.EmergencyStop()
	before := hits.Load()
	for name, c := range clients {
		if err := post(c); !errors.Is(err, txgate.ErrClosed) {
			t.Errorf("%s: want ErrClosed, got %v", name, err)
		}
	}
	if hits.Load() != before {
		t.Error("request left with the gate closed")
	}
}

// No nonce is reserved while closed, so none is skipped after resuming.
func TestNonceNotReservedWhileGateClosed(t *testing.T) {
	t.Cleanup(txgate.Shutdown)
	if err := txgate.Init("auto", ""); err != nil {
		t.Fatal(err)
	}
	e := &Executor{}
	addr := common.Address{1}
	e.nonceManagers.Store("local:"+addr.Hex(), &NonceManager{
		current: 7, pending: nil, epoch: txgate.Epoch(),
	})
	txgate.Pause()
	if _, err := e.getNonce(context.Background(), "local", nil, addr); !errors.Is(err, txgate.ErrClosed) {
		t.Fatalf("want ErrClosed, got %v", err)
	}
	v, _ := e.nonceManagers.Load("local:" + addr.Hex())
	if got := v.(*NonceManager).current; got != 7 {
		t.Fatalf("nonce advanced to %d", got)
	}
}
