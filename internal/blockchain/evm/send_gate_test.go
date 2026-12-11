package evm_test

import (
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/config"
)

// fakeRPC is a local JSON-RPC node that counts submitted transactions.
func fakeRPC(t *testing.T) (url string, sends *atomic.Int32) {
	t.Helper()
	sends = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		var result any = "0x1"
		switch {
		case strings.HasPrefix(req.Method, "eth_send"):
			sends.Add(1)
			result = "0x" + strings.Repeat("11", 32)
		case req.Method == "eth_chainId":
			result = "0x539"
		case req.Method == "eth_syncing":
			result = false
		case req.Method == "eth_getTransactionReceipt":
			result = nil
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, sends
}

func signedTx(t *testing.T) *types.Transaction {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := common.HexToAddress("0x000000000000000000000000000000000000dEaD")
	tx, err := types.SignTx(types.NewTx(&types.LegacyTx{To: &to, Gas: 21000, GasPrice: big.NewInt(1)}),
		types.LatestSignerForChainID(big.NewInt(1337)), key)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func newClient(t *testing.T, url string) *evm.EVMClient {
	t.Helper()
	cfg := &config.EVMChainConfig{ChainID: 1337}
	cfg.RPC.Primary = url
	client, err := evm.NewEVMClient(cfg, "local")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// With the gate never opened, no send method may reach the node.
func TestSendMethodsRefusedWhileGateClosed(t *testing.T) {
	url, sends := fakeRPC(t)
	client := newClient(t, url)
	tx := signedTx(t)

	for name, send := range map[string]func(context.Context) error{
		"SendTransaction": func(ctx context.Context) error { _, err := client.SendTransaction(ctx, tx); return err },
		"SendTransactionViaEndpoint": func(ctx context.Context) error {
			_, err := client.SendTransactionViaEndpoint(ctx, tx, url)
			return err
		},
		"SendTransactionSync": func(ctx context.Context) error { _, _, err := client.SendTransactionSync(ctx, tx); return err },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		before := sends.Load()
		err := send(ctx)
		cancel()
		if err == nil {
			t.Errorf("%s: sent with the gate closed", name)
		}
		if got := sends.Load() - before; got != 0 {
			t.Errorf("%s: %d transactions reached the node", name, got)
		}
	}
}

func TestSigningRefusedWhileGateClosed(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	wallet, err := evm.NewWalletFromPrivateKey(common.Bytes2Hex(crypto.FromECDSA(key)), big.NewInt(1337))
	if err != nil {
		t.Fatal(err)
	}
	to := common.Address{1}
	if _, err := wallet.BuildAndSignTransaction(0, to, big.NewInt(0), 21000, big.NewInt(1), nil); err == nil {
		t.Error("BuildAndSignTransaction signed with the gate closed")
	}
	if _, err := wallet.BuildAndSignEIP1559Transaction(0, to, big.NewInt(0), 21000, big.NewInt(1), big.NewInt(1), nil); err == nil {
		t.Error("BuildAndSignEIP1559Transaction signed with the gate closed")
	}
	if _, err := wallet.SignEIP712(common.Hash{1}, common.Hash{2}); err == nil {
		t.Error("SignEIP712 signed with the gate closed")
	}
}
