package executor

import (
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// Flash loan provider ordering and fees

func TestBSCFlashProviders_OrderedByPriority(t *testing.T) {
	for i := 1; i < len(bscFlashProviders); i++ {
		if bscFlashProviders[i].Priority < bscFlashProviders[i-1].Priority {
			t.Errorf("Providers out of order: %s (priority %d) before %s (priority %d)",
				bscFlashProviders[i-1].Name, bscFlashProviders[i-1].Priority,
				bscFlashProviders[i].Name, bscFlashProviders[i].Priority)
		}
	}
}

func TestBSCFlashProviders_PCSv3IsCheapest(t *testing.T) {
	if bscFlashProviders[0].Source != BSCFlashPCSV3 {
		t.Errorf("First provider should be PCS V3, got %s", bscFlashProviders[0].Name)
	}
	if bscFlashProviders[0].FeeBps != 0 {
		t.Errorf("PCS V3 should have 0 fee, got %d bps", bscFlashProviders[0].FeeBps)
	}
}

func TestBSCFlashProviders_AAVEFeeBps(t *testing.T) {
	for _, p := range bscFlashProviders {
		if p.Source == BSCFlashAAVE {
			if p.FeeBps != 5 {
				t.Errorf("AAVE V3 fee should be 5 bps (0.05%%), got %d", p.FeeBps)
			}
			return
		}
	}
	t.Error("AAVE V3 provider not found in bscFlashProviders")
}

// Manager initialization and concurrent access

func TestBSCFlashLoanManager_Init(t *testing.T) {
	mgr := NewBSCFlashLoanManager()
	if mgr == nil {
		t.Fatal("NewBSCFlashLoanManager returned nil")
	}
	if mgr.liquidity == nil {
		t.Error("liquidity map is nil")
	}
	if mgr.poolAddrs == nil {
		t.Error("poolAddrs map is nil")
	}
}

func TestBSCFlashLoanManager_UpdateAndGetLiquidity(t *testing.T) {
	mgr := NewBSCFlashLoanManager()
	token := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")
	amount := big.NewInt(1_000_000)

	mgr.UpdateLiquidity(BSCFlashPCSV3, token, amount)

	got := mgr.GetLiquidity(BSCFlashPCSV3, token)
	if got.Cmp(amount) != 0 {
		t.Errorf("GetLiquidity = %s, want %s", got.String(), amount.String())
	}

	// Different source should return 0
	got2 := mgr.GetLiquidity(BSCFlashDODO, token)
	if got2.Sign() != 0 {
		t.Errorf("GetLiquidity for unset source should be 0, got %s", got2.String())
	}
}

func TestBSCFlashLoanManager_ConcurrentAccess(t *testing.T) {
	mgr := NewBSCFlashLoanManager()
	token := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")

	var wg sync.WaitGroup
	// Concurrent writes
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			mgr.UpdateLiquidity(BSCFlashPCSV3, token, big.NewInt(int64(n)))
		}(i)
	}

	// Concurrent reads
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = mgr.GetLiquidity(BSCFlashPCSV3, token)
			_ = mgr.SelectBestFlash(token, big.NewInt(1))
		}()
	}

	wg.Wait()
	// If no panic/race detected — pass
}

func TestBSCFlashLoanManager_UpdateLiquidityWithPool_KeepsHighest(t *testing.T) {
	mgr := NewBSCFlashLoanManager()
	token := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")
	pool1 := common.HexToAddress("0x0000000000000000000000000000000000000001")
	pool2 := common.HexToAddress("0x0000000000000000000000000000000000000002")

	// First: 100 from pool1
	mgr.UpdateLiquidityWithPool(BSCFlashPCSV3, token, big.NewInt(100), pool1)

	// Second: 50 from pool2 (lower — should NOT replace)
	mgr.UpdateLiquidityWithPool(BSCFlashPCSV3, token, big.NewInt(50), pool2)

	got := mgr.GetLiquidity(BSCFlashPCSV3, token)
	if got.Cmp(big.NewInt(100)) != 0 {
		t.Errorf("Should keep highest liquidity (100), got %s", got.String())
	}

	// Third: 200 from pool2 (higher — should replace)
	mgr.UpdateLiquidityWithPool(BSCFlashPCSV3, token, big.NewInt(200), pool2)

	got = mgr.GetLiquidity(BSCFlashPCSV3, token)
	if got.Cmp(big.NewInt(200)) != 0 {
		t.Errorf("Should update to highest liquidity (200), got %s", got.String())
	}
}

// Selection algorithm

func TestSelectBestFlash_ReturnsCopy(t *testing.T) {
	mgr := NewBSCFlashLoanManager()
	token := common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c")
	mgr.UpdateLiquidity(BSCFlashPCSV3, token, big.NewInt(1000))

	sel := mgr.SelectBestFlash(token, big.NewInt(100))
	if sel.Available == nil {
		t.Skip("No available field for this selection")
	}

	// Modify returned Available — should not affect manager state
	sel.Available.SetInt64(0)
	got := mgr.GetLiquidity(BSCFlashPCSV3, token)
	if got.Cmp(big.NewInt(1000)) != 0 {
		t.Error("SelectBestFlash leaked internal reference — modifying Available changed manager state")
	}
}
