package contracts

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Chain ID constants for all supported networks.
const (
	ChainIDPolygon        int64 = 137
	ChainIDOptimism       int64 = 10
	ChainIDAvalanche      int64 = 43114
	ChainIDBase           int64 = 8453
	ChainIDFantom         int64 = 250
	ChainIDCelo           int64 = 42220
	ChainIDGnosis         int64 = 100
	ChainIDFlare          int64 = 14
	ChainIDKaia           int64 = 8217
	ChainIDSonic          int64 = 146
	ChainIDArbitrumNova   int64 = 42170
	ChainIDBlast          int64 = 81457
	ChainIDMantle         int64 = 5000
	ChainIDMode           int64 = 34443
	ChainIDZora           int64 = 7777777
	ChainIDFraxtal        int64 = 252
	ChainIDInk            int64 = 57073
	ChainIDLisk           int64 = 1135
	ChainIDSoneium        int64 = 1868
	ChainIDWorldchain     int64 = 480
	ChainIDUnichain       int64 = 130
	ChainIDCyber          int64 = 7560
	ChainIDRedstone       int64 = 690
	ChainIDZkSync         int64 = 324
	ChainIDLinea          int64 = 59144
	ChainIDScroll         int64 = 534352
	ChainIDPolygonZkEVM   int64 = 1101
	ChainIDAbstract       int64 = 2741
	ChainIDImmutableZkEVM int64 = 13371
	ChainIDMorph          int64 = 2818
	ChainIDGravity        int64 = 1625
	ChainIDHemi           int64 = 43111
	ChainIDXai            int64 = 660279
	ChainIDB3             int64 = 8333
	ChainIDSei            int64 = 1329
	ChainIDPeaq           int64 = 3338
)

// Multicall3 universal address (same on almost all chains via CREATE2).
var multicall3Universal = common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")

// OP Stack WETH predeploy (same on all OP Stack chains).
var opStackWETH = common.HexToAddress("0x4200000000000000000000000000000000000006")

// ChainInfo holds static information about a supported chain.
type ChainInfo struct {
	ChainID        int64
	Name           string
	NativeCurrency string
	WrappedNative  common.Address
	Multicall3     common.Address
	BlockTime      time.Duration
	DEXes          map[string]DEXConfig
	StableCoins    map[string]common.Address
}

// ChainRegistry maps chain names to their info.
// All addresses verified from official docs / block explorers.
// Frontend can enable/disable chains via filters — all chains are listed here.
var ChainRegistry = map[string]ChainInfo{

	// MAJOR L1 EVM CHAINS

	"ethereum": {
		ChainID: ChainIDEthereum, Name: "Ethereum", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"),
		Multicall3:    multicall3Universal, BlockTime: 12 * time.Second,
		DEXes: map[string]DEXConfig{
			"uniswap_v2":     {Name: "Uniswap V2", Router: common.HexToAddress("0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D"), Factory: common.HexToAddress("0x5C69bEe701ef814a2B6a3EDD4B1652CB9cc5aA6f"), Type: "v2", Fee: 30},
			"uniswap_v3":     {Name: "Uniswap V3", Router: common.HexToAddress("0xE592427A0AEce92De3Edee1F18E0157C05861564"), Factory: common.HexToAddress("0x1F98431c8aD98523631AE4a59f267346ea31F984"), Quoter: common.HexToAddress("0xb27308f9F90D607463bb33eA1BeBb41C27CE5AB6"), Type: "v3"},
			"sushiswap_v2":   {Name: "SushiSwap", Router: common.HexToAddress("0xd9e1cE17f2641f24aE83637ab66a2cca9C378B9F"), Factory: common.HexToAddress("0xC0AEe478e3658e2610c5F7A4A2E1777cE9e4f2Ac"), Type: "v2", Fee: 30},
			"pancakeswap_v3": {Name: "PancakeSwap V3", Router: common.HexToAddress("0x13f4EA83D0bd40E75C8222255bc855a974568Dd4"), Factory: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), Quoter: common.HexToAddress("0xB048Bbc1Ee6b733FFfCFb9e9CeF7375518e25997"), Type: "v3"},
			"shibaswap":      {Name: "ShibaSwap", Router: common.HexToAddress("0x03f7724180AA6b939894B5Ca4314783B0b36b329"), Factory: common.HexToAddress("0x115934131916C8b277DD010Ee02de363c09d037c"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDT": common.HexToAddress("0xdAC17F958D2ee523a2206206994597C13D831ec7"),
			"USDC": common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"),
			"DAI":  common.HexToAddress("0x6B175474E89094C44Da98b954EedeAC495271d0F"),
		},
	},

	"bsc": {
		ChainID: ChainIDBSC, Name: "BNB Smart Chain", NativeCurrency: "BNB",
		WrappedNative: common.HexToAddress("0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c"),
		Multicall3:    multicall3Universal, BlockTime: 3 * time.Second,
		DEXes: map[string]DEXConfig{
			"pancakeswap_v2": {Name: "PancakeSwap V2", Router: common.HexToAddress("0x10ED43C718714eb63d5aA57B78B54704E256024E"), Factory: common.HexToAddress("0xcA143Ce32Fe78f1f7019d7d551a6402fC5350c73"), Type: "v2", Fee: 25},
			"pancakeswap_v3": {Name: "PancakeSwap V3", Router: common.HexToAddress("0x13f4EA83D0bd40E75C8222255bc855a974568Dd4"), Factory: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), Quoter: common.HexToAddress("0xB048Bbc1Ee6b733FFfCFb9e9CeF7375518e25997"), Type: "v3"},
			"biswap":         {Name: "BiSwap", Router: common.HexToAddress("0x3a6d8cA21D1CF76F653A67577FA0D27453350dD8"), Factory: common.HexToAddress("0x858E3312ed3A876947EA49d572A7C42DE08af7EE"), Type: "v2", Fee: 10},
			"apeswap":        {Name: "ApeSwap", Router: common.HexToAddress("0xcF0feBd3f17CEf5b47b0cD257aCf6025c5BFf3b7"), Factory: common.HexToAddress("0x0841BD0B734E4F5853f0dD8d7Ea989fA6e62f2e8"), Type: "v2", Fee: 20},
			"thena_v1":       {Name: "Thena V1", Router: common.HexToAddress("0xd4ae6eCA985340Dd434D38F470aCCce4DC78D109"), Factory: common.HexToAddress("0xAFD89d21BdB66d00817d4153E055830B1c2B3970"), Type: "v2", Fee: 30},
			"babyswap":       {Name: "BabySwap", Router: common.HexToAddress("0x325E343f1dE602396E256B67eFd1F61C3A6B38Bd"), Factory: common.HexToAddress("0x86407bEa2078ea5f5EB5A52B2caA963bC1F889Da"), Type: "v2", Fee: 30},
			"mdex":           {Name: "MDEX", Router: common.HexToAddress("0x7DAe51BD3E3376B8c7c4900E9107f12Be3AF1bA8"), Factory: common.HexToAddress("0x3CD1C46068dAEa5Ebb0d3f55F6915B10648062B8"), Type: "v2", Fee: 30},
			// DISABLED: NomiSwap — non-standard ABI causes errors.
			// "nomiswap":       {Name: "Nomiswap", Router: common.HexToAddress("0xD654953D746f0b114d1F85332Dc43446ac79413d"), Factory: common.HexToAddress("0xd6715A8be3944ec72738F0BFDC739571b414D2B3"), Type: "v2", Fee: 30},
			"uniswap_v3": {Name: "Uniswap V3", Router: common.HexToAddress("0xB971eF87ede563556b2ED4b1C0b0019111Dd85d2"), Factory: common.HexToAddress("0xdB1d10011AD0Ff90774D0C6Bb92e5C5c8b4461F7"), Quoter: common.HexToAddress("0x78D78E420Da98ad378D7799bE8f4AF69033EB077"), Type: "v3"},
		},
		StableCoins: map[string]common.Address{
			"USDT": common.HexToAddress("0x55d398326f99059fF775485246999027B3197955"),
			"USDC": common.HexToAddress("0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d"),
			"BUSD": common.HexToAddress("0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56"),
		},
	},

	"polygon": {
		ChainID: ChainIDPolygon, Name: "Polygon", NativeCurrency: "MATIC",
		WrappedNative: common.HexToAddress("0x0d500B1d8E8eF31E21C99d1Db9A6444d3ADf1270"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			"quickswap_v2": {Name: "QuickSwap V2", Router: common.HexToAddress("0xa5E0829CaCEd8fFDD4De3c43696c57F7D7A678ff"), Factory: common.HexToAddress("0x5757371414417b8C6CAad45bAeF941aBc7d3Ab32"), Type: "v2", Fee: 30},
			"quickswap_v3": {Name: "QuickSwap V3", Router: common.HexToAddress("0xf5b509bB0909a69B1c207E495f687a596C168E12"), Factory: common.HexToAddress("0x411b0fAcC3489691f28ad58c47006AF5E3Ab3A28"), Type: "v3"},
			"sushiswap":    {Name: "SushiSwap", Router: common.HexToAddress("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506"), Factory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), Type: "v2", Fee: 30},
			"uniswap_v3":   {Name: "Uniswap V3", Router: common.HexToAddress("0xE592427A0AEce92De3Edee1F18E0157C05861564"), Factory: common.HexToAddress("0x1F98431c8aD98523631AE4a59f267346ea31F984"), Quoter: common.HexToAddress("0xb27308f9F90D607463bb33eA1BeBb41C27CE5AB6"), Type: "v3"},
			"uniswap_v2":   {Name: "Uniswap V2", Router: common.HexToAddress("0xedf6066a2b290c185783862c7f4776a2c8077ad1"), Factory: common.HexToAddress("0x9e5A52f57b3038F1B8EeE45F28b3C1967e22799C"), Type: "v2", Fee: 30},
			"apeswap":      {Name: "ApeSwap", Router: common.HexToAddress("0xC0788A3aD43d79aa53B09c2EaCc313A787d1d607"), Factory: common.HexToAddress("0xCf083Be4164828f00cAE704EC15a36D711491284"), Type: "v2", Fee: 20},
		},
		StableCoins: map[string]common.Address{
			"USDT": common.HexToAddress("0xc2132D05D31c914a87C6611C10748AEb04B58e8F"),
			"USDC": common.HexToAddress("0x3c499c542cEF5E3811e1192ce70d8cC03d5c3359"),
			"DAI":  common.HexToAddress("0x8f3Cf7ad23Cd3CaDbD9735AFf958023239c6A063"),
		},
	},

	"avalanche": {
		ChainID: ChainIDAvalanche, Name: "Avalanche C-Chain", NativeCurrency: "AVAX",
		WrappedNative: common.HexToAddress("0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			"traderjoe_v2":   {Name: "TraderJoe V2", Router: common.HexToAddress("0x60aE616a2155Ee3d9A68541Ba4544862310933d4"), Factory: common.HexToAddress("0x9Ad6C38BE94206cA50bb0d90783181662f0Cfa10"), Type: "v2", Fee: 30},
			"pangolin":       {Name: "Pangolin", Router: common.HexToAddress("0xE54Ca86531e17Ef3616d22Ca28b0D458b6C89106"), Factory: common.HexToAddress("0xefa94DE7a4656D787667C749f7E1223D71E9FD88"), Type: "v2", Fee: 30},
			"sushiswap":      {Name: "SushiSwap", Router: common.HexToAddress("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506"), Factory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), Type: "v2", Fee: 30},
			"uniswap_v3":     {Name: "Uniswap V3", Router: common.HexToAddress("0xbb00FF08d01D300023C629E8fFfFcb65A5a578cE"), Factory: common.HexToAddress("0x740b1c1de25031C31FF4fC9A62f554A55cdC1baD"), Quoter: common.HexToAddress("0xbe0F5544EC67e9B3b2D979aaA43f18Fd87E6257F"), Type: "v3"},
			"pancakeswap_v3": {Name: "PancakeSwap V3", Router: common.HexToAddress("0x32226588378236Fd0c7c4053999F88aC0e5cAC77"), Factory: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), Quoter: common.HexToAddress("0xB048Bbc1Ee6b733FFfCFb9e9CeF7375518e25997"), Type: "v3"},
			"sushiswap_v3":   {Name: "SushiSwap V3", Router: common.HexToAddress("0x33895c09a0Ec0718Ce66AB35A1AF6b1e60b3b72e"), Factory: common.HexToAddress("0x3e603C14aF37EBdaD31709C4f848Fc6aD5BEc715"), Quoter: common.HexToAddress("0x0524E833cCD057e4d7A296e3aaAb9f7675964Ce1"), Type: "v3"},
			"uniswap_v2":     {Name: "Uniswap V2", Router: common.HexToAddress("0x4752ba5dbc23f44d87826276bf6fd6b1c372ad24"), Factory: common.HexToAddress("0x9e5A52f57b3038F1B8EeE45F28b3C1967e22799C"), Type: "v2", Fee: 30},
			"traderjoe_lb":   {Name: "TraderJoe LB", Router: common.HexToAddress("0x18556DA13313f3532c54711497A8FedAC273220E"), Factory: common.HexToAddress("0x8e42f2F4101563bF679975178e880FD87d3eFd4e"), Quoter: common.HexToAddress("0x64b57F4249aA99a812212cee7DAEFEDC40B203cD"), Type: "lb"}, // LBQuoter v2.2
			"pharaoh":        {Name: "Pharaoh", Router: common.HexToAddress("0xAAA45c8F5ef92a000a121d102F4e89278a711Faa"), Factory: common.HexToAddress("0xAAA16c016BF556fcD620328f0759252E29b1AB57"), Type: "solidly", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDT":   common.HexToAddress("0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7"),
			"USDC":   common.HexToAddress("0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E"),
			"USDC.e": common.HexToAddress("0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664"),
			"USDT.e": common.HexToAddress("0xc7198437980c041c805A1EDcbA50c1Ce5db95118"),
		},
	},

	"fantom": {
		ChainID: ChainIDFantom, Name: "Fantom Opera", NativeCurrency: "FTM",
		WrappedNative: common.HexToAddress("0x21be370D5312f44cB42ce377BC9b8a0cEF1A4C83"),
		Multicall3:    multicall3Universal, BlockTime: 1 * time.Second,
		DEXes: map[string]DEXConfig{
			"spookyswap": {Name: "SpookySwap", Router: common.HexToAddress("0xF491e7B69E4244ad4002BC14e878a34207E38c29"), Factory: common.HexToAddress("0x152eE697f2E276fA89E96742e9bB9aB1F2E61bE3"), Type: "v2", Fee: 20},
			"spiritswap": {Name: "SpiritSwap", Router: common.HexToAddress("0x16327E3FbDaCA3bcF7E38F5Af2599D2DDc33aE52"), Factory: common.HexToAddress("0xEF45d134b73241eDa7703fa787148D9C9F4950b0"), Type: "v2", Fee: 30},
			"equalizer":  {Name: "Equalizer", Router: common.HexToAddress("0x1A05EB736873485655F29a37DEf8a0AA87F5a447"), Factory: common.HexToAddress("0xc6366EFD0AF1d09171aA0D36D3922025236E6413"), Type: "v2", Fee: 30},
			"wigoswap":   {Name: "WigoSwap", Router: common.HexToAddress("0x5023882f4D1EC10544FCB2066abE9C1645E95571"), Factory: common.HexToAddress("0xC831A5cBfb4aC2Da5Ed5B194385DFD9bF5bFcBa7"), Type: "v2", Fee: 19},
			"sushiswap":  {Name: "SushiSwap", Router: common.HexToAddress("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506"), Factory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0x04068DA6C83AFCFA0e13ba15A6696662335D5B75"),
			"USDT": common.HexToAddress("0x049d68029688eAbF473097a2fC38ef61633A3C7A"),
		},
	},

	"celo": {
		ChainID: ChainIDCelo, Name: "Celo", NativeCurrency: "CELO",
		WrappedNative: common.HexToAddress("0x471EcE3750Da237f93B8E339c536989b8978a438"),
		Multicall3:    multicall3Universal, BlockTime: 5 * time.Second,
		DEXes: map[string]DEXConfig{
			"ubeswap":    {Name: "Ubeswap", Router: common.HexToAddress("0xE3D8bd6Aed4F159bc8000a9cD47CffDb95F96121"), Factory: common.HexToAddress("0x62d5b84bE28a183aBB507E125B384122D2C25fAE"), Type: "v2", Fee: 30},
			"uniswap_v3": {Name: "Uniswap V3", Router: common.HexToAddress("0x5615CDAb10dc425a742d643d949a7F474C01abc4"), Factory: common.HexToAddress("0xAfE208a311B21f13EF87E33A90049fC17A7acDEc"), Quoter: common.HexToAddress("0x82825d0554fA07f7FC52Ab63c961F330fdEFa8E8"), Type: "v3"},
			"uniswap_v2": {Name: "Uniswap V2", Router: common.HexToAddress("0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D"), Factory: common.HexToAddress("0x79a530c8e2fA8748B7B40dd3629C0520c2cCf03f"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"cUSD": common.HexToAddress("0x765DE816845861e75A25fCA122bb6898B8B1282a"),
			"USDC": common.HexToAddress("0xcebA9300f2b948710d2653dD7B07f33A8B32118C"),
		},
	},

	"gnosis": {
		ChainID: ChainIDGnosis, Name: "Gnosis Chain", NativeCurrency: "xDAI",
		WrappedNative: common.HexToAddress("0xe91D153E0b41518A2Ce8Dd3D7944Fa863463a97d"),
		Multicall3:    multicall3Universal, BlockTime: 5 * time.Second,
		DEXes: map[string]DEXConfig{
			"sushiswap": {Name: "SushiSwap", Router: common.HexToAddress("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506"), Factory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), Type: "v2", Fee: 30},
			"honeyswap": {Name: "Honeyswap", Router: common.HexToAddress("0x1C232F01118CB8B424793ae03F870aa7D0ac7f77"), Factory: common.HexToAddress("0xA818b4F111Ccac7AA31D0BCc0806d64F2E0737D7"), Type: "v2", Fee: 30},
			"swapr":     {Name: "Swapr", Router: common.HexToAddress("0xB9960d9bcA016e9748bE75dd52F02188B9d0829f"), Factory: common.HexToAddress("0x5D48C95AdfFD4B40c1AAADc4e08fc44117E02179"), Type: "v2", Fee: 25},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0xDDAfbb505ad214D7b80b1f830fcCc89B60fb7A83"),
			"USDT": common.HexToAddress("0x4ECaBa5870353805a9F068101A40E0f32ed605C6"),
		},
	},

	"flare": {
		ChainID: ChainIDFlare, Name: "Flare", NativeCurrency: "FLR",
		WrappedNative: common.HexToAddress("0x1D80c49BbBCd1C0911346656B529DF9E5c2F783d"),
		Multicall3:    multicall3Universal, BlockTime: 3 * time.Second,
		DEXes: map[string]DEXConfig{
			"blazeswap": {Name: "BlazeSwap", Router: common.HexToAddress("0xe3A1b355ca63abCBC9589334B5e609583C7BAa06"), Factory: common.HexToAddress("0x3ad13e1bDD283e4F8d8196b002b80D1BADF39884"), Type: "v2", Fee: 30},
			"sparkdex":  {Name: "SparkDEX", Router: common.HexToAddress("0x0000000000000000000000000000000000000000"), Factory: common.HexToAddress("0x16b619B04c961E8f4F06C10B42FDAbb328980A89"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{},
	},

	"kaia": {
		ChainID: ChainIDKaia, Name: "Kaia (Klaytn)", NativeCurrency: "KLAY",
		WrappedNative: common.HexToAddress("0x19Aac5f612f524B754CA7e7c41cbFa2E981A4432"),
		Multicall3:    multicall3Universal, BlockTime: 1 * time.Second,
		DEXes: map[string]DEXConfig{
			"dragonswap": {Name: "DragonSwap", Router: common.HexToAddress("0x0000000000000000000000000000000000000000"), Factory: common.HexToAddress("0x0000000000000000000000000000000000000000"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{},
	},

	"sonic": {
		ChainID: ChainIDSonic, Name: "Sonic", NativeCurrency: "S",
		WrappedNative: common.HexToAddress("0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38"),
		Multicall3:    multicall3Universal, BlockTime: 500 * time.Millisecond,
		DEXes: map[string]DEXConfig{
			"spookyswap_v2": {Name: "SpookySwap V2", Router: common.HexToAddress("0x0000000000000000000000000000000000000000"), Factory: common.HexToAddress("0xEE4bC42157cf65291Ba2FE839AE127e3Cc76f741"), Type: "v2", Fee: 20},
			"spookyswap_v3": {Name: "SpookySwap V3", Router: common.HexToAddress("0x0000000000000000000000000000000000000000"), Factory: common.HexToAddress("0x3D91B700252e0E3eE7805d12e048a988Ab69C8ad"), Type: "v3"},
			"shadow_cl":     {Name: "Shadow CL", Router: common.HexToAddress("0x0000000000000000000000000000000000000000"), Factory: common.HexToAddress("0xcD2d0637c94fe77C2896BbCBB174cefFb08DE6d7"), Type: "v3"},
			"swapx":         {Name: "SwapX", Router: common.HexToAddress("0x0000000000000000000000000000000000000000"), Factory: common.HexToAddress("0x8121a3F8c4176E9765deEa0B95FA2BDfD3016794"), Type: "algebra"},
			"shadow_amm":    {Name: "Shadow AMM", Router: common.HexToAddress("0x0000000000000000000000000000000000000000"), Factory: common.HexToAddress("0x2dA25E7446A70D7be65fd4c053948BEcAA6374c8"), Type: "solidly", Fee: 20},
			"equalizer":     {Name: "Equalizer", Router: common.HexToAddress("0x0000000000000000000000000000000000000000"), Factory: common.HexToAddress("0xDDD9845Ba0D8f38d3045f804f67A1a8B9A528FcC"), Type: "solidly", Fee: 20},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0x29219dd400f2Bf60E5a23d13Be72B486D4038894"),
		},
	},

	// OPTIMISTIC ROLLUPS

	"arbitrum": {
		ChainID: ChainIDArbitrum, Name: "Arbitrum One", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0x82aF49447D8a07e3bd95BD0d56f35241523fBab1"),
		Multicall3:    multicall3Universal, BlockTime: 250 * time.Millisecond,
		DEXes: map[string]DEXConfig{
			"uniswap_v3":        {Name: "Uniswap V3", Router: common.HexToAddress("0xE592427A0AEce92De3Edee1F18E0157C05861564"), Factory: common.HexToAddress("0x1F98431c8aD98523631AE4a59f267346ea31F984"), Quoter: common.HexToAddress("0xb27308f9F90D607463bb33eA1BeBb41C27CE5AB6"), Type: "v3"},
			"uniswap_v2":        {Name: "Uniswap V2", Router: common.HexToAddress("0x4752ba5dbc23f44d87826276bf6fd6b1c372ad24"), Factory: common.HexToAddress("0xf1D7CC64Fb4452F05c498126312eBE29f30Fbcf9"), Type: "v2", Fee: 30},
			"sushiswap":         {Name: "SushiSwap", Router: common.HexToAddress("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506"), Factory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), Type: "v2", Fee: 30},
			"camelot":           {Name: "Camelot", Router: common.HexToAddress("0xc873fEcbd354f5A56E00E710B90EF4201db2448d"), Factory: common.HexToAddress("0x6EcCab422D763aC031210895C81787E87B43A652"), Type: "v2", Fee: 30},
			"traderjoe":         {Name: "TraderJoe", Router: common.HexToAddress("0xb4315e873dBcf96Ffd0acd8EA43f689D8c20fB30"), Factory: common.HexToAddress("0x8e42f2F4101563bF679975178e880FD87d3eFd4e"), Type: "v2", Fee: 30},
			"zyberswap":         {Name: "Zyberswap", Router: common.HexToAddress("0x16e71B13fE6079B4312063F7E81F76d165ee32C0"), Factory: common.HexToAddress("0xAC2ee06A14c52570Ef3B9812Ed240BCe359772e7"), Type: "v2", Fee: 30},
			"ramses_v2":         {Name: "Ramses V2", Router: common.HexToAddress("0xAAA87963EFeB6f7E0a2711F397663105Acb1805e"), Factory: common.HexToAddress("0xAAA20D08e59F6561f242b08513D36266C5A29415"), Type: "solidly", Fee: 30},
			"chronos":           {Name: "Chronos", Router: common.HexToAddress("0xE708aA9E887980750C040a6A2Cb901c37Aa34f3b"), Factory: common.HexToAddress("0xCe9240869391928253Ed9cc9Bcb8cb98CB5B0722"), Type: "solidly", Fee: 30},
			"pancakeswap_v3":    {Name: "PancakeSwap V3", Router: common.HexToAddress("0x32226588378236Fd0c7c4053999F88aC0e5cAC77"), Factory: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), Quoter: common.HexToAddress("0xB048Bbc1Ee6b733FFfCFb9e9CeF7375518e25997"), Type: "v3"},
			"sushiswap_v3":      {Name: "SushiSwap V3", Router: common.HexToAddress("0x8A21F6768C1f8075791D08546Dadf6daA0bE820c"), Factory: common.HexToAddress("0x1af415a1EbA07a4986a52B6f2e7dE7003D82231e"), Quoter: common.HexToAddress("0x0524E833cCD057e4d7A296e3aaAb9f7675964Ce1"), Type: "v3"},
			"kyberswap_elastic": {Name: "KyberSwap Elastic", Router: common.HexToAddress("0xF9c2b5746c946EF883ab2660BbbB1f10A5bdeAb4"), Factory: common.HexToAddress("0xC7a590291e07B9fe9E64b86c58fD8fC764308C4A"), Quoter: common.HexToAddress("0x4d47fd5a29904Dae0Ef51b1c450C9750F15D7856"), Type: "v3"},
			"camelot_v3":        {Name: "Camelot V3", Router: common.HexToAddress("0x1F721E2E82F6676FCE4eA07A5958cF098D339e18"), Factory: common.HexToAddress("0x1a3c9B1d2F0529D97f2afC5136Cc23e58f1FD35B"), Quoter: common.HexToAddress("0x0Fc73040b26E9bC8514fA028D998E73A254Fa76E"), Type: "algebra"},
			"camelot_v4":        {Name: "Camelot V4", Router: common.HexToAddress("0x4ee15342d6Deb297c3A2aA7CFFd451f788675F53"), Factory: common.HexToAddress("0xBefC4b405041c5833f53412fF997ed2f697a2f37"), Quoter: common.HexToAddress("0xFe24b2cDfF01B644995bc248bA8497467d688F7B"), Type: "algebra"},
			"traderjoe_lb":      {Name: "Trader Joe LB", Router: common.HexToAddress("0x18556DA13313f3532c54711497A8FedAC273220E"), Factory: common.HexToAddress("0xb43120c4745967fa9b93E79C149E66B0f2D6Fe0c"), Quoter: common.HexToAddress("0x9A550a522BBaDFB69019b0432800Ed17855A51C3"), Type: "lb"},
			"balancer_v3":       {Name: "Balancer V3", Router: common.HexToAddress("0xEAedc32a51c510d35ebC11088fD5fF2b47aACF2E"), Factory: common.HexToAddress("0xAc27df81663d139072E615855eF9aB0Af3FBD281"), Quoter: common.HexToAddress("0xbA1333333333a1BA1108E8412f11850A5C319bA9"), Type: "balancer"},
			"fluid":             {Name: "Fluid DEX", Router: common.HexToAddress("0x52Aa899454998Be5b000Ad077a46Bbe360F4e497"), Factory: common.HexToAddress("0x91716C4EDA1Fb55e84Bf8b4c7085f84285c19085"), Quoter: common.HexToAddress("0x05Bd8269A20C472b148246De20E6852091BF16Ff"), Type: "fluid"},
		},
		StableCoins: map[string]common.Address{
			"USDT":   common.HexToAddress("0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9"),
			"USDC":   common.HexToAddress("0xaf88d065e77c8cC2239327C5EDb3A432268e5831"),
			"USDC.e": common.HexToAddress("0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8"),
		},
	},

	"arbitrum_nova": {
		ChainID: ChainIDArbitrumNova, Name: "Arbitrum Nova", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0x722E8BdD2ce80A4422E880164f2079488e115365"),
		Multicall3:    multicall3Universal, BlockTime: 250 * time.Millisecond,
		DEXes: map[string]DEXConfig{
			"sushiswap": {Name: "SushiSwap", Router: common.HexToAddress("0x1b02dA8Cb0d097eB8D57A175b88c7D8b47997506"), Factory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0x750ba8b76187092B0D1E87E28daaf484d1b5273b"),
		},
	},

	"optimism": {
		ChainID: ChainIDOptimism, Name: "Optimism", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			"velodrome_v2": {Name: "Velodrome V2", Router: common.HexToAddress("0xa062aE8A9c5e11aaA026fc2670B0D65cCc8B2858"), Factory: common.HexToAddress("0xF1046053aa5682b4F9a81b5481394DA16BE5FF5a"), Type: "solidly", Fee: 30},
			"uniswap_v3":   {Name: "Uniswap V3", Router: common.HexToAddress("0xE592427A0AEce92De3Edee1F18E0157C05861564"), Factory: common.HexToAddress("0x1F98431c8aD98523631AE4a59f267346ea31F984"), Quoter: common.HexToAddress("0xb27308f9F90D607463bb33eA1BeBb41C27CE5AB6"), Type: "v3"},
			"uniswap_v2":   {Name: "Uniswap V2", Router: common.HexToAddress("0x4a7b5da61326a6379179b40d00f57e5bbdc962c2"), Factory: common.HexToAddress("0x0c3c1c532F1e39EdF36BE9Fe0bE1410313E074Bf"), Type: "v2", Fee: 30},
			"zipswap":      {Name: "Zipswap", Router: common.HexToAddress("0xE6Df0BB08e5A97b40B21950a0A51b94c4DbA0Ff6"), Factory: common.HexToAddress("0x8BCeDD62DD46F1A76F8A1633d4f5B76e0CDa521E"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDT": common.HexToAddress("0x94b008aA00579c1307B0EF2c499aD98a8ce58e58"),
			"USDC": common.HexToAddress("0x0b2C639c533813f4Aa9D7837CAf62653d097Ff85"),
		},
	},

	"base": {
		ChainID: ChainIDBase, Name: "Base", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			"aerodrome":            {Name: "Aerodrome", Router: common.HexToAddress("0xcF77a3Ba9A5CA399B7c97c74d54e5b1Beb874E43"), Factory: common.HexToAddress("0x420DD381b31aEf6683db6B902084cB0FFECe40Da"), Type: "solidly", Fee: 30},
			"uniswap_v3":           {Name: "Uniswap V3", Router: common.HexToAddress("0x2626664c2603336E57B271c5C0b26F421741e481"), Factory: common.HexToAddress("0x33128a8fC17869897dcE68Ed026d694621f6FDfD"), Quoter: common.HexToAddress("0x3d4e44Eb1374240CE5F1B871ab261CD16335B76a"), Type: "v3"},
			"uniswap_v2":           {Name: "Uniswap V2", Router: common.HexToAddress("0x4752ba5dbc23f44d87826276bf6fd6b1c372ad24"), Factory: common.HexToAddress("0x8909dc15e40173ff4699343b6eb8132c65e18ec6"), Type: "v2", Fee: 30},
			"sushiswap":            {Name: "SushiSwap", Router: common.HexToAddress("0x6BDED42c6DA8FBf0d2bA55B2fa120C5e0c8D7891"), Factory: common.HexToAddress("0x71524B4f93c58fcbF659783284e38825f0622859"), Type: "v2", Fee: 30},
			"baseswap":             {Name: "BaseSwap", Router: common.HexToAddress("0x327Df1E6de05895d2ab08513aaDD9313Fe505d86"), Factory: common.HexToAddress("0xFDa619b6d20975be80A10332cD39b9a4b0FAa8BB"), Type: "v2", Fee: 25},
			"swapbased":            {Name: "SwapBased", Router: common.HexToAddress("0xaaa3b1F1bd7BCc97fD1917c18ADE665C5D31F066"), Factory: common.HexToAddress("0x04C9f118d21e8B767D2e50C946f0cC9F6C367300"), Type: "v2", Fee: 30},
			"pancakeswap_v3":       {Name: "PancakeSwap V3", Router: common.HexToAddress("0x1b81D678ffb9C0263b24A97847620C99d213eB14"), Factory: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), Quoter: common.HexToAddress("0xB048Bbc1Ee6b733FFfCFb9e9CeF7375518e25997"), Type: "v3", Fee: 0},
			"sushiswap_v3":         {Name: "SushiSwap V3", Router: common.HexToAddress("0xFB7eF66a7e61224DD6FcD0D7d9C3Ae5C8B039571"), Factory: common.HexToAddress("0xc35DADB65012eC5796536bD9864eD8773aBc74C4"), Type: "v3", Fee: 0},
			"aerodrome_slipstream": {Name: "Aerodrome Slipstream", Router: common.HexToAddress("0xBE6D8f0d05cC4BE24d5167a3eF062215bE6D18a5"), Factory: common.HexToAddress("0xeC8E5342B19977B4eF8892e02D8DAEcfa1315831"), Quoter: common.HexToAddress("0x254cF9E1E6e233aa1AC962CB9B05b2cfeAaE15b0"), Type: "v3", Fee: 0}, // Slipstream QuoterV2
		},
		StableCoins: map[string]common.Address{
			"USDC":  common.HexToAddress("0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"),
			"USDbC": common.HexToAddress("0xd9aAEc86B65D86f6A7B5B1b0c42FFA531710b6CA"),
			"DAI":   common.HexToAddress("0x50c5725949A6F0c72E6C4a641F24049A917DB0Cb"),
		},
	},

	"blast": {
		ChainID: ChainIDBlast, Name: "Blast", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0x4300000000000000000000000000000000000004"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			"thruster_v2": {Name: "Thruster V2", Router: common.HexToAddress("0x98994a9A7a2570367554589189dC9772241650f6"), Factory: common.HexToAddress("0xb4A7D971D0ADea1c73198C97d7ab3f9CE4aaFA13"), Type: "v2", Fee: 30},
			"bladeswap":   {Name: "BladeSwap", Router: common.HexToAddress("0xE8F4229e625BCC2a12b17fce0d5E8E0a73e3e9e7"), Factory: common.HexToAddress("0x5C346464d33F90bABaf70dB6388507CC889C1070"), Type: "v2", Fee: 30},
			"uniswap_v3":  {Name: "Uniswap V3", Router: common.HexToAddress("0x549FEB8c9bd4c12Ad2AB27022dA12492aC452B66"), Factory: common.HexToAddress("0x792edAdE80af5fC680d96a2eD80A44247D2Cf6Fd"), Quoter: common.HexToAddress("0x6Cdcd65e03c1CEc3730AeeCd45bc140D57A25C77"), Type: "v3"},
			"uniswap_v2":  {Name: "Uniswap V2", Router: common.HexToAddress("0xBB66Eb1c5e875933D44DAe661dbD80e5D9B03035"), Factory: common.HexToAddress("0x5C346464d33F90bABaf70dB6388507CC889C1070"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDB": common.HexToAddress("0x4300000000000000000000000000000000000003"),
		},
	},

	"mantle": {
		ChainID: ChainIDMantle, Name: "Mantle", NativeCurrency: "MNT",
		WrappedNative: common.HexToAddress("0x78c1b0C915c4FAA5FffA6CAbf0219DA63d7f4cb8"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			"fusionx_v2":   {Name: "FusionX V2", Router: common.HexToAddress("0x1116898DdA4015eD8dDefb84b6e8Bc24528Af2d8"), Factory: common.HexToAddress("0xE5020961fA51ffd3662CDf307dEf18F9a87Cce7c"), Type: "v2", Fee: 30},
			"agni":         {Name: "Agni Finance", Router: common.HexToAddress("0x319B69888b0d11cEC22B31A994b00F893B0c41aa"), Factory: common.HexToAddress("0x25780dc8Fc3cfBD75F33bFDAB65e969b603b2035"), Quoter: common.HexToAddress("0x8Aabd2a3E0b00C09e7B2610b26E5FB26e6ea6b99"), Type: "v3"},
			"merchant_moe": {Name: "Merchant Moe", Router: common.HexToAddress("0xeaEE7EE68874218c3558b40063c42B82D3E7232a"), Factory: common.HexToAddress("0x5bEf015CA9424A7C07B68490616a4C1F094BEdEc"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0x09Bc4E0D10E52d01dA4EC1b4bA69DE6FfC9808e1"),
			"USDT": common.HexToAddress("0x201EBa5CC46D216Ce6DC03F6a759e8E766e956aE"),
		},
	},

	// OP STACK CHAINS (all use WETH 0x4200...0006)

	"mode": {
		ChainID: ChainIDMode, Name: "Mode", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			"kim": {Name: "Kim DEX", Router: common.HexToAddress("0x5D61c537D706fb0C9a19D5dCBc7FfB07e09dB5D3"), Factory: common.HexToAddress("0xC33Ce0058004d44E7e1F366E5797A578fDF38584"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0xd988097fb8612cc24eeC14542bC03424c656005f"),
		},
	},

	"zora": {
		ChainID: ChainIDZora, Name: "Zora", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			"uniswap_v3": {Name: "Uniswap V3", Router: common.HexToAddress("0x7De04c96BE5159c3b5CeffC82aa176dc81281557"), Factory: common.HexToAddress("0x7145F8aeef1f6510E92164038E1B6F8cB2c42Cbb"), Quoter: common.HexToAddress("0x11867e1b3348F3ce4FcC170BC5af3d23E07E64Df"), Type: "v3"},
		},
		StableCoins: map[string]common.Address{},
	},

	"fraxtal": {
		ChainID: ChainIDFraxtal, Name: "Fraxtal", NativeCurrency: "frxETH",
		WrappedNative: common.HexToAddress("0xFC00000000000000000000000000000000000006"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{},
		StableCoins: map[string]common.Address{
			"FRAX": common.HexToAddress("0xFc00000000000000000000000000000000000001"),
		},
	},

	"ink": {
		ChainID: ChainIDInk, Name: "Ink", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"lisk": {
		ChainID: ChainIDLisk, Name: "Lisk", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"soneium": {
		ChainID: ChainIDSoneium, Name: "Soneium", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"worldchain": {
		ChainID: ChainIDWorldchain, Name: "World Chain", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			"uniswap_v2": {Name: "Uniswap V2", Router: common.HexToAddress("0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D"), Factory: common.HexToAddress("0x5C69bEe701ef814a2B6a3EDD4B1652CB9cc5aA6f"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{},
	},

	"unichain": {
		ChainID: ChainIDUnichain, Name: "Unichain", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 1 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"cyber": {
		ChainID: ChainIDCyber, Name: "Cyber", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"redstone": {
		ChainID: ChainIDRedstone, Name: "Redstone", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	// ZK ROLLUPS

	"zksync": {
		ChainID: ChainIDZkSync, Name: "zkSync Era", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0x5AEa5775959fBC2557Cc8789bC1bf90A239D9a91"),
		Multicall3:    common.HexToAddress("0xF9cda624FBC7e059355ce98a31693d299FACd963"),
		BlockTime:     1 * time.Second,
		DEXes: map[string]DEXConfig{
			// SyncSwap uses PoolMaster pattern — not compatible with V2 enumeration, excluded
			"muteio":  {Name: "Mute.io", Router: common.HexToAddress("0x8B791913eB07C32779a16750e3868aA8495F5964"), Factory: common.HexToAddress("0x40be1cBa6C5B47cDF9da7f963B6F761F4C60627D"), Type: "v2", Fee: 30},
			"spacefi": {Name: "SpaceFi", Router: common.HexToAddress("0xbE7D1FD1f6748bbDefC4fbaCafBb11C6Fc506d1d"), Factory: common.HexToAddress("0x0700Fb51560CfC8F896B2c812499D17c5B0bF6A7"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0x3355df6D4c9C3035724Fd0e3914dE96A5a83aaf4"),
			"USDT": common.HexToAddress("0x493257fD37EDB34451f62EDf8D2a0C418852bA4C"),
		},
	},

	"linea": {
		ChainID: ChainIDLinea, Name: "Linea", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0xe5D7C2a44FfDDf6b295A15c148167daaAf5Cf34f"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes: map[string]DEXConfig{
			// SyncSwap uses PoolMaster pattern — not compatible with V2 enumeration, excluded
			"nile":  {Name: "Nile", Router: common.HexToAddress("0xAAA45c8F5ef92a000a121d102F4e89278a711Faa"), Factory: common.HexToAddress("0xAAA16c016BF556fcD620328f0759252E29b1AB57"), Type: "v2", Fee: 30},
			"lynex": {Name: "Lynex", Router: common.HexToAddress("0x610D2f07b7EdC67565160F587F37636194C34E74"), Factory: common.HexToAddress("0xBc7695Fd00E3b32D08124b7a4287493aEE99f9ee"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0x176211869cA2b568f2A7D4EE941E073a821EE1ff"),
			"USDT": common.HexToAddress("0xA219439258ca9da29E9Cc4cE5596924745e12B93"),
		},
	},

	"scroll": {
		ChainID: ChainIDScroll, Name: "Scroll", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0x5300000000000000000000000000000000000004"),
		Multicall3:    multicall3Universal, BlockTime: 3 * time.Second,
		DEXes: map[string]DEXConfig{
			// SyncSwap uses PoolMaster pattern — not compatible with V2 enumeration, excluded
			"spacefi": {Name: "SpaceFi", Router: common.HexToAddress("0x18b71386418A9FCa5Ae7165E31c385a5130011b6"), Factory: common.HexToAddress("0x6cC370Ed99f1C11e7AC439F845d0BA6aed55cf50"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0x06eFdBFf2a14a7c8E15944D1F4A48F9F95F663A4"),
			"USDT": common.HexToAddress("0xf55BEC9cafDbE8730f096Aa55dad6D22d44099Df"),
		},
	},

	"polygon_zkevm": {
		ChainID: ChainIDPolygonZkEVM, Name: "Polygon zkEVM", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0x4F9A0e7FD2Bf6067db6994CF12E4495Df938E6e9"),
		Multicall3:    multicall3Universal, BlockTime: 3 * time.Second,
		DEXes: map[string]DEXConfig{
			"quickswap_v3":   {Name: "QuickSwap V3", Router: common.HexToAddress("0xF6Ad3CcF71Abb3E12beCFb7142FDcfb0Dac2F08A"), Factory: common.HexToAddress("0x4B9f4d2435Ef65559567e5DbFC1BbB37abC43B57"), Type: "v3"},
			"pancakeswap_v3": {Name: "PancakeSwap V3", Router: common.HexToAddress("0x678Aa4e4fD2a63f84b44f2f0F2fd2D2B55802118"), Factory: common.HexToAddress("0x0BFbCF9fa4f9C56B0F40a671Ad40E0805A091865"), Type: "v3"},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0xA8CE8aee21bC2A48a5EF670afCc9274C7bbbC035"),
			"USDT": common.HexToAddress("0x1E4a5963aBFD975d8c9021ce480b42188849D41d"),
		},
	},

	"abstract": {
		ChainID: ChainIDAbstract, Name: "Abstract", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0x3439153EB7AF838Ad19d56e1571FBd09333C2809"),
		Multicall3:    multicall3Universal, BlockTime: 1 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"immutable_zkevm": {
		ChainID: ChainIDImmutableZkEVM, Name: "Immutable zkEVM", NativeCurrency: "IMX",
		WrappedNative: common.HexToAddress("0x3A0C2Ba54D6CBd3121F01b96dFd20e99D1696C9D"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"morph": {
		ChainID: ChainIDMorph, Name: "Morph", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0x5300000000000000000000000000000000000011"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	// OTHER L2/L3

	"gravity": {
		ChainID: ChainIDGravity, Name: "Gravity", NativeCurrency: "G",
		WrappedNative: common.HexToAddress("0xBB859E225ac8Fb6BE1C7e38D87b767e95Fef0EbD"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"hemi": {
		ChainID: ChainIDHemi, Name: "Hemi", NativeCurrency: "ETH",
		WrappedNative: common.HexToAddress("0x4200000000000000000000000000000000000006"),
		Multicall3:    multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"xai": {
		ChainID: ChainIDXai, Name: "Xai", NativeCurrency: "XAI",
		WrappedNative: common.HexToAddress("0x3fB787101DC6Be47cfe18aeEe15404dcC842e6AF"),
		Multicall3:    multicall3Universal, BlockTime: 250 * time.Millisecond,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"b3": {
		ChainID: ChainIDB3, Name: "B3", NativeCurrency: "ETH",
		WrappedNative: opStackWETH, Multicall3: multicall3Universal, BlockTime: 2 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},

	"sei": {
		ChainID: ChainIDSei, Name: "Sei", NativeCurrency: "SEI",
		WrappedNative: common.HexToAddress("0xE30feDd158A2e3b13e9badaeABaFc5516e95e8C7"),
		Multicall3:    multicall3Universal, BlockTime: 400 * time.Millisecond,
		DEXes: map[string]DEXConfig{
			"dragonswap": {Name: "DragonSwap", Router: common.HexToAddress("0xa4cF2aFD3B165975afffBf7e487CDd40C894Ab6B"), Factory: common.HexToAddress("0x17Fb71cBA4E2d808b1096e431c8a1cBcAF78f620"), Type: "v2", Fee: 30},
		},
		StableCoins: map[string]common.Address{
			"USDC": common.HexToAddress("0x3894085Ef7Ff0f0aeDf52E2A2704928d1Ec074F1"),
			"USDT": common.HexToAddress("0xB75D0B03c06A926e488e2659DF1A861F860bD3d1"),
		},
	},

	"peaq": {
		ChainID: ChainIDPeaq, Name: "Peaq", NativeCurrency: "PEAQ",
		WrappedNative: common.HexToAddress("0x0000000000000000000000000000000000000000"),
		Multicall3:    multicall3Universal, BlockTime: 12 * time.Second,
		DEXes:       map[string]DEXConfig{},
		StableCoins: map[string]common.Address{},
	},
}

// GetChainInfo returns chain info by name, or nil if not found.
func GetChainInfo(chainName string) *ChainInfo {
	info, ok := ChainRegistry[chainName]
	if !ok {
		return nil
	}
	return &info
}

// GetAllChainNames returns all registered chain names.
func GetAllChainNames() []string {
	names := make([]string, 0, len(ChainRegistry))
	for name := range ChainRegistry {
		names = append(names, name)
	}
	return names
}

// GetChainsWithDEXes returns chain names that have at least one DEX configured.
func GetChainsWithDEXes() []string {
	names := make([]string, 0)
	for name, info := range ChainRegistry {
		if len(info.DEXes) > 0 {
			names = append(names, name)
		}
	}
	return names
}

// GetChainIDByName returns the chain ID for a chain name, or 0 if not found.
func GetChainIDByName(chainName string) int64 {
	if info, ok := ChainRegistry[chainName]; ok {
		return info.ChainID
	}
	return 0
}

// GetDEXConfigsByName returns DEX configs for a chain name.
func GetDEXConfigsByName(chainName string) map[string]DEXConfig {
	if info, ok := ChainRegistry[chainName]; ok {
		return info.DEXes
	}
	return nil
}

// GetWrappedNativeByName returns wrapped native token for a chain name.
func GetWrappedNativeByName(chainName string) common.Address {
	if info, ok := ChainRegistry[chainName]; ok {
		return info.WrappedNative
	}
	return common.Address{}
}

// GetStableCoinsByName returns stable coin addresses for a chain name.
func GetStableCoinsByName(chainName string) map[string]common.Address {
	if info, ok := ChainRegistry[chainName]; ok {
		return info.StableCoins
	}
	return nil
}
