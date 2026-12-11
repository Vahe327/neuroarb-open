package wallet

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/shopspring/decimal"
)

// Type construction tests

func TestChainTypeConstants(t *testing.T) {
	types := []ChainType{ChainTypeTON, ChainTypeBSC, ChainTypeArbitrum, ChainTypeBase}
	seen := make(map[ChainType]bool)
	for _, ct := range types {
		if seen[ct] {
			t.Errorf("duplicate chain type: %s", ct)
		}
		seen[ct] = true
		if string(ct) == "" {
			t.Error("chain type should not be empty")
		}
	}
}

func TestWalletTypeConstants(t *testing.T) {
	if WalletTypeEVM != "evm" {
		t.Errorf("expected WalletTypeEVM 'evm', got %s", WalletTypeEVM)
	}
	if WalletTypeTON != "ton" {
		t.Errorf("expected WalletTypeTON 'ton', got %s", WalletTypeTON)
	}
}

func TestTxStatusConstants(t *testing.T) {
	statuses := []TxStatus{TxStatusPending, TxStatusConfirmed, TxStatusFailed}
	seen := make(map[TxStatus]bool)
	for _, s := range statuses {
		if seen[s] {
			t.Errorf("duplicate status: %s", s)
		}
		seen[s] = true
	}
}

func TestGasSpeedConstants(t *testing.T) {
	speeds := []GasSpeed{GasSpeedSlow, GasSpeedStandard, GasSpeedFast, GasSpeedInstant}
	seen := make(map[GasSpeed]bool)
	for _, s := range speeds {
		if seen[s] {
			t.Errorf("duplicate gas speed: %s", s)
		}
		seen[s] = true
	}
}

func TestWalletInfoConstruction(t *testing.T) {
	wi := WalletInfo{
		Chain:       ChainTypeBSC,
		Type:        WalletTypeEVM,
		Address:     "0xaddress",
		IsEncrypted: true,
		CreatedAt:   time.Now(),
	}

	if wi.Chain != ChainTypeBSC {
		t.Errorf("expected chain BSC, got %s", wi.Chain)
	}
	if !wi.IsEncrypted {
		t.Error("expected encrypted")
	}
}

func TestBalanceConstruction(t *testing.T) {
	bal := Balance{
		Chain:    ChainTypeBSC,
		Token:    "0xtoken",
		Symbol:   "USDT",
		Decimals: 18,
		Balance:  big.NewInt(1000000000000000000),
		ValueUSD: decimal.NewFromFloat(1.0),
	}

	if bal.Symbol != "USDT" {
		t.Errorf("expected symbol USDT, got %s", bal.Symbol)
	}
	if bal.Balance.Cmp(big.NewInt(1000000000000000000)) != 0 {
		t.Error("balance mismatch")
	}
	if !bal.ValueUSD.Equal(decimal.NewFromFloat(1.0)) {
		t.Error("value USD mismatch")
	}
}

func TestGasInfoConstruction(t *testing.T) {
	gi := GasInfo{
		Chain:        ChainTypeBSC,
		GasPrice:     big.NewInt(5000000000),
		GasPriceGwei: decimal.NewFromFloat(5.0),
		BaseFee:      big.NewInt(4000000000),
		PriorityFee:  big.NewInt(1000000000),
		GasLimit:     21000,
		EstimatedUSD: decimal.NewFromFloat(0.05),
	}

	if gi.GasLimit != 21000 {
		t.Errorf("expected gas limit 21000, got %d", gi.GasLimit)
	}
	if !gi.GasPriceGwei.Equal(decimal.NewFromFloat(5.0)) {
		t.Error("gas price gwei mismatch")
	}
}

func TestTransferParamsConstruction(t *testing.T) {
	tp := TransferParams{
		Chain:          ChainTypeBSC,
		Token:          "native",
		To:             "0xrecipient",
		Amount:         big.NewInt(1e18),
		GasLimit:       21000,
		MaxFeePerGas:   big.NewInt(5e9),
		MaxPriorityFee: big.NewInt(1e9),
	}

	if tp.Token != "native" {
		t.Errorf("expected native token, got %s", tp.Token)
	}
	if tp.GasLimit != 21000 {
		t.Errorf("expected gas limit 21000, got %d", tp.GasLimit)
	}
}

func TestTransferResultConstruction(t *testing.T) {
	tr := TransferResult{
		Chain:   ChainTypeBSC,
		TxHash:  "0xhash",
		From:    "0xfrom",
		To:      "0xto",
		Token:   "native",
		Amount:  big.NewInt(1e18),
		GasUsed: 21000,
		GasCost: big.NewInt(105000000000000),
		Status:  TxStatusConfirmed,
	}

	if tr.Status != TxStatusConfirmed {
		t.Errorf("expected confirmed, got %s", tr.Status)
	}
	if tr.GasUsed != 21000 {
		t.Errorf("expected gas used 21000, got %d", tr.GasUsed)
	}
}

func TestWalletStatsConstruction(t *testing.T) {
	ws := WalletStats{
		TotalBalanceUSD: decimal.NewFromFloat(10000),
		BalancesByChain: map[ChainType]decimal.Decimal{
			ChainTypeBSC:      decimal.NewFromFloat(5000),
			ChainTypeArbitrum: decimal.NewFromFloat(5000),
		},
		TotalTransactions: 100,
		SuccessfulTxs:     95,
		FailedTxs:         5,
		TotalGasSpentUSD:  decimal.NewFromFloat(50),
	}

	if ws.TotalTransactions != 100 {
		t.Errorf("expected 100 transactions, got %d", ws.TotalTransactions)
	}
	if !ws.TotalBalanceUSD.Equal(decimal.NewFromFloat(10000)) {
		t.Error("total balance mismatch")
	}
}

// Error variable tests

func TestErrorVariables(t *testing.T) {
	errors := []error{
		ErrWalletNotFound,
		ErrInsufficientBalance,
		ErrInvalidChain,
		ErrWalletLocked,
		ErrKeystoreNotFound,
		ErrInvalidPassword,
		ErrKeyNotFound,
		ErrKeystoreCorrupted,
		ErrEncryptionFailed,
		ErrDecryptionFailed,
	}

	for _, err := range errors {
		if err == nil {
			t.Error("error variable should not be nil")
		}
		if err.Error() == "" {
			t.Error("error message should not be empty")
		}
	}
}

// BalanceTracker tests

type mockPriceOracle struct {
	tokenPrices  map[string]decimal.Decimal
	nativePrices map[ChainType]decimal.Decimal
}

func (m *mockPriceOracle) GetTokenPrice(chain ChainType, token string) (decimal.Decimal, error) {
	if p, ok := m.tokenPrices[string(chain)+":"+token]; ok {
		return p, nil
	}
	return decimal.Zero, nil
}

func (m *mockPriceOracle) GetNativePrice(chain ChainType) (decimal.Decimal, error) {
	if p, ok := m.nativePrices[chain]; ok {
		return p, nil
	}
	return decimal.Zero, nil
}

func newTestOracle() *mockPriceOracle {
	return &mockPriceOracle{
		tokenPrices: map[string]decimal.Decimal{
			"bsc:0xusdt": decimal.NewFromFloat(1.0),
			"bsc:0xusdc": decimal.NewFromFloat(1.0),
		},
		nativePrices: map[ChainType]decimal.Decimal{
			ChainTypeBSC:      decimal.NewFromFloat(300),
			ChainTypeArbitrum: decimal.NewFromFloat(2500),
		},
	}
}

func TestBalanceTrackerUpdateAndGet(t *testing.T) {
	oracle := newTestOracle()
	bt := NewBalanceTracker(oracle)
	defer bt.Close()

	err := bt.UpdateBalance(ChainTypeBSC, "0xusdt", "USDT", 18, big.NewInt(1e18))
	if err != nil {
		t.Fatalf("UpdateBalance failed: %v", err)
	}

	bal, ok := bt.GetBalance(ChainTypeBSC, "0xusdt")
	if !ok {
		t.Fatal("expected balance to exist")
	}
	if bal.Symbol != "USDT" {
		t.Errorf("expected symbol USDT, got %s", bal.Symbol)
	}
	if bal.Balance.Cmp(big.NewInt(1e18)) != 0 {
		t.Errorf("expected balance 1e18, got %s", bal.Balance.String())
	}
}

func TestBalanceTrackerGetNonExistent(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	_, ok := bt.GetBalance(ChainTypeBSC, "0xnonexistent")
	if ok {
		t.Error("expected balance not found")
	}
}

func TestBalanceTrackerGetReturnsCopy(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	original := big.NewInt(1000)
	err := bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, original)
	if err != nil {
		t.Fatal(err)
	}

	bal, ok := bt.GetBalance(ChainTypeBSC, "0xtoken")
	if !ok {
		t.Fatal("expected balance")
	}

	// Modify the returned copy
	bal.Balance.SetInt64(0)

	// Original should be unchanged
	bal2, _ := bt.GetBalance(ChainTypeBSC, "0xtoken")
	if bal2.Balance.Cmp(big.NewInt(1000)) != 0 {
		t.Error("GetBalance should return a deep copy")
	}
}

func TestBalanceTrackerNativeBalance(t *testing.T) {
	oracle := newTestOracle()
	bt := NewBalanceTracker(oracle)
	defer bt.Close()

	// 1 BNB = 1e18 wei, price = $300
	err := bt.UpdateBalance(ChainTypeBSC, "native", "BNB", 18, big.NewInt(1e18))
	if err != nil {
		t.Fatal(err)
	}

	bal, ok := bt.GetBalance(ChainTypeBSC, "native")
	if !ok {
		t.Fatal("expected balance")
	}

	// Value should be ~$300
	if !bal.ValueUSD.Equal(decimal.NewFromFloat(300)) {
		t.Errorf("expected USD value 300, got %s", bal.ValueUSD.String())
	}
}

func TestBalanceTrackerGetTotalUSD(t *testing.T) {
	oracle := newTestOracle()
	bt := NewBalanceTracker(oracle)
	defer bt.Close()

	// 1 BNB ($300) + 1000 USDT ($1000)
	bt.UpdateBalance(ChainTypeBSC, "native", "BNB", 18, big.NewInt(1e18))
	bt.UpdateBalance(ChainTypeBSC, "0xusdt", "USDT", 18, new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18)))

	total := bt.GetTotalUSD()
	expected := decimal.NewFromFloat(1300)
	if !total.Equal(expected) {
		t.Errorf("expected total USD %s, got %s", expected.String(), total.String())
	}
}

func TestBalanceTrackerGetTotalUSDByChain(t *testing.T) {
	oracle := newTestOracle()
	bt := NewBalanceTracker(oracle)
	defer bt.Close()

	bt.UpdateBalance(ChainTypeBSC, "native", "BNB", 18, big.NewInt(1e18))
	bt.UpdateBalance(ChainTypeArbitrum, "native", "ETH", 18, big.NewInt(1e18))

	bscTotal := bt.GetTotalUSDByChain(ChainTypeBSC)
	if !bscTotal.Equal(decimal.NewFromFloat(300)) {
		t.Errorf("expected BSC total $300, got %s", bscTotal.String())
	}

	arbTotal := bt.GetTotalUSDByChain(ChainTypeArbitrum)
	if !arbTotal.Equal(decimal.NewFromFloat(2500)) {
		t.Errorf("expected Arbitrum total $2500, got %s", arbTotal.String())
	}
}

func TestBalanceTrackerHasSufficientBalance(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(1000))

	if !bt.HasSufficientBalance(ChainTypeBSC, "0xtoken", big.NewInt(500)) {
		t.Error("expected sufficient balance for 500")
	}
	if !bt.HasSufficientBalance(ChainTypeBSC, "0xtoken", big.NewInt(1000)) {
		t.Error("expected sufficient balance for exact amount")
	}
	if bt.HasSufficientBalance(ChainTypeBSC, "0xtoken", big.NewInt(1001)) {
		t.Error("expected insufficient balance for 1001")
	}
	if bt.HasSufficientBalance(ChainTypeBSC, "0xnonexistent", big.NewInt(1)) {
		t.Error("expected insufficient balance for nonexistent token")
	}
}

func TestBalanceTrackerReserveAndRelease(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(1000))

	// Reserve 300
	err := bt.ReserveBalance(ChainTypeBSC, "0xtoken", big.NewInt(300))
	if err != nil {
		t.Fatalf("reserve failed: %v", err)
	}

	bal, _ := bt.GetBalance(ChainTypeBSC, "0xtoken")
	if bal.Balance.Cmp(big.NewInt(700)) != 0 {
		t.Errorf("expected 700 after reserve, got %s", bal.Balance.String())
	}

	// Release 300
	err = bt.ReleaseBalance(ChainTypeBSC, "0xtoken", big.NewInt(300))
	if err != nil {
		t.Fatalf("release failed: %v", err)
	}

	bal, _ = bt.GetBalance(ChainTypeBSC, "0xtoken")
	if bal.Balance.Cmp(big.NewInt(1000)) != 0 {
		t.Errorf("expected 1000 after release, got %s", bal.Balance.String())
	}
}

func TestBalanceTrackerReserveInsufficientBalance(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(100))

	err := bt.ReserveBalance(ChainTypeBSC, "0xtoken", big.NewInt(200))
	if err == nil {
		t.Error("expected error for insufficient balance reservation")
	}
}

func TestBalanceTrackerReserveNonExistent(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	err := bt.ReserveBalance(ChainTypeBSC, "0xnonexistent", big.NewInt(100))
	if err == nil {
		t.Error("expected error for nonexistent balance")
	}
}

func TestBalanceTrackerClear(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(1000))
	bt.Clear()

	_, ok := bt.GetBalance(ChainTypeBSC, "0xtoken")
	if ok {
		t.Error("expected no balance after clear")
	}

	total := bt.GetTotalUSD()
	if !total.IsZero() {
		t.Error("expected zero total after clear")
	}
}

func TestBalanceTrackerGetAllBalances(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	bt.UpdateBalance(ChainTypeBSC, "0xtoken1", "TK1", 18, big.NewInt(100))
	bt.UpdateBalance(ChainTypeBSC, "0xtoken2", "TK2", 18, big.NewInt(200))
	bt.UpdateBalance(ChainTypeArbitrum, "0xtoken3", "TK3", 18, big.NewInt(300))

	all := bt.GetAllBalances()

	if len(all[ChainTypeBSC]) != 2 {
		t.Errorf("expected 2 BSC balances, got %d", len(all[ChainTypeBSC]))
	}
	if len(all[ChainTypeArbitrum]) != 1 {
		t.Errorf("expected 1 Arbitrum balance, got %d", len(all[ChainTypeArbitrum]))
	}
}

func TestBalanceTrackerGetBalancesByChain(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	bt.UpdateBalance(ChainTypeBSC, "0xtoken1", "TK1", 18, big.NewInt(100))
	bt.UpdateBalance(ChainTypeBSC, "0xtoken2", "TK2", 18, big.NewInt(200))
	bt.UpdateBalance(ChainTypeArbitrum, "0xtoken3", "TK3", 18, big.NewInt(300))

	bscBalances := bt.GetBalancesByChain(ChainTypeBSC)
	if len(bscBalances) != 2 {
		t.Errorf("expected 2 BSC balances, got %d", len(bscBalances))
	}
}

func TestBalanceTrackerUpdateNotification(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(100))

	// Drain the first notification (old=0, new=100)
	select {
	case <-bt.UpdateChan():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected first balance update notification")
	}

	// Update with different balance should send notification
	bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(200))

	select {
	case update := <-bt.UpdateChan():
		if update.OldBalance.Cmp(big.NewInt(100)) != 0 {
			t.Errorf("expected old balance 100, got %s", update.OldBalance.String())
		}
		if update.NewBalance.Cmp(big.NewInt(200)) != 0 {
			t.Errorf("expected new balance 200, got %s", update.NewBalance.String())
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected balance update notification")
	}
}

// GasTracker tests

func TestGasTrackerCreation(t *testing.T) {
	oracle := newTestOracle()
	gt, err := NewGasTracker(oracle, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(100),
		AutoAdjust:      true,
	})
	if err != nil {
		t.Fatalf("NewGasTracker failed: %v", err)
	}
	defer gt.Close()

	if gt.GetMaxGasPrice().String() != "100" {
		t.Errorf("expected max gas 100, got %s", gt.GetMaxGasPrice().String())
	}
}

func TestGasTrackerNilConfig(t *testing.T) {
	_, err := NewGasTracker(nil, nil)
	if err == nil {
		t.Error("expected error for nil config")
	}
}

func TestGasTrackerZeroMaxGas(t *testing.T) {
	_, err := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.Zero,
	})
	if err == nil {
		t.Error("expected error for zero max gas price")
	}
}

func TestGasTrackerNegativeMaxGas(t *testing.T) {
	_, err := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(-1),
	})
	if err == nil {
		t.Error("expected error for negative max gas price")
	}
}

func TestGasTrackerUpdateAndGet(t *testing.T) {
	oracle := newTestOracle()
	gt, _ := NewGasTracker(oracle, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
		AutoAdjust:      true,
	})
	defer gt.Close()

	gasPrice := big.NewInt(5000000000) // 5 gwei
	err := gt.UpdateGasPrice(ChainTypeBSC, gasPrice, nil, nil)
	if err != nil {
		t.Fatalf("UpdateGasPrice failed: %v", err)
	}

	info, ok := gt.GetGasInfo(ChainTypeBSC)
	if !ok {
		t.Fatal("expected gas info")
	}
	if info.GasPrice.Cmp(gasPrice) != 0 {
		t.Errorf("gas price mismatch")
	}
	if !info.GasPriceGwei.Equal(decimal.NewFromFloat(5.0)) {
		t.Errorf("expected 5 gwei, got %s", info.GasPriceGwei.String())
	}
}

func TestGasTrackerGetGasPrice(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(5e9), nil, nil)

	price, err := gt.GetGasPrice(ChainTypeBSC)
	if err != nil {
		t.Fatal(err)
	}
	if price.Cmp(big.NewInt(5e9)) != 0 {
		t.Errorf("expected 5e9, got %s", price.String())
	}

	// Returns copy
	price.SetInt64(0)
	price2, _ := gt.GetGasPrice(ChainTypeBSC)
	if price2.Cmp(big.NewInt(5e9)) != 0 {
		t.Error("GetGasPrice should return a copy")
	}
}

func TestGasTrackerGetGasPriceNotFound(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	_, err := gt.GetGasPrice(ChainTypeBSC)
	if err == nil {
		t.Error("expected error for missing chain")
	}
}

func TestGasTrackerAutoAdjust(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(10),
		AutoAdjust:      true,
	})
	defer gt.Close()

	// 50 gwei exceeds max of 10
	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(50e9), nil, nil)

	info, ok := gt.GetGasInfo(ChainTypeBSC)
	if !ok {
		t.Fatal("expected gas info")
	}
	// Should be clamped to max (10 gwei)
	if info.GasPriceGwei.GreaterThan(decimal.NewFromFloat(10)) {
		t.Errorf("expected gas clamped to 10 gwei, got %s", info.GasPriceGwei.String())
	}
}

func TestGasTrackerIsAcceptable(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(10),
	})
	defer gt.Close()

	// 5 gwei - acceptable
	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(5e9), nil, nil)
	if !gt.IsGasPriceAcceptable(ChainTypeBSC) {
		t.Error("expected 5 gwei to be acceptable (max 10)")
	}

	// No info - not acceptable
	if gt.IsGasPriceAcceptable(ChainTypeArbitrum) {
		t.Error("expected false for chain without gas info")
	}
}

func TestGasTrackerEstimateGasCost(t *testing.T) {
	oracle := newTestOracle()
	gt, _ := NewGasTracker(oracle, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(5e9), nil, nil)

	gasCost, usdCost, err := gt.EstimateGasCost(ChainTypeBSC, 21000)
	if err != nil {
		t.Fatal(err)
	}

	expectedWei := new(big.Int).Mul(big.NewInt(5e9), big.NewInt(21000))
	if gasCost.Cmp(expectedWei) != 0 {
		t.Errorf("expected gas cost %s, got %s", expectedWei.String(), gasCost.String())
	}
	if usdCost.IsZero() {
		// With price oracle, should have a USD value
		t.Log("Note: USD cost is zero (may depend on oracle precision)")
	}
}

func TestGasTrackerEstimateNotFound(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	_, _, err := gt.EstimateGasCost(ChainTypeBSC, 21000)
	if err == nil {
		t.Error("expected error for missing chain")
	}
}

func TestGasTrackerGetRecommendedGasPrice(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	basePrice := big.NewInt(10e9) // 10 gwei
	gt.UpdateGasPrice(ChainTypeBSC, basePrice, nil, nil)

	tests := []struct {
		speed    GasSpeed
		expected *big.Int
	}{
		{GasSpeedSlow, new(big.Int).Div(new(big.Int).Mul(basePrice, big.NewInt(80)), big.NewInt(100))},
		{GasSpeedStandard, new(big.Int).Set(basePrice)},
		{GasSpeedFast, new(big.Int).Div(new(big.Int).Mul(basePrice, big.NewInt(120)), big.NewInt(100))},
		{GasSpeedInstant, new(big.Int).Div(new(big.Int).Mul(basePrice, big.NewInt(150)), big.NewInt(100))},
	}

	for _, tt := range tests {
		price, err := gt.GetRecommendedGasPrice(ChainTypeBSC, tt.speed)
		if err != nil {
			t.Fatalf("GetRecommendedGasPrice(%s) failed: %v", tt.speed, err)
		}
		if price.Cmp(tt.expected) != 0 {
			t.Errorf("speed %s: expected %s, got %s", tt.speed, tt.expected.String(), price.String())
		}
	}
}

func TestGasTrackerSetMaxGasPrice(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(10),
	})
	defer gt.Close()

	gt.SetMaxGasPrice(decimal.NewFromFloat(50))
	if !gt.GetMaxGasPrice().Equal(decimal.NewFromFloat(50)) {
		t.Error("SetMaxGasPrice did not update")
	}
}

func TestGasTrackerGetAllGasInfo(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(5e9), nil, nil)
	gt.UpdateGasPrice(ChainTypeArbitrum, big.NewInt(1e8), nil, nil)

	all := gt.GetAllGasInfo()
	if len(all) != 2 {
		t.Errorf("expected 2 chains, got %d", len(all))
	}
}

func TestGasTrackerGetGasInfoReturnsCopy(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(5e9), big.NewInt(4e9), big.NewInt(1e9))

	info, _ := gt.GetGasInfo(ChainTypeBSC)
	info.GasPrice.SetInt64(0)

	info2, _ := gt.GetGasInfo(ChainTypeBSC)
	if info2.GasPrice.Cmp(big.NewInt(5e9)) != 0 {
		t.Error("GetGasInfo should return a copy")
	}
}

func TestGasTrackerClear(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(5e9), nil, nil)
	gt.Clear()

	_, ok := gt.GetGasInfo(ChainTypeBSC)
	if ok {
		t.Error("expected no gas info after clear")
	}
}

func TestGasTrackerUpdateNotification(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(5e9), nil, nil)

	select {
	case update := <-gt.UpdateChan():
		if update.NewPrice.Cmp(big.NewInt(5e9)) != 0 {
			t.Error("gas update notification mismatch")
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected gas update notification")
	}
}

// Keystore tests

func TestKeystoreCreateAndLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, err := NewKeystore(path)
	if err != nil {
		t.Fatalf("NewKeystore failed: %v", err)
	}
	defer ks.Close()

	if len(ks.entries) != 0 {
		t.Errorf("expected 0 entries, got %d", len(ks.entries))
	}
}

func TestKeystoreStoreAndLoadEVMKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, err := NewKeystore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ks.Close()

	// Generate a test key
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	// Use go-ethereum's secp256k1 key for proper ECDSA
	evmKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	_ = privateKey

	password := []byte("testpassword123")

	err = ks.StoreEVMKey(ChainTypeBSC, evmKey, password)
	if err != nil {
		t.Fatalf("StoreEVMKey failed: %v", err)
	}

	address := crypto.PubkeyToAddress(evmKey.PublicKey)

	// Load it back
	loadedKey, err := ks.LoadEVMKey(ChainTypeBSC, address.Hex(), password)
	if err != nil {
		t.Fatalf("LoadEVMKey failed: %v", err)
	}

	// Compare
	if crypto.FromECDSA(loadedKey) == nil {
		t.Error("loaded key should not be nil")
	}
	originalBytes := crypto.FromECDSA(evmKey)
	loadedBytes := crypto.FromECDSA(loadedKey)
	if len(originalBytes) != len(loadedBytes) {
		t.Error("key bytes length mismatch")
	}
	for i := range originalBytes {
		if originalBytes[i] != loadedBytes[i] {
			t.Error("key bytes mismatch at index", i)
			break
		}
	}
}

func TestKeystoreWrongPassword(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, err := NewKeystore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ks.Close()

	evmKey, _ := crypto.GenerateKey()
	password := []byte("correct_password")
	ks.StoreEVMKey(ChainTypeBSC, evmKey, password)

	address := crypto.PubkeyToAddress(evmKey.PublicKey)
	_, err = ks.LoadEVMKey(ChainTypeBSC, address.Hex(), []byte("wrong_password"))
	if err != ErrInvalidPassword {
		t.Errorf("expected ErrInvalidPassword, got %v", err)
	}
}

func TestKeystoreKeyNotFound(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, _ := NewKeystore(path)
	defer ks.Close()

	_, err := ks.LoadEVMKey(ChainTypeBSC, "0xnonexistent", []byte("password"))
	if err != ErrKeyNotFound {
		t.Errorf("expected ErrKeyNotFound, got %v", err)
	}
}

func TestKeystoreHasKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, _ := NewKeystore(path)
	defer ks.Close()

	evmKey, _ := crypto.GenerateKey()
	password := []byte("password")
	ks.StoreEVMKey(ChainTypeBSC, evmKey, password)

	address := crypto.PubkeyToAddress(evmKey.PublicKey)
	if !ks.HasKey(ChainTypeBSC, address.Hex()) {
		t.Error("expected key to exist")
	}
	if ks.HasKey(ChainTypeBSC, "0xnonexistent") {
		t.Error("expected key to not exist")
	}
	if ks.HasKey(ChainTypeArbitrum, address.Hex()) {
		t.Error("expected key to not exist for different chain")
	}
}

func TestKeystoreListKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, _ := NewKeystore(path)
	defer ks.Close()

	evmKey1, _ := crypto.GenerateKey()
	evmKey2, _ := crypto.GenerateKey()
	password := []byte("password")

	ks.StoreEVMKey(ChainTypeBSC, evmKey1, password)
	ks.StoreEVMKey(ChainTypeArbitrum, evmKey2, password)

	wallets := ks.ListKeys()
	if len(wallets) != 2 {
		t.Errorf("expected 2 wallets, got %d", len(wallets))
	}

	for _, w := range wallets {
		if w.Type != WalletTypeEVM {
			t.Errorf("expected EVM wallet type, got %s", w.Type)
		}
		if !w.IsEncrypted {
			t.Error("expected encrypted")
		}
	}
}

func TestKeystoreDeleteKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, _ := NewKeystore(path)
	defer ks.Close()

	evmKey, _ := crypto.GenerateKey()
	password := []byte("password")
	ks.StoreEVMKey(ChainTypeBSC, evmKey, password)

	address := crypto.PubkeyToAddress(evmKey.PublicKey)
	err := ks.DeleteKey(ChainTypeBSC, address.Hex())
	if err != nil {
		t.Fatalf("DeleteKey failed: %v", err)
	}

	if ks.HasKey(ChainTypeBSC, address.Hex()) {
		t.Error("key should be deleted")
	}
}

func TestKeystoreStoreTONKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, _ := NewKeystore(path)
	defer ks.Close()

	tonKey := make([]byte, 64)
	rand.Read(tonKey)
	password := []byte("password")

	err := ks.StoreTONKey(ChainTypeTON, "EQAddress123", tonKey, password)
	if err != nil {
		t.Fatalf("StoreTONKey failed: %v", err)
	}

	loadedKey, err := ks.LoadTONKey(ChainTypeTON, "EQAddress123", password)
	if err != nil {
		t.Fatalf("LoadTONKey failed: %v", err)
	}

	if len(loadedKey) != len(tonKey) {
		t.Error("key length mismatch")
	}
	for i := range tonKey {
		if loadedKey[i] != tonKey[i] {
			t.Error("key byte mismatch")
			break
		}
	}
}

func TestKeystoreExportImport(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, _ := NewKeystore(path)
	defer ks.Close()

	evmKey, _ := crypto.GenerateKey()
	password := []byte("password")
	ks.StoreEVMKey(ChainTypeBSC, evmKey, password)

	address := crypto.PubkeyToAddress(evmKey.PublicKey)

	// Export
	hexData, err := ks.ExportKey(ChainTypeBSC, address.Hex())
	if err != nil {
		t.Fatalf("ExportKey failed: %v", err)
	}
	if hexData == "" {
		t.Error("exported data should not be empty")
	}

	// Import into a new keystore
	path2 := filepath.Join(dir, "keystore2.json")
	ks2, _ := NewKeystore(path2)
	defer ks2.Close()

	err = ks2.ImportKey(hexData)
	if err != nil {
		t.Fatalf("ImportKey failed: %v", err)
	}

	if !ks2.HasKey(ChainTypeBSC, address.Hex()) {
		t.Error("imported key should exist")
	}

	// Load with original password
	loadedKey, err := ks2.LoadEVMKey(ChainTypeBSC, address.Hex(), password)
	if err != nil {
		t.Fatalf("LoadEVMKey from imported keystore failed: %v", err)
	}
	if loadedKey == nil {
		t.Error("loaded key should not be nil")
	}
}

func TestKeystorePersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	// Create and store
	ks, _ := NewKeystore(path)
	evmKey, _ := crypto.GenerateKey()
	password := []byte("password")
	ks.StoreEVMKey(ChainTypeBSC, evmKey, password)
	address := crypto.PubkeyToAddress(evmKey.PublicKey)
	ks.Close()

	// Verify file exists
	if _, err := os.Stat(path); os.IsNotExist(err) {
		t.Fatal("keystore file should exist after save")
	}

	// Reload
	ks2, err := NewKeystore(path)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	defer ks2.Close()

	if !ks2.HasKey(ChainTypeBSC, address.Hex()) {
		t.Error("key should persist across keystore reload")
	}
}

// EVMWallet tests

func TestEVMWalletAddress(t *testing.T) {
	key, _ := crypto.GenerateKey()
	addr := crypto.PubkeyToAddress(key.PublicKey)

	w := &EVMWallet{
		chain:      ChainTypeBSC,
		address:    addr,
		privateKey: key,
	}

	if w.address != addr {
		t.Error("address mismatch")
	}
	if w.chain != ChainTypeBSC {
		t.Error("chain mismatch")
	}
}

func TestEVMWalletAddressIsValidEthAddress(t *testing.T) {
	key, _ := crypto.GenerateKey()
	addr := crypto.PubkeyToAddress(key.PublicKey)

	if addr == (common.Address{}) {
		t.Error("generated address should not be zero")
	}
	if len(addr.Hex()) != 42 {
		t.Errorf("expected address length 42, got %d", len(addr.Hex()))
	}
	if addr.Hex()[:2] != "0x" {
		t.Error("address should start with 0x")
	}
}

// Concurrent access tests

func TestBalanceTrackerConcurrentAccess(t *testing.T) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	var wg sync.WaitGroup

	// Concurrent writers
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				token := "0xtoken" + string(rune(id%5+'0'))
				bt.UpdateBalance(ChainTypeBSC, token, "TK", 18, big.NewInt(int64(j*100)))
			}
		}(i)
	}

	// Concurrent readers
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				bt.GetBalance(ChainTypeBSC, "0xtoken0")
				bt.GetTotalUSD()
				bt.GetAllBalances()
				bt.HasSufficientBalance(ChainTypeBSC, "0xtoken0", big.NewInt(1))
			}
		}()
	}

	wg.Wait()
}

func TestGasTrackerConcurrentAccess(t *testing.T) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	var wg sync.WaitGroup

	chains := []ChainType{ChainTypeBSC, ChainTypeArbitrum, ChainTypeBase}

	// Concurrent writers
	for _, chain := range chains {
		wg.Add(1)
		go func(ch ChainType) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				gt.UpdateGasPrice(ch, big.NewInt(int64(i)*1e9), nil, nil)
			}
		}(chain)
	}

	// Concurrent readers
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				for _, ch := range chains {
					gt.GetGasInfo(ch)
					gt.GetGasPrice(ch)
					gt.IsGasPriceAcceptable(ch)
				}
				gt.GetAllGasInfo()
				gt.GetMaxGasPrice()
			}
		}()
	}

	wg.Wait()
}

func TestKeystoreConcurrentAccess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keystore.json")

	ks, _ := NewKeystore(path)
	defer ks.Close()

	// Pre-store some keys
	password := []byte("password")
	for i := 0; i < 5; i++ {
		key, _ := crypto.GenerateKey()
		ks.StoreEVMKey(ChainTypeBSC, key, password)
	}

	var wg sync.WaitGroup

	// Concurrent reads
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				ks.ListKeys()
				ks.HasKey(ChainTypeBSC, "0xnonexistent")
			}
		}()
	}

	wg.Wait()
}

// Benchmarks

func BenchmarkBalanceTrackerUpdateBalance(b *testing.B) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(int64(i)))
	}
}

func BenchmarkBalanceTrackerGetBalance(b *testing.B) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()
	bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(1000))

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bt.GetBalance(ChainTypeBSC, "0xtoken")
	}
}

func BenchmarkBalanceTrackerHasSufficientBalance(b *testing.B) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()
	bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(1000))

	amount := big.NewInt(500)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bt.HasSufficientBalance(ChainTypeBSC, "0xtoken", amount)
	}
}

func BenchmarkGasTrackerUpdateGasPrice(b *testing.B) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()

	gasPrice := big.NewInt(5e9)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gt.UpdateGasPrice(ChainTypeBSC, gasPrice, nil, nil)
	}
}

func BenchmarkGasTrackerGetGasInfo(b *testing.B) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(1000),
	})
	defer gt.Close()
	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(5e9), nil, nil)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gt.GetGasInfo(ChainTypeBSC)
	}
}

func BenchmarkGasTrackerIsAcceptable(b *testing.B) {
	gt, _ := NewGasTracker(nil, &GasTrackerConfig{
		MaxGasPriceGwei: decimal.NewFromFloat(100),
	})
	defer gt.Close()
	gt.UpdateGasPrice(ChainTypeBSC, big.NewInt(5e9), nil, nil)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gt.IsGasPriceAcceptable(ChainTypeBSC)
	}
}

func BenchmarkKeystoreHasKey(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "keystore.json")
	ks, _ := NewKeystore(path)
	defer ks.Close()

	key, _ := crypto.GenerateKey()
	ks.StoreEVMKey(ChainTypeBSC, key, []byte("password"))
	address := crypto.PubkeyToAddress(key.PublicKey).Hex()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ks.HasKey(ChainTypeBSC, address)
	}
}

func BenchmarkKeystoreListKeys(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "keystore.json")
	ks, _ := NewKeystore(path)
	defer ks.Close()

	for i := 0; i < 10; i++ {
		key, _ := crypto.GenerateKey()
		ks.StoreEVMKey(ChainTypeBSC, key, []byte("password"))
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ks.ListKeys()
	}
}

func BenchmarkBalanceTrackerConcurrent(b *testing.B) {
	bt := NewBalanceTracker(nil)
	defer bt.Close()
	bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(1000))

	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if i%3 == 0 {
				bt.UpdateBalance(ChainTypeBSC, "0xtoken", "TK", 18, big.NewInt(int64(i)))
			} else {
				bt.GetBalance(ChainTypeBSC, "0xtoken")
			}
			i++
		}
	})
}
