package provider

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/time/rate"

	"neuroarb/internal/limits"
)

// chainEndpointDef defines a chain with provider-specific network slugs for URL auto-construction.
type chainEndpointDef struct {
	ChainName string
	ChainID   int64
	EnvPrefix string // e.g. "BSC", "ARB" — for override env vars: QUICKNODE_{EnvPrefix}_HTTP

	// Network slugs for auto-URL construction from a single API key.
	// Empty string means the provider doesn't support this chain.
	QNSlug      string // QuickNode: https://{slug}.quiknode.pro/{token}/
	AlchemySlug string // Alchemy:   https://{slug}.g.alchemy.com/v2/{key}
	GBSlug      string // GetBlock:  https://{slug}.getblock.io/{key}/mainnet/
	CSSlug      string // Chainstack: https://{slug}.core.chainstack.com/{key}

	// Free public endpoints (no API key needed). Used as fallback when paid providers are unavailable.
	PublicHTTP string // e.g. "https://bsc-dataseed1.binance.org"
	PublicWS   string // e.g. "wss://bsc.publicnode.com"

	// Additional free public RPCs — each added as a separate ProviderPublic endpoint.
	ExtraPublicHTTPs []string
}

// allChainDefs is the registry of ALL supported EVM chains.
// URL auto-construction: provider API key + network slug → full URL.
// Override: set QUICKNODE_{EnvPrefix}_HTTP env var to use a custom URL.
var allChainDefs = []chainEndpointDef{
	// Major L1/L2 EVM chains
	// ethereum excluded: TLS cert issue with multichain endpoint (*.quiknode.pro wildcard)
	{ChainName: "bsc", ChainID: 56, EnvPrefix: "BSC", QNSlug: "bsc", GBSlug: "bsc", CSSlug: "bsc-mainnet",
		PublicHTTP: "", PublicWS: ""},
	{ChainName: "polygon", ChainID: 137, EnvPrefix: "POLYGON", QNSlug: "matic", GBSlug: "matic", CSSlug: "polygon-mainnet",
		PublicHTTP: "https://polygon-rpc.com", PublicWS: "wss://polygon-bor.publicnode.com"},
	// avalanche: 404 on QuickNode multichain
	{ChainName: "fantom", ChainID: 250, EnvPrefix: "FANTOM", QNSlug: "fantom", GBSlug: "ftm", CSSlug: "fantom-mainnet",
		PublicHTTP: "https://rpcapi.fantom.network", PublicWS: "wss://fantom.publicnode.com"},
	{ChainName: "celo", ChainID: 42220, EnvPrefix: "CELO", QNSlug: "celo-mainnet", GBSlug: "celo", CSSlug: "celo-mainnet",
		PublicHTTP: "https://forno.celo.org"},
	// gnosis: TLS cert issue with multichain endpoint
	// flare: 404 on QuickNode multichain
	{ChainName: "kaia", ChainID: 8217, EnvPrefix: "KAIA", QNSlug: "kaia-mainnet", GBSlug: "", CSSlug: ""},
	{ChainName: "sonic", ChainID: 146, EnvPrefix: "SONIC", QNSlug: "sonic-mainnet", GBSlug: "", CSSlug: ""},

	// Optimistic Rollups
	{ChainName: "arbitrum", ChainID: 42161, EnvPrefix: "ARB", QNSlug: "arbitrum-mainnet", AlchemySlug: "arb-mainnet", GBSlug: "arb", CSSlug: "arbitrum-mainnet",
		PublicHTTP: "https://arbitrum-one-rpc.publicnode.com", PublicWS: "wss://arbitrum-one-rpc.publicnode.com",
		ExtraPublicHTTPs: []string{
			"https://arb1.arbitrum.io/rpc",
			"https://arbitrum.drpc.org",
			"https://1rpc.io/arb",
			"https://arbitrum.lava.build",
			"https://rpc.arb1.arbitrum.gateway.fm",
			"https://arbitrum-one-public.nodies.app",
		}},
	// arbitrum_nova: TLS cert issue with multichain endpoint
	{ChainName: "optimism", ChainID: 10, EnvPrefix: "OPTIMISM", QNSlug: "optimism", GBSlug: "op", CSSlug: "optimism-mainnet",
		PublicHTTP: "https://mainnet.optimism.io", PublicWS: "wss://optimism.publicnode.com"},
	{ChainName: "base", ChainID: 8453, EnvPrefix: "BASE", QNSlug: "base-mainnet", GBSlug: "base", CSSlug: "base-mainnet",
		PublicHTTP: "https://mainnet.base.org", PublicWS: "wss://base.publicnode.com"},
	{ChainName: "blast", ChainID: 81457, EnvPrefix: "BLAST", QNSlug: "blast-mainnet", GBSlug: "blast", CSSlug: "blast-mainnet",
		PublicHTTP: "https://rpc.blast.io", PublicWS: "wss://blast.publicnode.com"},
	{ChainName: "mantle", ChainID: 5000, EnvPrefix: "MANTLE", QNSlug: "mantle-mainnet", GBSlug: "mantle", CSSlug: "mantle-mainnet",
		PublicHTTP: "https://rpc.mantle.xyz", PublicWS: "wss://mantle.publicnode.com"},

	// OP Stack chains
	// mode: 401 Network mismatch (not in plan)
	// zora: 401 Network mismatch (not in plan)
	// fraxtal: 401 Network mismatch (not in plan)
	{ChainName: "ink", ChainID: 57073, EnvPrefix: "INK", QNSlug: "ink-mainnet", GBSlug: "", CSSlug: ""},
	{ChainName: "lisk", ChainID: 1135, EnvPrefix: "LISK", QNSlug: "lisk-mainnet", GBSlug: "", CSSlug: "",
		PublicHTTP: "https://rpc.api.lisk.com", PublicWS: "wss://rpc.api.lisk.com"},
	{ChainName: "soneium", ChainID: 1868, EnvPrefix: "SONEIUM", QNSlug: "soneium-mainnet", GBSlug: "", CSSlug: ""},
	{ChainName: "worldchain", ChainID: 480, EnvPrefix: "WORLDCHAIN", QNSlug: "worldchain-mainnet", GBSlug: "", CSSlug: ""},
	{ChainName: "unichain", ChainID: 130, EnvPrefix: "UNICHAIN", QNSlug: "unichain-mainnet", GBSlug: "", CSSlug: ""},
	{ChainName: "cyber", ChainID: 7560, EnvPrefix: "CYBER", QNSlug: "cyber-mainnet", GBSlug: "", CSSlug: ""},
	// redstone: 401 Network mismatch (not in plan)

	// ZK Rollups
	{ChainName: "zksync", ChainID: 324, EnvPrefix: "ZKSYNC", QNSlug: "zksync-mainnet", GBSlug: "zksync", CSSlug: "zksync-mainnet",
		PublicHTTP: "https://mainnet.era.zksync.io"},
	{ChainName: "linea", ChainID: 59144, EnvPrefix: "LINEA", QNSlug: "linea-mainnet", GBSlug: "linea", CSSlug: "linea-mainnet",
		PublicHTTP: "https://rpc.linea.build", PublicWS: "wss://linea.publicnode.com"},
	{ChainName: "scroll", ChainID: 534352, EnvPrefix: "SCROLL", QNSlug: "scroll-mainnet", GBSlug: "scroll", CSSlug: "scroll-mainnet",
		PublicHTTP: "https://rpc.scroll.io", PublicWS: "wss://scroll.publicnode.com"},
	// polygon_zkevm: TLS cert issue with multichain endpoint
	// starknet: not EVM
	{ChainName: "abstract", ChainID: 2741, EnvPrefix: "ABSTRACT", QNSlug: "abstract-mainnet", GBSlug: "", CSSlug: ""},
	// immutable_zkevm: TLS cert issue with multichain endpoint
	{ChainName: "morph", ChainID: 2818, EnvPrefix: "MORPH", QNSlug: "morph-mainnet", GBSlug: "", CSSlug: ""},

	// Other L2/L3 chains
	// gravity: TLS cert issue with multichain endpoint
	{ChainName: "hemi", ChainID: 43111, EnvPrefix: "HEMI", QNSlug: "hemi-mainnet", GBSlug: "", CSSlug: ""},
	{ChainName: "xai", ChainID: 660279, EnvPrefix: "XAI", QNSlug: "xai-mainnet", GBSlug: "", CSSlug: ""},
	{ChainName: "b3", ChainID: 8333, EnvPrefix: "B3", QNSlug: "b3-mainnet", GBSlug: "", CSSlug: ""},
	// sei: TLS cert issue with multichain endpoint
	{ChainName: "peaq", ChainID: 3338, EnvPrefix: "PEAQ", QNSlug: "peaq-mainnet", GBSlug: "", CSSlug: ""},

	// tron/starknet: not EVM-compatible, disabled
}

// solanaEndpointDef for Solana (separate because it has different RPC structure).
type solanaEndpointDef struct {
	QNSlug           string
	GBSlug           string
	CSSlug           string
	YellowstoneEnv   string
	YellowstoneToken string
}

var solanaDef = solanaEndpointDef{
	QNSlug:           "solana-mainnet",
	GBSlug:           "sol",
	CSSlug:           "solana-mainnet",
	YellowstoneEnv:   "QUICKNODE_YELLOWSTONE_ENDPOINT",
	YellowstoneToken: "QUICKNODE_YELLOWSTONE_TOKEN",
}

// Rate limits per provider — loaded from limits.yaml at runtime.
// These vars are initialized once in init() from limits.Get().
var (
	quickNodeDefaultRPS    int
	quickNodeDefaultBurst  int
	alchemyDefaultRPS      int
	alchemyDefaultBurst    int
	getBlockDefaultRPS     int
	getBlockDefaultBurst   int
	chainstackDefaultRPS   int
	chainstackDefaultBurst int
	publicDefaultRPS       int
	publicDefaultBurst     int
)

func init() {
	lim := limits.Get().Provider
	quickNodeDefaultRPS = lim.QuickNode.RPS
	quickNodeDefaultBurst = lim.QuickNode.Burst
	alchemyDefaultRPS = lim.Alchemy.RPS
	alchemyDefaultBurst = lim.Alchemy.Burst
	getBlockDefaultRPS = lim.GetBlock.RPS
	getBlockDefaultBurst = lim.GetBlock.Burst
	chainstackDefaultRPS = lim.Chainstack.RPS
	chainstackDefaultBurst = lim.Chainstack.Burst
	publicDefaultRPS = lim.Public.RPS
	publicDefaultBurst = lim.Public.Burst
}

// URL auto-construction from a single API key per provider

func buildQuickNodeHTTP(slug, token string) string {
	// Support multichain endpoint names (QUICKNODE_ENDPOINT=wider-newest-putty)
	// Format: https://{endpoint}.{slug}.quiknode.pro/{token}/
	// Without endpoint: https://{slug}.quiknode.pro/{token}/
	epName := getEnvTrimmed("QUICKNODE_ENDPOINT")
	if epName != "" {
		return fmt.Sprintf("https://%s.%s.quiknode.pro/%s/", epName, slug, token)
	}
	return fmt.Sprintf("https://%s.quiknode.pro/%s/", slug, token)
}

func buildQuickNodeWS(slug, token string) string {
	epName := getEnvTrimmed("QUICKNODE_ENDPOINT")
	if epName != "" {
		return fmt.Sprintf("wss://%s.%s.quiknode.pro/%s/", epName, slug, token)
	}
	return fmt.Sprintf("wss://%s.quiknode.pro/%s/", slug, token)
}

func buildAlchemyHTTP(slug, apiKey string) string {
	return fmt.Sprintf("https://%s.g.alchemy.com/v2/%s", slug, apiKey)
}

func buildAlchemyWS(slug, apiKey string) string {
	return fmt.Sprintf("wss://%s.g.alchemy.com/v2/%s", slug, apiKey)
}

func buildGetBlockHTTP(slug, apiKey string) string {
	return fmt.Sprintf("https://%s.getblock.io/%s/mainnet/", slug, apiKey)
}

func buildChainstackHTTP(slug, apiKey string) string {
	return fmt.Sprintf("https://%s.core.chainstack.com/%s", slug, apiKey)
}

// Builders

// BuildEVMProvidersFromEnv builds ChainProviders for all EVM chains from environment variables.
// Priority: per-chain override env var → auto-constructed URL from single API key.
// Only chains with at least one configured endpoint are returned.
func BuildEVMProvidersFromEnv() (map[string]*ChainProviders, error) {
	// Single API keys (auto-construction)
	qnToken := getEnvTrimmed("QUICKNODE_TOKEN")
	alchemyKey := getEnvTrimmed("ALCHEMY_API_KEY")
	gbKey := getEnvTrimmed("GETBLOCK_API_KEY")
	csKey := getEnvTrimmed("CHAINSTACK_API_KEY")

	result := make(map[string]*ChainProviders)

	for _, def := range allChainDefs {
		cp := &ChainProviders{
			ChainID:   def.ChainID,
			ChainName: def.ChainName,
		}

		// QuickNode (primary)
		// 1) Check per-chain override: QUICKNODE_{EnvPrefix}_HTTP
		httpURL := getEnvTrimmed(fmt.Sprintf("QUICKNODE_%s_HTTP", def.EnvPrefix))
		wsURL := getEnvTrimmed(fmt.Sprintf("QUICKNODE_%s_WS", def.EnvPrefix))
		// 2) Auto-construct from token + slug
		if httpURL == "" && qnToken != "" && def.QNSlug != "" {
			httpURL = buildQuickNodeHTTP(def.QNSlug, qnToken)
			wsURL = buildQuickNodeWS(def.QNSlug, qnToken)
		}
		if httpURL != "" {
			ep := newEndpoint(ProviderQuickNode, PriorityPrimary, def.ChainName, def.ChainID,
				httpURL, wsURL, quickNodeDefaultRPS, quickNodeDefaultBurst)
			cp.Endpoints = append(cp.Endpoints, ep)
		}

		// Alchemy (secondary)
		alcHTTP := getEnvTrimmed(fmt.Sprintf("ALCHEMY_%s_HTTP", def.EnvPrefix))
		alcWS := getEnvTrimmed(fmt.Sprintf("ALCHEMY_%s_WS", def.EnvPrefix))
		if alcHTTP == "" && alchemyKey != "" && def.AlchemySlug != "" {
			alcHTTP = buildAlchemyHTTP(def.AlchemySlug, alchemyKey)
			alcWS = buildAlchemyWS(def.AlchemySlug, alchemyKey)
		}
		if alcHTTP != "" {
			ep := newEndpoint(ProviderAlchemy, PrioritySecondary, def.ChainName, def.ChainID,
				alcHTTP, alcWS, alchemyDefaultRPS, alchemyDefaultBurst)
			cp.Endpoints = append(cp.Endpoints, ep)
		}

		// GetBlock (tertiary)
		gbHTTP := getEnvTrimmed(fmt.Sprintf("GETBLOCK_%s_HTTP", def.EnvPrefix))
		if gbHTTP == "" && gbKey != "" && def.GBSlug != "" {
			gbHTTP = buildGetBlockHTTP(def.GBSlug, gbKey)
		}
		if gbHTTP != "" {
			ep := newEndpoint(ProviderGetBlock, PriorityTertiary, def.ChainName, def.ChainID,
				gbHTTP, "", getBlockDefaultRPS, getBlockDefaultBurst)
			cp.Endpoints = append(cp.Endpoints, ep)
		}

		// Chainstack (quaternary)
		csHTTP := getEnvTrimmed(fmt.Sprintf("CHAINSTACK_%s_HTTP", def.EnvPrefix))
		if csHTTP == "" && csKey != "" && def.CSSlug != "" {
			csHTTP = buildChainstackHTTP(def.CSSlug, csKey)
		}
		if csHTTP != "" {
			ep := newEndpoint(ProviderChainstack, PriorityFallback, def.ChainName, def.ChainID,
				csHTTP, "", chainstackDefaultRPS, chainstackDefaultBurst)
			cp.Endpoints = append(cp.Endpoints, ep)
		}

		// Public free RPCs (fallback)
		// Always added as last-resort backup. Provides WS for real-time events
		// even when paid providers are rate-limited or unavailable.
		if def.PublicHTTP != "" || def.PublicWS != "" {
			pubHTTP := def.PublicHTTP
			pubWS := def.PublicWS
			ep := newEndpoint(ProviderPublic, PriorityFallback, def.ChainName, def.ChainID,
				pubHTTP, pubWS, publicDefaultRPS, publicDefaultBurst)
			cp.Endpoints = append(cp.Endpoints, ep)
		}

		// Extra public free RPCs (additional fallbacks)
		for _, extraURL := range def.ExtraPublicHTTPs {
			ep := newEndpoint(ProviderPublic, PriorityFallback, def.ChainName, def.ChainID,
				extraURL, "", publicDefaultRPS, publicDefaultBurst)
			cp.Endpoints = append(cp.Endpoints, ep)
		}

		if len(cp.Endpoints) > 0 {
			result[def.ChainName] = cp
		}
	}

	return result, nil
}

// SolanaProviderConfig holds Solana-specific provider configuration.
type SolanaProviderConfig struct {
	Providers        *ChainProviders
	YellowstoneURL   string
	YellowstoneToken string
}

// BuildSolanaProvidersFromEnv builds Solana provider configuration from environment variables.
func BuildSolanaProvidersFromEnv() (*SolanaProviderConfig, error) {
	qnToken := getEnvTrimmed("QUICKNODE_TOKEN")
	gbKey := getEnvTrimmed("GETBLOCK_API_KEY")
	csKey := getEnvTrimmed("CHAINSTACK_API_KEY")

	cp := &ChainProviders{
		ChainID:   0,
		ChainName: "solana",
	}

	// QuickNode
	httpURL := getEnvTrimmed("QUICKNODE_SOLANA_HTTP") // override
	wsURL := getEnvTrimmed("QUICKNODE_SOLANA_WS")
	if httpURL == "" && qnToken != "" && solanaDef.QNSlug != "" {
		httpURL = buildQuickNodeHTTP(solanaDef.QNSlug, qnToken)
		wsURL = buildQuickNodeWS(solanaDef.QNSlug, qnToken)
	}
	if httpURL != "" {
		ep := newEndpoint(ProviderQuickNode, PriorityPrimary, "solana", 0,
			httpURL, wsURL, quickNodeDefaultRPS, quickNodeDefaultBurst)
		cp.Endpoints = append(cp.Endpoints, ep)
	}

	// GetBlock
	gbHTTP := getEnvTrimmed("GETBLOCK_SOLANA_HTTP")
	gbWS := getEnvTrimmed("GETBLOCK_SOLANA_WS")
	if gbHTTP == "" && gbKey != "" && solanaDef.GBSlug != "" {
		gbHTTP = buildGetBlockHTTP(solanaDef.GBSlug, gbKey)
	}
	if gbHTTP != "" {
		ep := newEndpoint(ProviderGetBlock, PrioritySecondary, "solana", 0,
			gbHTTP, gbWS, getBlockDefaultRPS, getBlockDefaultBurst)
		cp.Endpoints = append(cp.Endpoints, ep)
	}

	// Chainstack
	csHTTP := getEnvTrimmed("CHAINSTACK_SOLANA_HTTP")
	if csHTTP == "" && csKey != "" && solanaDef.CSSlug != "" {
		csHTTP = buildChainstackHTTP(solanaDef.CSSlug, csKey)
	}
	if csHTTP != "" {
		ep := newEndpoint(ProviderChainstack, PriorityTertiary, "solana", 0,
			csHTTP, "", chainstackDefaultRPS, chainstackDefaultBurst)
		cp.Endpoints = append(cp.Endpoints, ep)
	}

	cfg := &SolanaProviderConfig{
		YellowstoneURL:   getEnvTrimmed(solanaDef.YellowstoneEnv),
		YellowstoneToken: getEnvTrimmed(solanaDef.YellowstoneToken),
	}

	if len(cp.Endpoints) > 0 {
		cfg.Providers = cp
	}

	return cfg, nil
}

// GetStreamConfig returns QuickNode Streams configuration for a chain from env vars.
func GetStreamConfig(chainName string) (streamID, streamToken string) {
	prefix := fmt.Sprintf("QUICKNODE_STREAM_%s", strings.ToUpper(chainName))
	streamID = getEnvTrimmed(prefix + "_ID")
	streamToken = getEnvTrimmed(prefix + "_TOKEN")
	return
}

// GetSupportedEVMChains returns the list of all supported EVM chain names.
func GetSupportedEVMChains() []string {
	chains := make([]string, 0, len(allChainDefs))
	for _, def := range allChainDefs {
		chains = append(chains, def.ChainName)
	}
	return chains
}

// GetChainID returns the chain ID for a given chain name, or 0 if not found.
func GetChainID(chainName string) int64 {
	for _, def := range allChainDefs {
		if def.ChainName == chainName {
			return def.ChainID
		}
	}
	return 0
}

func newEndpoint(name ProviderName, priority ProviderPriority, chain string, chainID int64, httpURL, wsURL string, maxRPS, maxBurst int) *ProviderEndpoint {
	return &ProviderEndpoint{
		Name:     name,
		Priority: priority,
		HTTPURL:  httpURL,
		WSURL:    wsURL,
		Chain:    chain,
		ChainID:  chainID,
		MaxRPS:   maxRPS,
		MaxBurst: maxBurst,
		healthy:  true,
		limiter:  rate.NewLimiter(rate.Limit(maxRPS), maxBurst),
	}
}

func getEnvTrimmed(key string) string {
	return strings.TrimSpace(os.Getenv(key))
}
