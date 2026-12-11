package services

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"
	"golang.org/x/time/rate"

	blockchainCommon "neuroarb/internal/blockchain/common"
	"neuroarb/internal/blockchain/evm"
	"neuroarb/internal/blockchain/ton"
	"neuroarb/internal/state"
	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// BalanceSyncer periodically fetches wallet balances from blockchains
// and updates StateManager, PostgreSQL, and Redis cache
type BalanceSyncer struct {
	postgres     *postgres.Client
	stateManager *state.StateManager
	tonClient    *ton.TONClient
	evmClients   map[string]*evm.EVMClient
	redisClient  *redis.Client

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Sync interval - 1 second for real-time updates
	syncInterval time.Duration

	// Price cache (to avoid hitting price API too frequently)
	priceCache   map[string]decimal.Decimal
	priceCacheMu sync.RWMutex

	// Rate limiter for CoinGecko API (free tier: ~10-30 req/min)
	coinGeckoLimiter *rate.Limiter
}

// CachedBalance is the Redis cache structure for balance
type CachedBalance struct {
	Chain         string          `json:"chain"`
	WalletAddress string          `json:"wallet_address"`
	TokenAddress  string          `json:"token_address"`
	TokenSymbol   string          `json:"token_symbol"`
	Balance       string          `json:"balance"`
	Decimals      int             `json:"decimals"`
	PriceUSD      decimal.Decimal `json:"price_usd"`
	BalanceUSD    decimal.Decimal `json:"balance_usd"`
	LastSynced    time.Time       `json:"last_synced"`
}

// NewBalanceSyncer creates a new balance syncer
func NewBalanceSyncer(
	pgClient *postgres.Client,
	stateManager *state.StateManager,
	tonClient *ton.TONClient,
	evmClients map[string]*evm.EVMClient,
) *BalanceSyncer {
	ctx, cancel := context.WithCancel(context.Background())

	return &BalanceSyncer{
		postgres:         pgClient,
		stateManager:     stateManager,
		tonClient:        tonClient,
		evmClients:       evmClients,
		ctx:              ctx,
		cancel:           cancel,
		syncInterval:     1 * time.Second, // Real-time: every 1 second
		priceCache:       make(map[string]decimal.Decimal),
		coinGeckoLimiter: rate.NewLimiter(rate.Every(3*time.Second), 1), // CoinGecko free tier: 1 req per 3s
	}
}

// SetRedisClient sets the Redis client for caching
func (bs *BalanceSyncer) SetRedisClient(client *redis.Client) {
	bs.redisClient = client
}

// Start starts the balance syncer background goroutine
func (bs *BalanceSyncer) Start() error {
	logger.Info("Starting balance syncer",
		logger.Duration("interval", bs.syncInterval),
	)

	// Load initial prices
	bs.loadPriceCache()

	// Do initial sync immediately
	bs.syncAllBalances()

	// Start periodic sync (every 1 second)
	bs.wg.Add(1)
	go bs.syncLoop()

	// Start refresh listener
	bs.wg.Add(1)
	go bs.refreshListener()

	// Start price updater (less frequent)
	bs.wg.Add(1)
	go bs.priceUpdateLoop()

	logger.Info("Balance syncer started")

	return nil
}

// Stop stops the balance syncer
func (bs *BalanceSyncer) Stop() {
	logger.Info("Stopping balance syncer")
	bs.cancel()
	bs.wg.Wait()
	logger.Info("Balance syncer stopped")
}

func (bs *BalanceSyncer) loadPriceCache() {
	// Fetch real prices from CoinGecko API
	bs.fetchPricesFromAPI()
}

// fetchPricesFromAPI fetches current prices from CoinGecko API
func (bs *BalanceSyncer) fetchPricesFromAPI() {
	ctx, cancel := context.WithTimeout(bs.ctx, 10*time.Second)
	defer cancel()

	// Rate limit CoinGecko API calls (free tier is strict)
	if err := bs.coinGeckoLimiter.Wait(ctx); err != nil {
		logger.Warn("CoinGecko rate limiter wait failed", logger.Err(err))
		return
	}

	// CoinGecko API - free tier, no API key needed
	url := "https://api.coingecko.com/api/v3/simple/price?ids=the-open-network,binancecoin,ethereum,avalanche-2&vs_currencies=usd"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		logger.Warn("Failed to create price API request", logger.Err(err))
		return
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		logger.Warn("Failed to fetch prices from API", logger.Err(err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		logger.Warn("Price API returned non-OK status",
			logger.Int("status", resp.StatusCode),
		)
		return
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		logger.Warn("Failed to read price API response", logger.Err(err))
		return
	}

	// Parse response: {"the-open-network":{"usd":5.5},"binancecoin":{"usd":600},"ethereum":{"usd":3500}}
	var priceData map[string]map[string]float64
	if err := json.Unmarshal(body, &priceData); err != nil {
		logger.Warn("Failed to parse price API response", logger.Err(err))
		return
	}

	bs.priceCacheMu.Lock()
	defer bs.priceCacheMu.Unlock()

	// Update prices from API response
	if ton, ok := priceData["the-open-network"]; ok {
		if usd, ok := ton["usd"]; ok && usd > 0 {
			bs.priceCache["TON"] = decimal.NewFromFloat(usd)
			logger.Debug("Updated TON price from API", logger.Float64("price", usd))
		}
	}

	if bnb, ok := priceData["binancecoin"]; ok {
		if usd, ok := bnb["usd"]; ok && usd > 0 {
			bs.priceCache["BNB"] = decimal.NewFromFloat(usd)
			logger.Debug("Updated BNB price from API", logger.Float64("price", usd))
		}
	}

	if eth, ok := priceData["ethereum"]; ok {
		if usd, ok := eth["usd"]; ok && usd > 0 {
			bs.priceCache["ETH"] = decimal.NewFromFloat(usd)
			logger.Debug("Updated ETH price from API", logger.Float64("price", usd))
		}
	}

	if avax, ok := priceData["avalanche-2"]; ok {
		if usd, ok := avax["usd"]; ok && usd > 0 {
			bs.priceCache["AVAX"] = decimal.NewFromFloat(usd)
			// Push AVAX price to stateManager so on-chain executor can use it
			if bs.stateManager != nil {
				bs.stateManager.SetNativeTokenPrice("avalanche", decimal.NewFromFloat(usd))
			}
			logger.Debug("Updated AVAX price from API", logger.Float64("price", usd))
		}
	}

	logger.Info("Loaded prices from CoinGecko API",
		logger.String("TON", bs.priceCache["TON"].String()),
		logger.String("BNB", bs.priceCache["BNB"].String()),
		logger.String("ETH", bs.priceCache["ETH"].String()),
		logger.String("AVAX", bs.priceCache["AVAX"].String()),
	)
}

// priceUpdateLoop updates prices periodically
func (bs *BalanceSyncer) priceUpdateLoop() {
	defer bs.wg.Done()

	// Update prices every 30 seconds
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-bs.ctx.Done():
			return
		case <-ticker.C:
			bs.updatePrices()
		}
	}
}

// updatePrices fetches current prices from real sources
// First tries StateManager (DEX prices), then falls back to CoinGecko API
func (bs *BalanceSyncer) updatePrices() {
	updated := false

	// Try to get prices from StateManager price state (from scanners)
	// TON price
	if price, ok := bs.stateManager.GetPriceFloat("ton", "stonfi", "TON", "USDT"); ok && price > 0 {
		bs.priceCacheMu.Lock()
		bs.priceCache["TON"] = decimal.NewFromFloat(price)
		bs.priceCacheMu.Unlock()
		updated = true
	}

	// BNB price (from BSC)
	if price, ok := bs.stateManager.GetPriceFloat("bsc", "pancakeswap", "WBNB", "USDT"); ok && price > 0 {
		bs.priceCacheMu.Lock()
		bs.priceCache["BNB"] = decimal.NewFromFloat(price)
		bs.priceCacheMu.Unlock()
		updated = true
	}

	// ETH price (from Arbitrum)
	if price, ok := bs.stateManager.GetPriceFloat("arbitrum", "uniswap", "WETH", "USDT"); ok && price > 0 {
		bs.priceCacheMu.Lock()
		bs.priceCache["ETH"] = decimal.NewFromFloat(price)
		bs.priceCacheMu.Unlock()
		updated = true
	}

	// If no prices from StateManager, fetch from external API
	if !updated {
		bs.fetchPricesFromAPI()
	}
}

// getPrice returns cached price for a symbol
func (bs *BalanceSyncer) getPrice(symbol string) decimal.Decimal {
	bs.priceCacheMu.RLock()
	defer bs.priceCacheMu.RUnlock()

	if price, ok := bs.priceCache[symbol]; ok {
		return price
	}
	return decimal.Zero
}

// syncLoop runs periodic balance sync every 1 second
func (bs *BalanceSyncer) syncLoop() {
	defer bs.wg.Done()

	ticker := time.NewTicker(bs.syncInterval)
	defer ticker.Stop()

	for {
		select {
		case <-bs.ctx.Done():
			return
		case <-ticker.C:
			bs.syncAllBalances()
		}
	}
}

// refreshListener listens for manual refresh requests from StateManager
// Uses blocking channel operations instead of polling to reduce CPU
func (bs *BalanceSyncer) refreshListener() {
	defer bs.wg.Done()

	chains := []string{"ton", "bsc", "arbitrum", "avalanche", "sonic", "base", "solana"}

	// Register and collect refresh channels
	refreshChans := make(map[string]chan struct{})
	for _, chain := range chains {
		ch := make(chan struct{}, 1)
		bs.stateManager.RegisterBalanceRefreshChannel(chain, ch)
		refreshChans[chain] = ch
	}

	// Create merged channel for all refresh requests
	merged := make(chan string, 10)

	// Start goroutines to forward chain-specific signals to merged channel
	for chain, ch := range refreshChans {
		go func(chainName string, refreshCh chan struct{}) {
			for {
				select {
				case <-bs.ctx.Done():
					return
				case <-refreshCh:
					select {
					case merged <- chainName:
					default:
						// Drop if merged channel is full
					}
				}
			}
		}(chain, ch)
	}

	// Main loop - blocks on merged channel, no polling
	for {
		select {
		case <-bs.ctx.Done():
			return
		case chain := <-merged:
			logger.Debug("Manual balance refresh requested",
				logger.String("chain", chain),
			)
			bs.syncChainBalance(chain)
		}
	}
}

// syncAllBalances syncs balances for all chains
func (bs *BalanceSyncer) syncAllBalances() {
	// Collect wallets: first from postgres DB, then fill gaps from StateManager (config-loaded)
	walletMap := make(map[string]string) // chain -> address

	if bs.postgres != nil {
		wallets, err := bs.postgres.GetWallets()
		if err != nil {
			logger.Warn("Failed to get wallets for balance sync", logger.Err(err))
		} else {
			for _, w := range wallets {
				if w.Address != "" {
					walletMap[w.Chain] = w.Address
					bs.stateManager.SetWalletAddress(w.Chain, w.Address)
				}
			}
		}
	}

	// Merge config-loaded wallets from StateManager (set by WalletsHandler from config.yaml)
	for chain, addr := range bs.stateManager.GetAllWalletAddresses() {
		if _, exists := walletMap[chain]; !exists && addr != "" {
			walletMap[chain] = addr
		}
	}

	if len(walletMap) == 0 {
		return
	}

	// Sync each wallet in parallel for speed
	var wg sync.WaitGroup
	for chain, addr := range walletMap {
		wg.Add(1)
		go func(c, a string) {
			defer wg.Done()
			bs.syncWalletBalance(c, a)
		}(chain, addr)
	}
	wg.Wait()
}

// syncChainBalance syncs balances for a specific chain
func (bs *BalanceSyncer) syncChainBalance(chain string) {
	// Try postgres first
	if bs.postgres != nil {
		wallets, err := bs.postgres.GetWallets()
		if err == nil {
			for _, wallet := range wallets {
				if wallet.Chain == chain {
					bs.syncWalletBalance(wallet.Chain, wallet.Address)
					return
				}
			}
		}
	}
	// Fallback to StateManager (config-loaded wallets)
	addr := bs.stateManager.GetWalletAddress(chain)
	if addr != "" {
		bs.syncWalletBalance(chain, addr)
	}
}

// syncWalletBalance fetches and updates balance for a single wallet
func (bs *BalanceSyncer) syncWalletBalance(chain, address string) {
	if address == "" {
		return
	}

	ctx, cancel := context.WithTimeout(bs.ctx, 5*time.Second)
	defer cancel()

	switch chain {
	case "ton":
		bs.syncTONBalance(ctx, address)
	case "bsc", "arbitrum", "avalanche", "sonic", "base":
		bs.syncEVMBalance(ctx, chain, address)
	}
}

// syncTONBalance fetches TON balance and updates all stores
func (bs *BalanceSyncer) syncTONBalance(ctx context.Context, address string) {
	if bs.tonClient == nil {
		return
	}

	balance, err := bs.tonClient.GetBalance(ctx, address)
	if err != nil {
		logger.Debug("Failed to get TON balance",
			logger.String("address", address),
			logger.Err(err),
		)
		return
	}

	// Convert from nanoTON to TON (9 decimals)
	balanceDecimal := decimal.NewFromBigInt(balance, -9)
	tonPrice := bs.getPrice("TON")
	balanceUsd := balanceDecimal.Mul(tonPrice)

	// 1. Update StateManager (for in-memory access)
	bs.stateManager.UpdateBalance("ton", "TON", &blockchainCommon.Balance{
		Token:      "native",
		Symbol:     "TON",
		Amount:     balance,
		Balance:    balance,
		Decimals:   9,
		Chain:      blockchainCommon.ChainTON,
		Price:      tonPrice,
		BalanceUsd: balanceUsd,
	})

	// 2. Save to PostgreSQL (persistent storage)
	if bs.postgres != nil {
		err := bs.postgres.SaveBalance(
			"ton",
			address,
			"native",
			"TON",
			balance.String(),
			9,
			tonPrice,
			balanceUsd,
		)
		if err != nil {
			logger.Debug("Failed to save TON balance to DB", logger.Err(err))
		}
	}

	// 3. Cache in Redis (fast access)
	bs.cacheBalance("ton", address, "native", "TON", balance.String(), 9, tonPrice, balanceUsd)
}

// syncEVMBalance fetches EVM chain balance and updates all stores
func (bs *BalanceSyncer) syncEVMBalance(ctx context.Context, chain, address string) {
	client, ok := bs.evmClients[chain]
	if !ok || client == nil {
		return
	}

	addr := common.HexToAddress(address)
	balance, err := client.GetBalance(ctx, addr)
	if err != nil {
		logger.Debug("Failed to get EVM balance",
			logger.String("chain", chain),
			logger.String("address", address),
			logger.Err(err),
		)
		return
	}

	// Convert from wei to native token (18 decimals)
	balanceDecimal := decimal.NewFromBigInt(balance, -18)

	// Get native token info and price
	var symbol string
	var price decimal.Decimal
	var chainType blockchainCommon.ChainType

	switch chain {
	case "bsc":
		symbol = "BNB"
		price = bs.getPrice("BNB")
		chainType = blockchainCommon.ChainBSC
	case "arbitrum":
		symbol = "ETH"
		price = bs.getPrice("ETH")
		chainType = blockchainCommon.ChainArbitrum
	case "avalanche":
		symbol = "AVAX"
		price = bs.getPrice("AVAX")
		chainType = blockchainCommon.ChainType("avalanche")
	case "sonic":
		symbol = "S"
		price = bs.getPrice("S")
		chainType = blockchainCommon.ChainType("sonic")
	case "base":
		symbol = "ETH"
		price = bs.getPrice("ETH")
		chainType = blockchainCommon.ChainType("base")
	default:
		symbol = "ETH"
		price = bs.getPrice("ETH")
		chainType = blockchainCommon.ChainType(chain)
	}

	balanceUsd := balanceDecimal.Mul(price)

	// 1. Update StateManager (for in-memory access)
	bs.stateManager.UpdateBalance(chain, symbol, &blockchainCommon.Balance{
		Token:      "native",
		Symbol:     symbol,
		Amount:     balance,
		Balance:    balance,
		Decimals:   18,
		Chain:      chainType,
		Price:      price,
		BalanceUsd: balanceUsd,
	})

	// 2. Save to PostgreSQL (persistent storage)
	if bs.postgres != nil {
		err := bs.postgres.SaveBalance(
			chain,
			address,
			"native",
			symbol,
			balance.String(),
			18,
			price,
			balanceUsd,
		)
		if err != nil {
			logger.Debug("Failed to save EVM balance to DB", logger.Err(err))
		}
	}

	// 3. Cache in Redis (fast access)
	bs.cacheBalance(chain, address, "native", symbol, balance.String(), 18, price, balanceUsd)
}

// cacheBalance saves balance to Redis cache
func (bs *BalanceSyncer) cacheBalance(
	chain, walletAddress, tokenAddress, symbol string,
	balance string,
	decimals int,
	price, balanceUsd decimal.Decimal,
) {
	if bs.redisClient == nil {
		return
	}

	cached := CachedBalance{
		Chain:         chain,
		WalletAddress: walletAddress,
		TokenAddress:  tokenAddress,
		TokenSymbol:   symbol,
		Balance:       balance,
		Decimals:      decimals,
		PriceUSD:      price,
		BalanceUSD:    balanceUsd,
		LastSynced:    time.Now(),
	}

	data, err := json.Marshal(cached)
	if err != nil {
		return
	}

	key := "neuroarb:balance:" + chain + ":" + walletAddress + ":" + tokenAddress
	ctx, cancel := context.WithTimeout(bs.ctx, 2*time.Second)
	defer cancel()

	// Cache for 30 seconds (longer than sync interval for resilience)
	err = bs.redisClient.Set(ctx, key, data, 30*time.Second).Err()
	if err != nil {
		logger.Debug("Failed to cache balance in Redis",
			logger.String("key", key),
			logger.Err(err),
		)
	}
}

// GetCachedBalance gets balance from Redis cache
func (bs *BalanceSyncer) GetCachedBalance(chain, walletAddress, tokenAddress string) (*CachedBalance, error) {
	if bs.redisClient == nil {
		return nil, nil
	}

	key := "neuroarb:balance:" + chain + ":" + walletAddress + ":" + tokenAddress
	ctx, cancel := context.WithTimeout(bs.ctx, 2*time.Second)
	defer cancel()

	data, err := bs.redisClient.Get(ctx, key).Bytes()
	if err != nil {
		return nil, err
	}

	var cached CachedBalance
	if err := json.Unmarshal(data, &cached); err != nil {
		return nil, err
	}

	return &cached, nil
}

// GetAllCachedBalances gets all cached balances for a chain
func (bs *BalanceSyncer) GetAllCachedBalances(chain string) ([]CachedBalance, error) {
	if bs.redisClient == nil {
		return nil, nil
	}

	pattern := "neuroarb:balance:" + chain + ":*"
	ctx, cancel := context.WithTimeout(bs.ctx, 5*time.Second)
	defer cancel()

	// Use SCAN instead of KEYS to avoid blocking Redis on large keyspaces
	var keys []string
	iter := bs.redisClient.Scan(ctx, 0, pattern, 100).Iterator()
	for iter.Next(ctx) {
		keys = append(keys, iter.Val())
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}

	var balances []CachedBalance
	for _, key := range keys {
		data, err := bs.redisClient.Get(ctx, key).Bytes()
		if err != nil {
			continue
		}

		var cached CachedBalance
		if err := json.Unmarshal(data, &cached); err != nil {
			continue
		}
		balances = append(balances, cached)
	}

	return balances, nil
}

// SyncTokenBalance syncs a specific token balance (for tokens/jettons)
func (bs *BalanceSyncer) SyncTokenBalance(chain, walletAddress, tokenAddress string) error {
	ctx, cancel := context.WithTimeout(bs.ctx, 5*time.Second)
	defer cancel()

	switch chain {
	case "ton":
		return bs.syncJettonBalance(ctx, walletAddress, tokenAddress)
	case "bsc", "arbitrum", "avalanche", "sonic", "base":
		return bs.syncERC20Balance(ctx, chain, walletAddress, tokenAddress)
	default:
		return nil
	}
}

// syncJettonBalance fetches jetton balance
func (bs *BalanceSyncer) syncJettonBalance(ctx context.Context, walletAddress, jettonMaster string) error {
	if bs.tonClient == nil {
		return nil
	}

	balance, err := bs.tonClient.GetJettonBalance(ctx, walletAddress, jettonMaster)
	if err != nil {
		return err
	}

	// Update StateManager
	bs.stateManager.UpdateBalance("ton", jettonMaster, &blockchainCommon.Balance{
		Token:      jettonMaster,
		Symbol:     "JETTON",
		Amount:     balance,
		Balance:    balance,
		Decimals:   9,
		Chain:      blockchainCommon.ChainTON,
		Price:      decimal.Zero,
		BalanceUsd: decimal.Zero,
	})

	// Save to PostgreSQL
	if bs.postgres != nil {
		bs.postgres.SaveBalance("ton", walletAddress, jettonMaster, "JETTON", balance.String(), 9, decimal.Zero, decimal.Zero)
	}

	// Cache in Redis
	bs.cacheBalance("ton", walletAddress, jettonMaster, "JETTON", balance.String(), 9, decimal.Zero, decimal.Zero)

	return nil
}

// syncERC20Balance fetches ERC20 token balance
func (bs *BalanceSyncer) syncERC20Balance(ctx context.Context, chain, walletAddress, tokenAddress string) error {
	client, ok := bs.evmClients[chain]
	if !ok || client == nil {
		return nil
	}

	wallet := common.HexToAddress(walletAddress)
	token := common.HexToAddress(tokenAddress)

	balance, err := client.GetTokenBalance(ctx, token, wallet)
	if err != nil {
		return err
	}

	// Get token info
	symbol, _ := client.GetTokenSymbol(ctx, tokenAddress)
	if symbol == "" {
		symbol = "TOKEN"
	}

	decimals, _ := client.GetTokenDecimals(ctx, tokenAddress)
	if decimals == 0 {
		decimals = 18
	}

	var chainType blockchainCommon.ChainType
	switch chain {
	case "bsc":
		chainType = blockchainCommon.ChainBSC
	case "arbitrum":
		chainType = blockchainCommon.ChainArbitrum
	default:
		chainType = blockchainCommon.ChainType(chain)
	}

	// Update StateManager
	bs.stateManager.UpdateBalance(chain, tokenAddress, &blockchainCommon.Balance{
		Token:      tokenAddress,
		Symbol:     symbol,
		Amount:     balance,
		Balance:    balance,
		Decimals:   int(decimals),
		Chain:      chainType,
		Price:      decimal.Zero,
		BalanceUsd: decimal.Zero,
	})

	// Save to PostgreSQL
	if bs.postgres != nil {
		bs.postgres.SaveBalance(chain, walletAddress, tokenAddress, symbol, balance.String(), int(decimals), decimal.Zero, decimal.Zero)
	}

	// Cache in Redis
	bs.cacheBalance(chain, walletAddress, tokenAddress, symbol, balance.String(), int(decimals), decimal.Zero, decimal.Zero)

	return nil
}
