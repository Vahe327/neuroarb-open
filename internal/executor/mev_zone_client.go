package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"neuroarb/internal/txgate"
	"neuroarb/pkg/logger"
)

// MevZoneClient sends bundles to the MEV Zone block builder on Avalanche.
// Uses the eth_sendBundle JSON-RPC method (Flashbots-compatible).
// This is a fire-and-forget optimization — the primary TX path remains
// eth_sendRawTransaction via the local node.
type MevZoneClient struct {
	rpcURL  string
	tipAddr common.Address
	client  *http.Client

	// Stats
	totalSent    atomic.Uint64
	totalSuccess atomic.Uint64
	totalErrors  atomic.Uint64
}

// NewMevZoneClient creates a MEV Zone bundle submission client.
func NewMevZoneClient(rpcURL, tipAddr string) *MevZoneClient {
	return &MevZoneClient{
		rpcURL:  rpcURL,
		tipAddr: common.HexToAddress(tipAddr),
		client: &http.Client{
			Timeout:   2 * time.Second, // don't block the main TX path
			Transport: txgate.Transport(nil),
		},
	}
}

// jsonRPCRequest is a standard JSON-RPC 2.0 request.
type mevZoneRPCRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      int         `json:"id"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params"`
}

// mevZoneBundleParams matches eth_sendBundle parameter format.
type mevZoneBundleParams struct {
	Txs            []string `json:"txs"`            // ["0x<signed_raw_tx>"]
	MaxBlockNumber string   `json:"maxBlockNumber"` // "0x<hex>"
}

// mevZoneRPCResponse is a standard JSON-RPC 2.0 response.
type mevZoneRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mevZoneError   `json:"error,omitempty"`
}

type mevZoneError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// SendBundle submits a signed transaction as a bundle to the MEV Zone builder.
// rawTxHex should be the "0x"-prefixed hex-encoded signed transaction.
// targetBlock is the block number to target (current + 1).
// This is fire-and-forget — errors are logged but not propagated.
func (c *MevZoneClient) SendBundle(ctx context.Context, rawTxHex string, targetBlock uint64) {
	c.totalSent.Add(1)

	params := mevZoneBundleParams{
		Txs:            []string{rawTxHex},
		MaxBlockNumber: fmt.Sprintf("0x%x", targetBlock),
	}

	req := mevZoneRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "eth_sendBundle",
		Params:  []interface{}{params},
	}

	body, err := json.Marshal(req)
	if err != nil {
		c.totalErrors.Add(1)
		logger.Error("[MEV-ZONE] marshal request failed", logger.Err(err))
		return
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rpcURL, bytes.NewReader(body))
	if err != nil {
		c.totalErrors.Add(1)
		logger.Error("[MEV-ZONE] create request failed", logger.Err(err))
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(httpReq)
	if err != nil {
		c.totalErrors.Add(1)
		logger.Warn("[MEV-ZONE] bundle send failed",
			logger.Err(err),
			logger.Uint64("target_block", targetBlock),
		)
		return
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		c.totalErrors.Add(1)
		logger.Warn("[MEV-ZONE] read response failed", logger.Err(err))
		return
	}

	if resp.StatusCode != http.StatusOK {
		c.totalErrors.Add(1)
		logger.Warn("[MEV-ZONE] non-200 response",
			logger.Int("status", resp.StatusCode),
			logger.String("body", string(respBody)),
		)
		return
	}

	var rpcResp mevZoneRPCResponse
	if err := json.Unmarshal(respBody, &rpcResp); err != nil {
		c.totalErrors.Add(1)
		logger.Warn("[MEV-ZONE] unmarshal response failed",
			logger.Err(err),
			logger.String("body", string(respBody)),
		)
		return
	}

	if rpcResp.Error != nil {
		c.totalErrors.Add(1)
		logger.Warn("[MEV-ZONE] bundle rejected",
			logger.Int("code", rpcResp.Error.Code),
			logger.String("message", rpcResp.Error.Message),
			logger.Uint64("target_block", targetBlock),
		)
		return
	}

	c.totalSuccess.Add(1)
	logger.Info("[MEV-ZONE] bundle accepted",
		logger.Uint64("target_block", targetBlock),
		logger.String("result", string(rpcResp.Result)),
	)
}

// GetTipAddress returns the MEV Zone tip address for including priority tips.
func (c *MevZoneClient) GetTipAddress() common.Address {
	return c.tipAddr
}

// GetStats returns MEV Zone client statistics.
func (c *MevZoneClient) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"total_sent":    c.totalSent.Load(),
		"total_success": c.totalSuccess.Load(),
		"total_errors":  c.totalErrors.Load(),
	}
}
