package dex

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/shopspring/decimal"

	"neuroarb/internal/blockchain/evm"
	"neuroarb/pkg/logger"
)

var (
	ErrNoDEXConfigured = errors.New("no DEX configured")
	ErrNoRoute         = errors.New("no route found")
)

// MultiDEXRouter routes swaps through multiple DEXes to find the best price
type MultiDEXRouter struct {
	client *evm.EVMClient
	dexes  map[string]DEXClient
	mu     sync.RWMutex
}

// NewMultiDEXRouter creates a new multi-DEX router
func NewMultiDEXRouter(client *evm.EVMClient) *MultiDEXRouter {
	return &MultiDEXRouter{
		client: client,
		dexes:  make(map[string]DEXClient),
	}
}

// AddDEX adds a DEX to the router
func (r *MultiDEXRouter) AddDEX(name string, dex DEXClient) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dexes[name] = dex
	logger.Info("DEX added to router",
		logger.String("name", name),
		logger.String("type", string(dex.GetType())),
	)
}

// GetDEX returns a DEX by name
func (r *MultiDEXRouter) GetDEX(name string) (DEXClient, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	dex, ok := r.dexes[name]
	return dex, ok
}

// GetAllDEXes returns all configured DEXes
func (r *MultiDEXRouter) GetAllDEXes() map[string]DEXClient {
	r.mu.RLock()
	defer r.mu.RUnlock()

	result := make(map[string]DEXClient)
	for k, v := range r.dexes {
		result[k] = v
	}
	return result
}

// Quote represents a quote from a DEX (decimal.Decimal for financial values)
type Quote struct {
	DEX         string           `json:"dex"`
	AmountOut   *big.Int         `json:"amount_out"`
	PriceImpact decimal.Decimal  `json:"price_impact"`
	GasEstimate uint64           `json:"gas_estimate"`
	Route       []common.Address `json:"route"`
	Fee         *big.Int         `json:"fee"`
}

// BestQuote represents the best quote found
type BestQuote struct {
	Quote     *Quote   `json:"quote"`
	AllQuotes []*Quote `json:"all_quotes"`
}

// FindBestQuote finds the best quote across all DEXes
func (r *MultiDEXRouter) FindBestQuote(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (*BestQuote, error) {
	r.mu.RLock()
	dexes := make(map[string]DEXClient)
	for k, v := range r.dexes {
		dexes[k] = v
	}
	r.mu.RUnlock()

	if len(dexes) == 0 {
		return nil, ErrNoDEXConfigured
	}

	var wg sync.WaitGroup
	quoteChan := make(chan *Quote, len(dexes))
	errChan := make(chan error, len(dexes))

	for name, dex := range dexes {
		wg.Add(1)
		go func(name string, dex DEXClient) {
			defer wg.Done()

			estimate, err := dex.EstimateSwap(ctx, &SwapParams{
				TokenIn:  tokenIn,
				TokenOut: tokenOut,
				AmountIn: amountIn,
			})
			if err != nil {
				errChan <- fmt.Errorf("%s: %w", name, err)
				return
			}

			quoteChan <- &Quote{
				DEX:         name,
				AmountOut:   estimate.AmountOut,
				PriceImpact: estimate.PriceImpact,
				GasEstimate: estimate.GasEstimate,
				Route:       estimate.Route,
				Fee:         estimate.Fee,
			}
		}(name, dex)
	}

	wg.Wait()
	close(quoteChan)
	close(errChan)

	var quotes []*Quote
	for quote := range quoteChan {
		quotes = append(quotes, quote)
	}

	if len(quotes) == 0 {
		// Return first error if no quotes
		select {
		case err := <-errChan:
			return nil, err
		default:
			return nil, ErrNoRoute
		}
	}

	// Find best quote (highest amount out)
	var best *Quote
	for _, q := range quotes {
		if best == nil || q.AmountOut.Cmp(best.AmountOut) > 0 {
			best = q
		}
	}

	return &BestQuote{
		Quote:     best,
		AllQuotes: quotes,
	}, nil
}

// GetPricesFromAllDEXes gets prices from all DEXes
func (r *MultiDEXRouter) GetPricesFromAllDEXes(ctx context.Context, tokenIn, tokenOut common.Address, amountIn *big.Int) (map[string]*big.Int, error) {
	r.mu.RLock()
	dexes := make(map[string]DEXClient)
	for k, v := range r.dexes {
		dexes[k] = v
	}
	r.mu.RUnlock()

	prices := make(map[string]*big.Int)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for name, dex := range dexes {
		wg.Add(1)
		go func(name string, dex DEXClient) {
			defer wg.Done()

			price, err := dex.GetPrice(ctx, tokenIn, tokenOut, amountIn)
			if err != nil {
				logger.Debug("Failed to get price",
					logger.String("dex", name),
					logger.Err(err),
				)
				return
			}

			mu.Lock()
			prices[name] = price
			mu.Unlock()
		}(name, dex)
	}

	wg.Wait()

	return prices, nil
}

// GetReservesFromAllDEXes gets reserves from all DEXes
func (r *MultiDEXRouter) GetReservesFromAllDEXes(ctx context.Context, token0, token1 common.Address) (map[string]*Reserves, error) {
	r.mu.RLock()
	dexes := make(map[string]DEXClient)
	for k, v := range r.dexes {
		dexes[k] = v
	}
	r.mu.RUnlock()

	reserves := make(map[string]*Reserves)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for name, dex := range dexes {
		wg.Add(1)
		go func(name string, dex DEXClient) {
			defer wg.Done()

			pairAddr, err := dex.GetPairAddress(ctx, token0, token1)
			if err != nil {
				return
			}

			res, err := dex.GetReserves(ctx, pairAddr)
			if err != nil {
				return
			}

			mu.Lock()
			reserves[name] = res
			mu.Unlock()
		}(name, dex)
	}

	wg.Wait()

	return reserves, nil
}

// FindArbitrage finds arbitrage opportunities between DEXes
func (r *MultiDEXRouter) FindArbitrage(ctx context.Context, token0, token1 common.Address, amountIn *big.Int) (*ArbitrageOpportunity, error) {
	prices, err := r.GetPricesFromAllDEXes(ctx, token0, token1, amountIn)
	if err != nil {
		return nil, err
	}

	if len(prices) < 2 {
		return nil, errors.New("need at least 2 DEXes for arbitrage")
	}

	// Find min and max prices
	var minDEX, maxDEX string
	var minPrice, maxPrice *big.Int

	for name, price := range prices {
		if minPrice == nil || price.Cmp(minPrice) < 0 {
			minPrice = price
			minDEX = name
		}
		if maxPrice == nil || price.Cmp(maxPrice) > 0 {
			maxPrice = price
			maxDEX = name
		}
	}

	if minDEX == maxDEX {
		return nil, errors.New("no arbitrage opportunity")
	}

	// Calculate spread using decimal.Decimal for precision
	diff := decimal.NewFromBigInt(new(big.Int).Sub(maxPrice, minPrice), 0)
	minDec := decimal.NewFromBigInt(minPrice, 0)
	spreadPct := diff.Div(minDec).Mul(decimal.NewFromInt(100))

	minSpread := decimal.NewFromFloat(0.1)
	if spreadPct.LessThan(minSpread) { // Minimum 0.1% spread
		return nil, errors.New("spread too small")
	}

	return &ArbitrageOpportunity{
		Token0:       token0,
		Token1:       token1,
		BuyDEX:       minDEX,
		SellDEX:      maxDEX,
		BuyPrice:     minPrice,
		SellPrice:    maxPrice,
		SpreadPct:    spreadPct,
		AmountIn:     amountIn,
		PotentialOut: new(big.Int).Sub(maxPrice, minPrice),
	}, nil
}

// ArbitrageOpportunity represents an arbitrage opportunity (decimal.Decimal for financial values)
type ArbitrageOpportunity struct {
	Token0       common.Address  `json:"token0"`
	Token1       common.Address  `json:"token1"`
	BuyDEX       string          `json:"buy_dex"`
	SellDEX      string          `json:"sell_dex"`
	BuyPrice     *big.Int        `json:"buy_price"`
	SellPrice    *big.Int        `json:"sell_price"`
	SpreadPct    decimal.Decimal `json:"spread_pct"`
	AmountIn     *big.Int        `json:"amount_in"`
	PotentialOut *big.Int        `json:"potential_out"`
}

// ExecuteSwapOnBestDEX executes a swap on the DEX with the best price
func (r *MultiDEXRouter) ExecuteSwapOnBestDEX(ctx context.Context, params *SwapParams) (*SwapResult, error) {
	bestQuote, err := r.FindBestQuote(ctx, params.TokenIn, params.TokenOut, params.AmountIn)
	if err != nil {
		return nil, err
	}

	dex, ok := r.GetDEX(bestQuote.Quote.DEX)
	if !ok {
		return nil, fmt.Errorf("DEX %s not found", bestQuote.Quote.DEX)
	}

	// Set min amount out based on quote with slippage
	if params.MinAmountOut == nil {
		params.MinAmountOut = CalculateMinAmountOut(bestQuote.Quote.AmountOut, 100) // 1% slippage
	}

	tx, err := dex.BuildSwapTx(ctx, params)
	if err != nil {
		return nil, err
	}

	hash, err := r.client.SendTransaction(ctx, tx)
	if err != nil {
		return nil, err
	}

	return &SwapResult{
		TxHash:      hash,
		DEX:         bestQuote.Quote.DEX,
		AmountIn:    params.AmountIn,
		ExpectedOut: bestQuote.Quote.AmountOut,
	}, nil
}

// SwapResult represents the result of a swap execution
type SwapResult struct {
	TxHash      common.Hash `json:"tx_hash"`
	DEX         string      `json:"dex"`
	AmountIn    *big.Int    `json:"amount_in"`
	ExpectedOut *big.Int    `json:"expected_out"`
}
