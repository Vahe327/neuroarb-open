package ton

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/tvm/cell"

	"neuroarb/pkg/logger"
)

var (
	ErrJettonNotFound    = errors.New("jetton not found")
	ErrInvalidJettonData = errors.New("invalid jetton data")
)

// JettonClient handles jetton-related operations
type JettonClient struct {
	api        ton.APIClientWrapped
	httpClient *http.Client
}

// NewJettonClient creates a new jetton client
func NewJettonClient(api ton.APIClientWrapped) *JettonClient {
	return &JettonClient{
		api: api,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// GetJettonMasterData gets jetton master contract data
func (c *JettonClient) GetJettonMasterData(ctx context.Context, masterAddr *address.Address) (*JettonMaster, error) {
	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Call get_jetton_data method
	result, err := c.api.RunGetMethod(ctx, master, masterAddr, "get_jetton_data")
	if err != nil {
		return nil, fmt.Errorf("failed to get jetton data: %w", err)
	}

	totalSupply := result.MustInt(0)
	mintable := result.MustInt(1).Cmp(big.NewInt(0)) != 0

	adminCell := result.MustCell(2)
	var adminAddr *address.Address
	if adminCell != nil {
		slice := adminCell.BeginParse()
		adminAddr = slice.MustLoadAddr()
	}

	contentCell := result.MustCell(3)
	content, err := parseJettonContent(contentCell)
	if err != nil {
		logger.Warn("Failed to parse jetton content",
			logger.String("address", masterAddr.String()),
			logger.Err(err),
		)
		content = &JettonContent{
			Decimals: 9, // Default to 9 decimals
		}
	}

	return &JettonMaster{
		Address:      masterAddr,
		TotalSupply:  totalSupply,
		Mintable:     mintable,
		AdminAddress: adminAddr,
		Content:      content,
	}, nil
}

// GetJettonWalletAddress gets the jetton wallet address for an owner
func (c *JettonClient) GetJettonWalletAddress(ctx context.Context, masterAddr, ownerAddr *address.Address) (*address.Address, error) {
	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Build owner address cell
	ownerCell := cell.BeginCell().
		MustStoreAddr(ownerAddr).
		EndCell()

	// Call get_wallet_address
	result, err := c.api.RunGetMethod(ctx, master, masterAddr, "get_wallet_address", ownerCell.BeginParse())
	if err != nil {
		return nil, fmt.Errorf("failed to get wallet address: %w", err)
	}

	walletAddr := result.MustSlice(0).MustLoadAddr()
	return walletAddr, nil
}

// GetJettonWalletData gets jetton wallet data
func (c *JettonClient) GetJettonWalletData(ctx context.Context, walletAddr *address.Address) (*JettonWallet, error) {
	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return nil, err
	}

	account, err := c.api.GetAccount(ctx, master, walletAddr)
	if err != nil {
		return nil, err
	}

	if !account.IsActive {
		return nil, ErrJettonNotFound
	}

	// Call get_wallet_data
	result, err := c.api.RunGetMethod(ctx, master, walletAddr, "get_wallet_data")
	if err != nil {
		return nil, fmt.Errorf("failed to get wallet data: %w", err)
	}

	balance := result.MustInt(0)
	ownerAddr := result.MustSlice(1).MustLoadAddr()
	jettonMaster := result.MustSlice(2).MustLoadAddr()

	return &JettonWallet{
		Address:      walletAddr,
		Balance:      balance,
		OwnerAddress: ownerAddr,
		JettonMaster: jettonMaster,
	}, nil
}

// GetJettonBalance gets jetton balance for an owner
func (c *JettonClient) GetJettonBalance(ctx context.Context, masterAddr, ownerAddr *address.Address) (*big.Int, error) {
	walletAddr, err := c.GetJettonWalletAddress(ctx, masterAddr, ownerAddr)
	if err != nil {
		return nil, err
	}

	walletData, err := c.GetJettonWalletData(ctx, walletAddr)
	if err != nil {
		if errors.Is(err, ErrJettonNotFound) {
			return big.NewInt(0), nil
		}
		return nil, err
	}

	return walletData.Balance, nil
}

// parseJettonContent parses jetton content from cell
func parseJettonContent(contentCell *cell.Cell) (*JettonContent, error) {
	if contentCell == nil {
		return nil, ErrInvalidJettonData
	}

	slice := contentCell.BeginParse()

	// Check content type (0 = on-chain, 1 = off-chain)
	contentType, err := slice.LoadUInt(8)
	if err != nil {
		return nil, err
	}

	content := &JettonContent{
		Decimals: 9, // Default
	}

	if contentType == 0 {
		// On-chain content (dictionary)
		return parseOnChainContent(slice)
	} else if contentType == 1 {
		// Off-chain content (URI)
		uri, err := slice.LoadStringSnake()
		if err != nil {
			return nil, err
		}
		return fetchOffChainContent(uri)
	}

	return content, nil
}

// parseOnChainContent parses on-chain jetton content
func parseOnChainContent(slice *cell.Slice) (*JettonContent, error) {
	content := &JettonContent{
		Decimals: 9,
	}

	// Try to load dictionary
	dict, err := slice.LoadDict(256)
	if err != nil {
		return content, nil // Return default if dict fails
	}

	// Parse known keys
	keys := map[string]*string{
		"name":        &content.Name,
		"symbol":      &content.Symbol,
		"description": &content.Description,
		"image":       &content.Image,
	}

	for keyName, ptr := range keys {
		keyHash := hashKey(keyName)
		val := dict.Get(cell.BeginCell().MustStoreSlice(keyHash, 256).EndCell())
		if val != nil {
			valSlice := val.BeginParse()
			// Skip type prefix (1 byte)
			if _, err := valSlice.LoadUInt(8); err != nil {
				continue // Invalid format, skip this key
			}
			str, err := valSlice.LoadStringSnake()
			if err == nil {
				*ptr = str
			}
		}
	}

	// Try to get decimals
	decimalsKey := hashKey("decimals")
	decimalsVal := dict.Get(cell.BeginCell().MustStoreSlice(decimalsKey, 256).EndCell())
	if decimalsVal != nil {
		valSlice := decimalsVal.BeginParse()
		// Skip type prefix (1 byte)
		if _, err := valSlice.LoadUInt(8); err != nil {
			return content, nil // Invalid format, return what we have
		}
		decStr, err := valSlice.LoadStringSnake()
		if err == nil {
			var dec int
			fmt.Sscanf(decStr, "%d", &dec)
			if dec > 0 && dec <= 18 {
				content.Decimals = dec
			}
		}
	}

	return content, nil
}

// hashKey creates SHA256 hash for dictionary key per TEP-64 standard.
// TON on-chain metadata dictionaries use SHA256(key) as the 256-bit dictionary key.
func hashKey(key string) []byte {
	h := sha256.Sum256([]byte(key))
	return h[:]
}

// fetchOffChainContent fetches jetton content from URI
func fetchOffChainContent(uri string) (*JettonContent, error) {
	content := &JettonContent{
		Decimals: 9,
	}

	// Handle IPFS URIs
	if strings.HasPrefix(uri, "ipfs://") {
		uri = "https://ipfs.io/ipfs/" + strings.TrimPrefix(uri, "ipfs://")
	}

	// Handle base64 data URIs
	if strings.HasPrefix(uri, "data:application/json;base64,") {
		data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(uri, "data:application/json;base64,"))
		if err != nil {
			return content, nil
		}
		return parseJSONContent(data)
	}

	// Fetch from HTTP
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(uri)
	if err != nil {
		return content, nil
	}
	defer resp.Body.Close()

	var jsonContent struct {
		Name        string `json:"name"`
		Symbol      string `json:"symbol"`
		Description string `json:"description"`
		Image       string `json:"image"`
		Decimals    int    `json:"decimals"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&jsonContent); err != nil {
		return content, nil
	}

	content.Name = jsonContent.Name
	content.Symbol = jsonContent.Symbol
	content.Description = jsonContent.Description
	content.Image = jsonContent.Image
	if jsonContent.Decimals > 0 {
		content.Decimals = jsonContent.Decimals
	}

	return content, nil
}

// parseJSONContent parses JSON content data
func parseJSONContent(data []byte) (*JettonContent, error) {
	content := &JettonContent{
		Decimals: 9,
	}

	var jsonContent struct {
		Name        string `json:"name"`
		Symbol      string `json:"symbol"`
		Description string `json:"description"`
		Image       string `json:"image"`
		Decimals    int    `json:"decimals"`
	}

	if err := json.Unmarshal(data, &jsonContent); err != nil {
		return content, nil
	}

	content.Name = jsonContent.Name
	content.Symbol = jsonContent.Symbol
	content.Description = jsonContent.Description
	content.Image = jsonContent.Image
	if jsonContent.Decimals > 0 {
		content.Decimals = jsonContent.Decimals
	}

	return content, nil
}

// BuildJettonTransferMessage builds a jetton transfer message
func BuildJettonTransferMessage(
	queryID uint64,
	amount *big.Int,
	destination *address.Address,
	responseDestination *address.Address,
	forwardAmount *big.Int,
	forwardPayload *cell.Cell,
) *cell.Cell {
	builder := cell.BeginCell().
		MustStoreUInt(OpTransfer, 32).
		MustStoreUInt(queryID, 64).
		MustStoreBigCoins(amount).
		MustStoreAddr(destination).
		MustStoreAddr(responseDestination).
		MustStoreBoolBit(false). // no custom payload
		MustStoreBigCoins(forwardAmount)

	if forwardPayload != nil {
		builder.MustStoreBoolBit(true).MustStoreRef(forwardPayload)
	} else {
		builder.MustStoreBoolBit(false)
	}

	return builder.EndCell()
}

// BuildJettonBurnMessage builds a jetton burn message
func BuildJettonBurnMessage(
	queryID uint64,
	amount *big.Int,
	responseDestination *address.Address,
) *cell.Cell {
	return cell.BeginCell().
		MustStoreUInt(OpBurn, 32).
		MustStoreUInt(queryID, 64).
		MustStoreBigCoins(amount).
		MustStoreAddr(responseDestination).
		EndCell()
}

// ValidateJettonAddress validates if an address is a valid jetton master
func (c *JettonClient) ValidateJettonAddress(ctx context.Context, addr *address.Address) (bool, error) {
	master, err := c.api.GetMasterchainInfo(ctx)
	if err != nil {
		return false, err
	}

	account, err := c.api.GetAccount(ctx, master, addr)
	if err != nil {
		return false, err
	}

	if !account.IsActive {
		return false, nil
	}

	// Try to call get_jetton_data - if it works, it's a jetton
	_, err = c.api.RunGetMethod(ctx, master, addr, "get_jetton_data")
	if err != nil {
		return false, nil
	}

	return true, nil
}

// CommonJettons contains addresses of common jettons on TON
// These are initialized lazily to avoid panic on startup
var commonJettonsOnce sync.Once
var commonJettons map[string]*address.Address

// initCommonJettons initializes the common jettons map
func initCommonJettons() {
	commonJettons = make(map[string]*address.Address)

	addrs := map[string]string{
		"USDT":  "EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs",
		"USDC":  "EQC6yHkHkYZ1u6kPRo8U3mT8P7vfaYUQEYVicEXGn8TCiDHa",
		"STON":  "EQA2kCVNwVsil2EM2mB0SkXytxCqWjThB9pBfaehiQTWqvpN",
		"jUSDT": "EQBynBO23ywHy_CgarY9NK9FTz0yDsG82PtcbSTQgGoXwiuA",
		"jUSDC": "EQB-MPwrd1G6WKNkLz_VnV6WqBDd142KMQv-g1O-8QUA3728",
	}

	for symbol, addrStr := range addrs {
		if addr, err := address.ParseAddr(addrStr); err == nil {
			commonJettons[symbol] = addr
		}
	}
}

// GetCommonJettons returns the map of common jettons
func GetCommonJettons() map[string]*address.Address {
	commonJettonsOnce.Do(initCommonJettons)
	return commonJettons
}

// GetCommonJettonAddress returns the address of a common jetton by symbol
func GetCommonJettonAddress(symbol string) (*address.Address, bool) {
	jettons := GetCommonJettons()
	addr, ok := jettons[strings.ToUpper(symbol)]
	return addr, ok
}
