package solana

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gagliardetto/solana-go"

	"neuroarb/internal/txgate"
)

func TestGatedRPCBlocksSubmission(t *testing.T) {
	t.Cleanup(txgate.Shutdown)
	var sends atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "sendTransaction" {
			sends.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": strings.Repeat("1", 64)})
	}))
	defer srv.Close()

	client := newGatedClient(srv.URL)
	tx := &solana.Transaction{Signatures: []solana.Signature{{1}}}

	txgate.Shutdown()
	if _, err := client.SendTransaction(context.Background(), tx); !errors.Is(err, txgate.ErrClosed) {
		t.Fatalf("want ErrClosed, got %v", err)
	}
	if sends.Load() != 0 {
		t.Fatal("transaction reached the node")
	}

	if err := txgate.Init("auto", ""); err != nil {
		t.Fatal(err)
	}
	_, _ = client.SendTransaction(context.Background(), tx)
	if sends.Load() != 1 {
		t.Fatal("open gate did not send")
	}
}
