package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

const (
	balancerVault = "0xBA12222222228d8Ba445958a75a0704d566BF2C8"
)

var rawRouters = []string{
	"0xE592427A0AEce92De3Edee1F18E0157C05861564", // uniswap_v3
	"0x4752ba5dbc23f44d87826276bf6fd6b1c372ad24", // uniswap_v2
	"0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506", // sushiswap
	"0xc873fEcbd354f5A56E00E710B90EF4201db2448d", // camelot v2
	"0xb4315e873dBcf96Ffd0acd8EA43f689D8c20fB30", // traderjoe v2
	"0x16e71B13fE6079B4312063F7E81F76d165ee32C0", // zyberswap
	"0xAAA87963EFeB6f7E0a2711F397663105Acb1805e", // ramses v2
	"0xE708aA9E887980750C040a6A2Cb901c37Aa34f3b", // chronos
	"0x32226588378236Fd0c7c4053999F88aC0e5cAC77", // pancakeswap_v3
	"0x8A21F6768C1f8075791D08546Dadf6daA0bE820c", // sushiswap_v3
	"0xF9c2b5746c946EF883ab2660BbbB1f10A5bdeAb4", // kyberswap_elastic
	"0x1F721E2E82F6676FCE4eA07A5958cF098D339e18", // camelot_v3
	"0x4ee15342d6Deb297c3A2aA7CFFd451f788675F53", // camelot_v4
	"0x18556DA13313f3532c54711497A8FedAC273220E", // traderjoe_lb
	"0xEAedc32a51c510d35ebC11088fD5fF2b47aACF2E", // balancer_v3 router
	"0x52Aa899454998Be5b000Ad077a46Bbe360F4e497", // fluid
}

var rawV2Factories = []string{
	"0xf1D7CC64Fb4452F05c498126312eBE29f30Fbcf9", // uniswap_v2
	"0xc35DADB65012eC5796536bD9864eD8773aBc74C4", // sushiswap
	"0x6EcCab422D763aC031210895C81787E87B43A652", // camelot
	"0x8e42f2F4101563bF679975178e880FD87d3eFd4e", // traderjoe
	"0xAC2ee06A14c52570Ef3B9812Ed240BCe359772e7", // zyberswap
	"0xAAA20D08e59F6561f242b08513D36266C5A29415", // ramses_v2
	"0xCe9240869391928253Ed9cc9Bcb8cb98CB5B0722", // chronos
}

var (
	routers     = flattenAddresses(rawRouters)
	v2Factories = flattenAddresses(rawV2Factories)
)

const contractAdminABI = `[
  {"inputs":[],"name":"owner","outputs":[{"type":"address"}],"stateMutability":"view","type":"function"},
  {"inputs":[{"name":"_brain","type":"address"}],"name":"setBrain","outputs":[],"stateMutability":"nonpayable","type":"function"},
  {"inputs":[{"name":"_balancerVault","type":"address"}],"name":"setBalancerVault","outputs":[],"stateMutability":"nonpayable","type":"function"},
  {"inputs":[{"name":"_scanner","type":"address"}],"name":"setHoneypotScanner","outputs":[],"stateMutability":"nonpayable","type":"function"},
  {"inputs":[{"name":"factory","type":"address"},{"name":"approved","type":"bool"}],"name":"setV2Factory","outputs":[],"stateMutability":"nonpayable","type":"function"},
  {"inputs":[{"name":"factory","type":"address"}],"name":"setV3Factory","outputs":[],"stateMutability":"nonpayable","type":"function"},
  {"inputs":[{"name":"quoter","type":"address"}],"name":"setQuoterV2","outputs":[],"stateMutability":"nonpayable","type":"function"},
  {"inputs":[{"name":"router","type":"address"},{"name":"value","type":"bool"}],"name":"approveRouter","outputs":[],"stateMutability":"nonpayable","type":"function"},
  {"inputs":[{"name":"token","type":"address"},{"name":"value","type":"bool"}],"name":"approveToken","outputs":[],"stateMutability":"nonpayable","type":"function"}
]`

func flattenAddresses(src []string) []common.Address {
	out := make([]common.Address, 0, len(src))
	for _, raw := range src {
		out = append(out, common.HexToAddress(raw))
	}
	return out
}

type tokensPayload struct {
	NativeToken struct {
		Address string `json:"address"`
	} `json:"nativeToken"`
	Tokens []struct {
		Address string `json:"address"`
	} `json:"tokens"`
}

func main() {
	rpc := os.Getenv("RPC_ARBITRUM")
	key := os.Getenv("DEPLOYER_PRIVATE_KEY")
	contractAddr := os.Getenv("FLASH_ARB_CONTRACT_ARBITRUM")
	botBrain := os.Getenv("BOT_BRAIN_ADDRESS")
	if rpc == "" || key == "" || contractAddr == "" || botBrain == "" {
		fmt.Fprintln(os.Stderr, "Missing RPC_ARBITRUM, DEPLOYER_PRIVATE_KEY , FLASH_ARB_CONTRACT_ARBITRUM or BOT_BRAIN_ADDRESS")
		os.Exit(1)
	}

	ctx := context.Background()
	client, err := ethclient.DialContext(ctx, rpc)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial rpc: %v\n", err)
		os.Exit(1)
	}

	chainID, err := client.ChainID(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "chain id: %v\n", err)
		os.Exit(1)
	}

	priv, err := crypto.HexToECDSA(strings.TrimPrefix(key, "0x"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse key: %v\n", err)
		os.Exit(1)
	}

	auth, err := bind.NewKeyedTransactorWithChainID(priv, chainID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "create transactor: %v\n", err)
		os.Exit(1)
	}

	contractABI, err := abi.JSON(strings.NewReader(contractAdminABI))
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse abi: %v\n", err)
		os.Exit(1)
	}
	contract := bind.NewBoundContract(common.HexToAddress(contractAddr), contractABI, client, client, client)

	var owner common.Address
	results := make([]interface{}, 1)
	results[0] = &owner
	if err := contract.Call(&bind.CallOpts{Context: ctx}, &results, "owner"); err != nil {
		fmt.Fprintf(os.Stderr, "owner call: %v\n", err)
		os.Exit(1)
	}
	if owner != crypto.PubkeyToAddress(priv.PublicKey) {
		fmt.Fprintf(os.Stderr, "owner mismatch: chain owner=%s wallet=%s\n", owner.Hex(), crypto.PubkeyToAddress(priv.PublicKey).Hex())
		os.Exit(1)
	}

	fmt.Println("Owner matches:", owner.Hex())

	call := func(method string, params ...interface{}) {
		opts := *auth
		opts.Nonce = nil
		opts.Value = nil
		opts.Context = ctx
		fmt.Printf("Sending %s...\n", method)
		var tx *types.Transaction
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			tx, err = contract.Transact(&opts, method, params...)
			if err == nil {
				break
			}
			if strings.Contains(err.Error(), "nonce too low") && attempt < 2 {
				fmt.Fprintf(os.Stderr, "  nonce conflict, retrying in 2s (attempt %d/3)...\n", attempt+1)
				time.Sleep(2 * time.Second)
				continue
			}
			fmt.Fprintf(os.Stderr, "transact %s: %v\n", method, err)
			os.Exit(1)
		}
		if _, err := bind.WaitMined(ctx, client, tx); err != nil {
			fmt.Fprintf(os.Stderr, "wait mined %s: %v\n", method, err)
			os.Exit(1)
		}
		fmt.Printf("  %s mined\n", method)
	}

	call("setBrain", common.HexToAddress(botBrain))
	call("setBalancerVault", common.HexToAddress(balancerVault))
	// Disable on-chain HoneypotScanner: it blocks ALL tokens because none are pre-scanned
	// (isChecked[token]=false → always returns "Never scanned" → blocks trade).
	// Go backend already checks honeypots via security.CheckToken() before dispatching.
	call("setHoneypotScanner", common.Address{})

	for _, factory := range v2Factories {
		call("setV2Factory", factory, true)
	}

	call("setV3Factory", common.HexToAddress("0x1F98431c8aD98523631AE4a59f267346ea31F984"))
	call("setQuoterV2", common.HexToAddress("0xb27308f9F90D607463bb33eA1BeBb41C27CE5AB6"))

	for _, router := range routers {
		call("approveRouter", router, true)
	}

	tokenFile := filepath.Join("configs", "tokens", "arbitrum.json")
	tokens, err := loadTokens(tokenFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load tokens: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Approving %d tokens\n", len(tokens))
	for _, token := range tokens {
		call("approveToken", token, true)
	}

	fmt.Println("SafeFlashArbitrage configured")
}

func loadTokens(path string) ([]common.Address, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var payload tokensPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	addrs := make(map[string]common.Address)
	if payload.NativeToken.Address != "" {
		addr := common.HexToAddress(payload.NativeToken.Address)
		addrs[addr.Hex()] = addr
	}
	for _, entry := range payload.Tokens {
		if entry.Address == "" {
			continue
		}
		addr := common.HexToAddress(entry.Address)
		addrs[addr.Hex()] = addr
	}
	result := make([]common.Address, 0, len(addrs))
	for _, addr := range addrs {
		result = append(result, addr)
	}
	return result, nil
}
