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
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/pkg/logger"
)

// beefyStrategyABI — minimal ABI for Beefy strategy contracts.
var beefyStrategyABI abi.ABI

func init() {
	const rawABI = `[
		{"name":"harvest","type":"function","inputs":[{"name":"callFeeRecipient","type":"address"}],"outputs":[]},
		{"name":"callReward","type":"function","inputs":[],"outputs":[{"type":"uint256"}]},
		{"name":"lastHarvest","type":"function","inputs":[],"outputs":[{"type":"uint256"}]},
		{"name":"vault","type":"function","inputs":[],"outputs":[{"type":"address"}]},
		{"name":"keeper","type":"function","inputs":[],"outputs":[{"type":"address"}]},
		{"name":"paused","type":"function","inputs":[],"outputs":[{"type":"bool"}]}
	]`
	var err error
	beefyStrategyABI, err = abi.JSON(strings.NewReader(rawABI))
	if err != nil {
		panic("beefy ABI parse: " + err.Error())
	}
}

// BeefyVault represents a Beefy vault from the API.
type BeefyVault struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Chain    string `json:"chain"`
	Status   string `json:"status"`
	Strategy string `json:"strategy"`

	// Runtime fields
	strategyAddr common.Address
	failCount    int
	lastFail     time.Time
}

// BeefyKeeper harvests Beefy Finance vaults on a single chain.
type BeefyKeeper struct {
	chain       string // "bsc" or "avalanche"
	beefyChain  string // "bsc" or "avax" (Beefy API naming)
	nativeToken string // "BNB" or "AVAX"
	client      *evm.EVMClient
	priceFeed   *PriceFeed
	minProfitD  decimal.Decimal
	minTVL      decimal.Decimal
	maxWorkers  int

	vaultsMu sync.RWMutex
	vaults   []BeefyVault

	// Blacklist: strategies that consistently revert
	blacklistMu sync.RWMutex
	blacklist   map[common.Address]time.Time // addr → expiry

	// Nonce serialization — prevents parallel TX nonce collisions
	nonceMu sync.Mutex

	// Stats
	totalCalls  atomic.Uint64
	totalProfit atomic.Int64 // USD cents × 100 (i.e. microdollars for precision)
	failedCalls atomic.Uint64
}

// BeefyKeeperConfig holds configuration for a single-chain Beefy keeper.
type BeefyKeeperConfig struct {
	Chain       string // "bsc" or "avalanche"
	BeefyChain  string // "bsc" or "avax"
	NativeToken string // "BNB" or "AVAX"
	Client      *evm.EVMClient
	PriceFeed   *PriceFeed
	MinProfitD  decimal.Decimal
	MinTVL      decimal.Decimal
	MaxWorkers  int
}

func NewBeefyKeeper(cfg BeefyKeeperConfig) *BeefyKeeper {
	return &BeefyKeeper{
		chain:       cfg.Chain,
		beefyChain:  cfg.BeefyChain,
		nativeToken: cfg.NativeToken,
		client:      cfg.Client,
		priceFeed:   cfg.PriceFeed,
		minProfitD:  cfg.MinProfitD,
		minTVL:      cfg.MinTVL,
		maxWorkers:  cfg.MaxWorkers,
		blacklist:   make(map[common.Address]time.Time),
	}
}

// RefreshVaults fetches active vaults from the Beefy API.
func (bk *BeefyKeeper) RefreshVaults(ctx context.Context) error {
	httpClient := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.beefy.finance/vaults", nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("beefy API: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	var allVaults []BeefyVault
	if err := json.Unmarshal(body, &allVaults); err != nil {
		return fmt.Errorf("beefy parse: %w", err)
	}

	var filtered []BeefyVault
	for _, v := range allVaults {
		if v.Chain != bk.beefyChain || v.Status != "active" || v.Strategy == "" {
			continue
		}
		if !common.IsHexAddress(v.Strategy) {
			continue
		}
		v.strategyAddr = common.HexToAddress(v.Strategy)
		filtered = append(filtered, v)
	}

	bk.vaultsMu.Lock()
	bk.vaults = filtered
	bk.vaultsMu.Unlock()

	logger.Info("[KEEPER][BEEFY] vaults loaded",
		logger.String("chain", bk.chain),
		logger.Int("total", len(filtered)),
	)
	return nil
}

// ScanAndHarvest scans all vaults and harvests profitable ones.
func (bk *BeefyKeeper) ScanAndHarvest(ctx context.Context) {
	bk.vaultsMu.RLock()
	vaults := make([]BeefyVault, len(bk.vaults))
	copy(vaults, bk.vaults)
	bk.vaultsMu.RUnlock()

	if len(vaults) == 0 {
		return
	}

	nativePrice := bk.priceFeed.Get(bk.nativeToken)
	if nativePrice.IsZero() {
		logger.Warn("[KEEPER][BEEFY] no native price, skipping",
			logger.String("chain", bk.chain),
		)
		return
	}

	wallet := bk.client.GetWallet()
	if wallet == nil {
		logger.Error("[KEEPER][BEEFY] no wallet configured",
			logger.String("chain", bk.chain),
		)
		return
	}
	callerAddr := wallet.Address()

	sem := make(chan struct{}, bk.maxWorkers)
	var wg sync.WaitGroup
	scanned, harvested := 0, 0
	var mu sync.Mutex

	for i := range vaults {
		v := &vaults[i]
		if bk.isBlacklisted(v.strategyAddr) {
			continue
		}
		// Cooldown after failure: 1 hour
		if v.failCount > 0 && time.Since(v.lastFail) < time.Hour {
			continue
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(vault *BeefyVault) {
			defer wg.Done()
			defer func() { <-sem }()

			ok := bk.tryHarvest(ctx, vault, callerAddr, nativePrice)
			mu.Lock()
			scanned++
			if ok {
				harvested++
			}
			mu.Unlock()
		}(v)
	}
	wg.Wait()

	logger.Info("[KEEPER][BEEFY] scan complete",
		logger.String("chain", bk.chain),
		logger.Int("scanned", scanned),
		logger.Int("harvested", harvested),
		logger.Uint64("total_calls", bk.totalCalls.Load()),
		logger.Int64("total_profit_micro_usd", bk.totalProfit.Load()),
	)
}

func (bk *BeefyKeeper) tryHarvest(ctx context.Context, vault *BeefyVault, caller common.Address, nativePrice decimal.Decimal) bool {
	strategy := vault.strategyAddr

	// Step 1: callReward() — how much native token the caller gets
	callData, err := beefyStrategyABI.Pack("callReward")
	if err != nil {
		return false
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	result, err := bk.client.CallContract(callCtx, ethereum.CallMsg{
		To:   &strategy,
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

	// Step 2: Estimate profit
	rewardD := decimal.NewFromBigInt(rewardWei, -18)
	rewardUSD := rewardD.Mul(nativePrice)

	// Estimate gas cost
	harvestData, err := beefyStrategyABI.Pack("harvest", caller)
	if err != nil {
		return false
	}
	gasCtx, gasCancel := context.WithTimeout(ctx, 3*time.Second)
	gasLimit, err := bk.client.EstimateGas(gasCtx, ethereum.CallMsg{
		From: caller,
		To:   &strategy,
		Data: harvestData,
	})
	gasCancel()
	if err != nil {
		// Harvest would revert
		vault.failCount++
		vault.lastFail = time.Now()
		if vault.failCount >= 5 {
			bk.addBlacklist(strategy, 24*time.Hour)
		}
		return false
	}

	gasPriceCtx, gpCancel := context.WithTimeout(ctx, 2*time.Second)
	gasPrice, err := bk.client.GetGasPrice(gasPriceCtx)
	gpCancel()
	if err != nil {
		return false
	}

	gasCostWei := new(big.Int).Mul(big.NewInt(int64(gasLimit)), gasPrice)
	gasCostD := decimal.NewFromBigInt(gasCostWei, -18)
	gasCostUSD := gasCostD.Mul(nativePrice)
	netProfit := rewardUSD.Sub(gasCostUSD)

	if netProfit.LessThan(bk.minProfitD) {
		return false
	}

	// Step 3: Execute harvest
	logger.Info("[KEEPER][BEEFY] harvesting",
		logger.String("chain", bk.chain),
		logger.String("vault", vault.ID),
		logger.String("strategy", strategy.Hex()),
		logger.String("reward_usd", rewardUSD.StringFixed(4)),
		logger.String("gas_usd", gasCostUSD.StringFixed(4)),
		logger.String("net_usd", netProfit.StringFixed(4)),
	)

	txHash, err := bk.sendHarvestTx(ctx, strategy, caller, harvestData, gasLimit, gasPrice)
	if err != nil {
		logger.Error("[KEEPER][BEEFY] harvest TX failed",
			logger.String("chain", bk.chain),
			logger.String("vault", vault.ID),
			logger.Err(err),
		)
		bk.failedCalls.Add(1)
		vault.failCount++
		vault.lastFail = time.Now()
		return false
	}

	bk.totalCalls.Add(1)
	profitMicro := netProfit.Mul(decimal.NewFromInt(1_000_000)).IntPart()
	bk.totalProfit.Add(profitMicro)
	vault.failCount = 0

	logger.Info("[KEEPER][BEEFY] harvest SUCCESS",
		logger.String("chain", bk.chain),
		logger.String("vault", vault.ID),
		logger.String("tx", txHash.Hex()),
		logger.String("net_profit_usd", netProfit.StringFixed(4)),
	)
	return true
}

func (bk *BeefyKeeper) sendHarvestTx(
	ctx context.Context,
	strategy common.Address,
	caller common.Address,
	data []byte,
	gasLimit uint64,
	gasPrice *big.Int,
) (common.Hash, error) {
	// Serialize TX sending to prevent nonce collisions from parallel goroutines
	bk.nonceMu.Lock()
	defer bk.nonceMu.Unlock()

	wallet := bk.client.GetWallet()

	nonceCtx, nc := context.WithTimeout(ctx, 3*time.Second)
	nonce, err := bk.client.GetPendingNonce(nonceCtx, caller)
	nc()
	if err != nil {
		return common.Hash{}, fmt.Errorf("nonce: %w", err)
	}

	// Add 10% gas buffer
	gasLimit = gasLimit * 11 / 10

	var tx *types.Transaction

	// BSC: legacy TX; Avalanche: EIP-1559
	chainID := bk.client.GetChainID()
	if chainID.Int64() == 56 {
		// BSC — legacy
		tx, err = wallet.BuildAndSignTransaction(nonce, strategy, big.NewInt(0), gasLimit, gasPrice, data)
	} else {
		// Avalanche — EIP-1559
		tip := new(big.Int).Set(gasPrice)
		tip.Div(tip, big.NewInt(4)) // 25% tip
		if tip.Sign() <= 0 {
			tip = big.NewInt(1_000_000_000) // 1 gwei min
		}
		tx, err = wallet.BuildAndSignEIP1559Transaction(nonce, strategy, big.NewInt(0), gasLimit, tip, gasPrice, data)
	}
	if err != nil {
		return common.Hash{}, fmt.Errorf("sign: %w", err)
	}

	sendCtx, sc := context.WithTimeout(ctx, 10*time.Second)
	hash, err := bk.client.SendTransaction(sendCtx, tx)
	sc()
	return hash, err
}

func (bk *BeefyKeeper) isBlacklisted(addr common.Address) bool {
	bk.blacklistMu.RLock()
	defer bk.blacklistMu.RUnlock()
	exp, ok := bk.blacklist[addr]
	return ok && time.Now().Before(exp)
}

func (bk *BeefyKeeper) addBlacklist(addr common.Address, dur time.Duration) {
	bk.blacklistMu.Lock()
	bk.blacklist[addr] = time.Now().Add(dur)
	bk.blacklistMu.Unlock()
	logger.Warn("[KEEPER][BEEFY] blacklisted strategy",
		logger.String("chain", bk.chain),
		logger.String("strategy", addr.Hex()),
	)
}

// Stats returns current keeper stats.
func (bk *BeefyKeeper) Stats() (calls, failed uint64, profitMicroUSD int64) {
	return bk.totalCalls.Load(), bk.failedCalls.Load(), bk.totalProfit.Load()
}
