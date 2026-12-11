package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/pkg/logger"
)

var yakStrategyABI abi.ABI

// WAVAX on Avalanche C-Chain — only reinvest strategies that pay in WAVAX.
var wavaxAddress = common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7")

func init() {
	const rawABI = `[
		{"name":"reinvest","type":"function","inputs":[],"outputs":[]},
		{"name":"estimateReinvestReward","type":"function","inputs":[],"outputs":[{"type":"uint256"}]},
		{"name":"depositToken","type":"function","inputs":[],"outputs":[{"type":"address"}]},
		{"name":"rewardToken","type":"function","inputs":[],"outputs":[{"type":"address"}]},
		{"name":"totalDeposits","type":"function","inputs":[],"outputs":[{"type":"uint256"}]},
		{"name":"MIN_TOKENS_TO_REINVEST","type":"function","inputs":[],"outputs":[{"type":"uint256"}]},
		{"name":"REINVEST_REWARD_BIPS","type":"function","inputs":[],"outputs":[{"type":"uint256"}]}
	]`
	var err error
	yakStrategyABI, err = abi.JSON(strings.NewReader(rawABI))
	if err != nil {
		panic("yak ABI parse: " + err.Error())
	}
}

// YakStrategy represents a Yield Yak strategy on Avalanche.
type YakStrategy struct {
	Address   common.Address
	Name      string
	FailCount int
	LastFail  time.Time
}

// YieldYakKeeper harvests Yield Yak strategies on Avalanche.
type YieldYakKeeper struct {
	client     *evm.EVMClient
	priceFeed  *PriceFeed
	minProfitD decimal.Decimal
	maxWorkers int

	strategiesMu sync.RWMutex
	strategies   []YakStrategy

	blacklistMu sync.RWMutex
	blacklist   map[common.Address]time.Time

	// Nonce serialization — prevents parallel TX nonce collisions
	nonceMu sync.Mutex

	totalCalls  atomic.Uint64
	totalProfit atomic.Int64
	failedCalls atomic.Uint64
}

type YieldYakKeeperConfig struct {
	Client     *evm.EVMClient
	PriceFeed  *PriceFeed
	MinProfitD decimal.Decimal
	MaxWorkers int
}

func NewYieldYakKeeper(cfg YieldYakKeeperConfig) *YieldYakKeeper {
	return &YieldYakKeeper{
		client:     cfg.Client,
		priceFeed:  cfg.PriceFeed,
		minProfitD: cfg.MinProfitD,
		maxWorkers: cfg.MaxWorkers,
		blacklist:  make(map[common.Address]time.Time),
	}
}

// yakAPYEntry represents Yield Yak API response entry.
type yakAPYEntry struct {
	Address string  `json:"address"`
	Name    string  `json:"name"`
	APY     float64 `json:"apy"`
}

// RefreshStrategies fetches strategies from Yield Yak API.
func (yk *YieldYakKeeper) RefreshStrategies(ctx context.Context) error {
	httpClient := &http.Client{Timeout: 15 * time.Second}

	// Yield Yak farms endpoint
	req, err := http.NewRequestWithContext(ctx, "GET", "https://staging-api.yieldyak.com/farms", nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("yieldyak API: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	var farms []yakAPYEntry
	if err := json.Unmarshal(body, &farms); err != nil {
		// API might return object wrapper — try parsing as map
		var wrapper map[string]json.RawMessage
		if err2 := json.Unmarshal(body, &wrapper); err2 != nil {
			return fmt.Errorf("yieldyak parse: %w (original: %w)", err2, err)
		}
		// Try "data" or "farms" key
		for _, key := range []string{"data", "farms"} {
			if raw, ok := wrapper[key]; ok {
				if err2 := json.Unmarshal(raw, &farms); err2 == nil {
					break
				}
			}
		}
	}

	var strats []YakStrategy
	for _, f := range farms {
		if f.Address == "" || !common.IsHexAddress(f.Address) {
			continue
		}
		strats = append(strats, YakStrategy{
			Address: common.HexToAddress(f.Address),
			Name:    f.Name,
		})
	}

	// Fallback: known high-TVL Yield Yak strategies if API fails
	if len(strats) == 0 {
		logger.Warn("[KEEPER][YAK] API returned 0 strategies, using known list")
		strats = yakKnownStrategies()
	}

	yk.strategiesMu.Lock()
	yk.strategies = strats
	yk.strategiesMu.Unlock()

	logger.Info("[KEEPER][YAK] strategies loaded",
		logger.Int("total", len(strats)),
	)
	return nil
}

// yakKnownStrategies returns a hand-curated list of known Yield Yak strategies on Avalanche.
func yakKnownStrategies() []YakStrategy {
	addrs := []struct {
		addr string
		name string
	}{
		{"0x957Ca4a4aA7CDc866CF430bb140753F04e273bC0", "YY AAVE AVAX"},
		{"0xaAc0F2d7630C0a97D14e3F4f1d3E3029E5B6B876", "YY PGL AVAX-USDC"},
		{"0xC4029ad66AAe4DCF3F8A8C67F4000EAFE49E6d10", "YY JOE AVAX-USDC"},
	}
	strats := make([]YakStrategy, len(addrs))
	for i, a := range addrs {
		strats[i] = YakStrategy{
			Address: common.HexToAddress(a.addr),
			Name:    a.name,
		}
	}
	return strats
}

// ScanAndReinvest scans all strategies and reinvests profitable ones.
func (yk *YieldYakKeeper) ScanAndReinvest(ctx context.Context) {
	yk.strategiesMu.RLock()
	strats := make([]YakStrategy, len(yk.strategies))
	copy(strats, yk.strategies)
	yk.strategiesMu.RUnlock()

	if len(strats) == 0 {
		return
	}

	avaxPrice := yk.priceFeed.Get("AVAX")
	if avaxPrice.IsZero() {
		logger.Warn("[KEEPER][YAK] no AVAX price, skipping")
		return
	}

	wallet := yk.client.GetWallet()
	if wallet == nil {
		logger.Error("[KEEPER][YAK] no wallet configured")
		return
	}
	callerAddr := wallet.Address()

	sem := make(chan struct{}, yk.maxWorkers)
	var wg sync.WaitGroup
	scanned, reinvested := 0, 0
	var mu sync.Mutex

	for i := range strats {
		s := &strats[i]
		if yk.isBlacklisted(s.Address) {
			continue
		}
		if s.FailCount > 0 && time.Since(s.LastFail) < time.Hour {
			continue
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(strat *YakStrategy) {
			defer wg.Done()
			defer func() { <-sem }()

			ok := yk.tryReinvest(ctx, strat, callerAddr, avaxPrice)
			mu.Lock()
			scanned++
			if ok {
				reinvested++
			}
			mu.Unlock()
		}(s)
	}
	wg.Wait()

	logger.Info("[KEEPER][YAK] scan complete",
		logger.Int("scanned", scanned),
		logger.Int("reinvested", reinvested),
		logger.Uint64("total_calls", yk.totalCalls.Load()),
		logger.Int64("total_profit_micro_usd", yk.totalProfit.Load()),
	)
}

func (yk *YieldYakKeeper) tryReinvest(ctx context.Context, strat *YakStrategy, caller common.Address, avaxPrice decimal.Decimal) bool {
	addr := strat.Address

	// Step 0: Check rewardToken() — only harvest if reward is WAVAX.
	// Dead/junk tokens (BIRD, YTS, OLIVE, etc.) waste gas with zero value.
	rtData, err := yakStrategyABI.Pack("rewardToken")
	if err == nil {
		rtCtx, rtCancel := context.WithTimeout(ctx, 2*time.Second)
		rtResult, rtErr := yk.client.CallContract(rtCtx, ethereum.CallMsg{
			To:   &addr,
			Data: rtData,
		})
		rtCancel()
		if rtErr == nil && len(rtResult) >= 32 {
			rewardAddr := common.BytesToAddress(rtResult[12:32])
			if rewardAddr != wavaxAddress {
				// Not WAVAX — blacklist permanently to avoid wasting RPC calls
				yk.addBlacklist(addr, 30*24*time.Hour)
				return false
			}
		}
	}

	// Step 1: estimateReinvestReward() — reward in WAVAX (verified above).
	callData, err := yakStrategyABI.Pack("estimateReinvestReward")
	if err != nil {
		return false
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	result, err := yk.client.CallContract(callCtx, ethereum.CallMsg{
		To:   &addr,
		Data: callData,
	})
	cancel()
	if err != nil || len(result) < 32 {
		return false
	}

	rewardWei := new(big.Int).SetBytes(result[:32])
	if rewardWei.Sign() <= 0 {
		return false
	}

	// Step 2: Check if gas cost is acceptable (gas is in AVAX, reward is in unknown token)
	reinvestData, err := yakStrategyABI.Pack("reinvest")
	if err != nil {
		return false
	}
	gasCtx, gasCancel := context.WithTimeout(ctx, 3*time.Second)
	gasLimit, err := yk.client.EstimateGas(gasCtx, ethereum.CallMsg{
		From: caller,
		To:   &addr,
		Data: reinvestData,
	})
	gasCancel()
	if err != nil {
		strat.FailCount++
		strat.LastFail = time.Now()
		if strat.FailCount >= 5 {
			yk.addBlacklist(addr, 24*time.Hour)
		}
		return false
	}

	gasPriceCtx, gpCancel := context.WithTimeout(ctx, 2*time.Second)
	gasPrice, err := yk.client.GetGasPrice(gasPriceCtx)
	gpCancel()
	if err != nil {
		return false
	}

	gasCostWei := new(big.Int).Mul(big.NewInt(int64(gasLimit)), gasPrice)
	gasCostD := decimal.NewFromBigInt(gasCostWei, -18)
	gasCostUSD := gasCostD.Mul(avaxPrice)

	// Reward is WAVAX (verified in Step 0), so we can calculate USD profit
	rewardD := decimal.NewFromBigInt(rewardWei, -18)
	rewardUSD := rewardD.Mul(avaxPrice)
	netProfit := rewardUSD.Sub(gasCostUSD)

	if netProfit.LessThan(yk.minProfitD) {
		return false
	}

	// Step 3: Execute reinvest
	logger.Info("[KEEPER][YAK] reinvesting",
		logger.String("strategy", addr.Hex()),
		logger.String("name", strat.Name),
		logger.String("reward_wavax", rewardD.StringFixed(6)),
		logger.String("reward_usd", rewardUSD.StringFixed(4)),
		logger.String("gas_usd", gasCostUSD.StringFixed(4)),
		logger.String("net_usd", netProfit.StringFixed(4)),
	)

	txHash, err := yk.sendReinvestTx(ctx, addr, caller, reinvestData, gasLimit, gasPrice)
	if err != nil {
		logger.Error("[KEEPER][YAK] reinvest TX failed",
			logger.String("strategy", addr.Hex()),
			logger.Err(err),
		)
		yk.failedCalls.Add(1)
		strat.FailCount++
		strat.LastFail = time.Now()
		return false
	}

	yk.totalCalls.Add(1)
	profitMicro := netProfit.Mul(decimal.NewFromInt(1_000_000)).IntPart()
	yk.totalProfit.Add(profitMicro)
	strat.FailCount = 0

	logger.Info("[KEEPER][YAK] reinvest SUCCESS",
		logger.String("strategy", addr.Hex()),
		logger.String("tx", txHash.Hex()),
		logger.String("net_profit_usd", netProfit.StringFixed(4)),
	)
	return true
}

func (yk *YieldYakKeeper) sendReinvestTx(
	ctx context.Context,
	strategy common.Address,
	caller common.Address,
	data []byte,
	gasLimit uint64,
	gasPrice *big.Int,
) (common.Hash, error) {
	// Serialize TX sending to prevent nonce collisions from parallel goroutines
	yk.nonceMu.Lock()
	defer yk.nonceMu.Unlock()

	wallet := yk.client.GetWallet()

	nonceCtx, nc := context.WithTimeout(ctx, 3*time.Second)
	nonce, err := yk.client.GetPendingNonce(nonceCtx, caller)
	nc()
	if err != nil {
		return common.Hash{}, fmt.Errorf("nonce: %w", err)
	}

	gasLimit = gasLimit * 11 / 10

	// Avalanche — EIP-1559
	tip := new(big.Int).Set(gasPrice)
	tip.Div(tip, big.NewInt(4))
	if tip.Sign() <= 0 {
		tip = big.NewInt(1_000_000_000)
	}
	tx, err := wallet.BuildAndSignEIP1559Transaction(nonce, strategy, big.NewInt(0), gasLimit, tip, gasPrice, data)
	if err != nil {
		return common.Hash{}, fmt.Errorf("sign: %w", err)
	}

	sendCtx, sc := context.WithTimeout(ctx, 10*time.Second)
	hash, err := yk.client.SendTransaction(sendCtx, tx)
	sc()
	return hash, err
}

func (yk *YieldYakKeeper) isBlacklisted(addr common.Address) bool {
	yk.blacklistMu.RLock()
	defer yk.blacklistMu.RUnlock()
	exp, ok := yk.blacklist[addr]
	return ok && time.Now().Before(exp)
}

func (yk *YieldYakKeeper) addBlacklist(addr common.Address, dur time.Duration) {
	yk.blacklistMu.Lock()
	yk.blacklist[addr] = time.Now().Add(dur)
	yk.blacklistMu.Unlock()
	logger.Warn("[KEEPER][YAK] blacklisted strategy",
		logger.String("strategy", addr.Hex()),
	)
}

// Stats returns current keeper stats.
func (yk *YieldYakKeeper) Stats() (calls, failed uint64, profitMicroUSD int64) {
	return yk.totalCalls.Load(), yk.failedCalls.Load(), yk.totalProfit.Load()
}
