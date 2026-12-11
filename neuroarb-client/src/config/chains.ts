import type { Chain } from '../types/models';

export type ChainCategory = 'non_evm' | 'major_l1' | 'optimistic_rollups' | 'op_stack' | 'zk_rollups' | 'other_l2';

export interface ChainConfig {
  id: Chain;
  name: string;
  symbol: string;
  icon: string;
  nativeToken: string;
  explorer: string;
  color: string;
  glowClass: string;
  category: ChainCategory;
  dexCount: number;
  chainId?: number;
}

export const chainCategoryLabels: Record<ChainCategory, string> = {
  non_evm: 'Non-EVM',
  major_l1: 'Major L1',
  optimistic_rollups: 'Optimistic Rollups',
  op_stack: 'OP Stack L2',
  zk_rollups: 'ZK Rollups',
  other_l2: 'Other L2/L3',
};

export const chains: Record<string, ChainConfig> = {
  // Non-EVM
  ton: {
    id: 'ton',
    name: 'TON',
    symbol: 'TON',
    icon: '/chains/ton.svg',
    nativeToken: 'TON',
    explorer: 'https://tonscan.org',
    color: '#0088CC',
    glowClass: 'shadow-[0_0_10px_rgba(0,136,204,0.5)]',
    category: 'non_evm',
    dexCount: 2,
  },
  solana: {
    id: 'solana',
    name: 'Solana',
    symbol: 'SOL',
    icon: '/chains/solana.svg',
    nativeToken: 'SOL',
    explorer: 'https://solscan.io',
    color: '#9945FF',
    glowClass: 'shadow-[0_0_10px_rgba(153,69,255,0.5)]',
    category: 'non_evm',
    dexCount: 2,
  },

  // Tier 1 — Major L1
  ethereum: {
    id: 'ethereum',
    name: 'Ethereum',
    symbol: 'ETH',
    icon: '/chains/ethereum.svg',
    nativeToken: 'ETH',
    explorer: 'https://etherscan.io',
    color: '#627EEA',
    glowClass: 'shadow-[0_0_10px_rgba(98,126,234,0.5)]',
    category: 'major_l1',
    dexCount: 5,
    chainId: 1,
  },
  bsc: {
    id: 'bsc',
    name: 'BNB Chain',
    symbol: 'BNB',
    icon: '/chains/bsc.svg',
    nativeToken: 'BNB',
    explorer: 'https://bscscan.com',
    color: '#F0B90B',
    glowClass: 'shadow-[0_0_10px_rgba(240,185,11,0.5)]',
    category: 'major_l1',
    dexCount: 9,
    chainId: 56,
  },
  polygon: {
    id: 'polygon',
    name: 'Polygon',
    symbol: 'MATIC',
    icon: '/chains/polygon.svg',
    nativeToken: 'MATIC',
    explorer: 'https://polygonscan.com',
    color: '#8247E5',
    glowClass: 'shadow-[0_0_10px_rgba(130,71,229,0.5)]',
    category: 'major_l1',
    dexCount: 6,
    chainId: 137,
  },
  avalanche: {
    id: 'avalanche',
    name: 'Avalanche',
    symbol: 'AVAX',
    icon: '/chains/avalanche.svg',
    nativeToken: 'AVAX',
    explorer: 'https://snowtrace.io',
    color: '#E84142',
    glowClass: 'shadow-[0_0_10px_rgba(232,65,66,0.5)]',
    category: 'major_l1',
    dexCount: 6,
    chainId: 43114,
  },
  fantom: {
    id: 'fantom',
    name: 'Fantom',
    symbol: 'FTM',
    icon: '/chains/fantom.svg',
    nativeToken: 'FTM',
    explorer: 'https://ftmscan.com',
    color: '#1969FF',
    glowClass: 'shadow-[0_0_10px_rgba(25,105,255,0.5)]',
    category: 'major_l1',
    dexCount: 5,
    chainId: 250,
  },
  sonic: {
    id: 'sonic',
    name: 'Sonic',
    symbol: 'S',
    icon: '/chains/sonic.svg',
    nativeToken: 'S',
    explorer: 'https://sonicscan.org',
    color: '#5B68DF',
    glowClass: 'shadow-[0_0_10px_rgba(91,104,223,0.5)]',
    category: 'major_l1',
    dexCount: 1,
    chainId: 146,
  },
  gnosis: {
    id: 'gnosis',
    name: 'Gnosis',
    symbol: 'xDAI',
    icon: '/chains/gnosis.svg',
    nativeToken: 'xDAI',
    explorer: 'https://gnosisscan.io',
    color: '#04795B',
    glowClass: 'shadow-[0_0_10px_rgba(4,121,91,0.5)]',
    category: 'major_l1',
    dexCount: 3,
    chainId: 100,
  },
  celo: {
    id: 'celo',
    name: 'Celo',
    symbol: 'CELO',
    icon: '/chains/celo.svg',
    nativeToken: 'CELO',
    explorer: 'https://celoscan.io',
    color: '#FCFF52',
    glowClass: 'shadow-[0_0_10px_rgba(252,255,82,0.5)]',
    category: 'major_l1',
    dexCount: 3,
    chainId: 42220,
  },
  flare: {
    id: 'flare',
    name: 'Flare',
    symbol: 'FLR',
    icon: '/chains/flare.svg',
    nativeToken: 'FLR',
    explorer: 'https://flarescan.com',
    color: '#E42058',
    glowClass: 'shadow-[0_0_10px_rgba(228,32,88,0.5)]',
    category: 'major_l1',
    dexCount: 2,
    chainId: 14,
  },
  kaia: {
    id: 'kaia',
    name: 'Kaia',
    symbol: 'KLAY',
    icon: '/chains/kaia.svg',
    nativeToken: 'KLAY',
    explorer: 'https://kaiascan.io',
    color: '#4F473B',
    glowClass: 'shadow-[0_0_10px_rgba(79,71,59,0.5)]',
    category: 'major_l1',
    dexCount: 1,
    chainId: 8217,
  },

  // Tier 2 — Optimistic Rollups
  arbitrum: {
    id: 'arbitrum',
    name: 'Arbitrum One',
    symbol: 'ARB',
    icon: '/chains/arbitrum.svg',
    nativeToken: 'ETH',
    explorer: 'https://arbiscan.io',
    color: '#28A0F0',
    glowClass: 'shadow-[0_0_10px_rgba(40,160,240,0.5)]',
    category: 'optimistic_rollups',
    dexCount: 7,
    chainId: 42161,
  },
  arbitrum_nova: {
    id: 'arbitrum_nova',
    name: 'Arbitrum Nova',
    symbol: 'ARB',
    icon: '/chains/arbitrum.svg',
    nativeToken: 'ETH',
    explorer: 'https://nova.arbiscan.io',
    color: '#E27625',
    glowClass: 'shadow-[0_0_10px_rgba(226,118,37,0.5)]',
    category: 'optimistic_rollups',
    dexCount: 1,
    chainId: 42170,
  },
  optimism: {
    id: 'optimism',
    name: 'Optimism',
    symbol: 'OP',
    icon: '/chains/optimism.svg',
    nativeToken: 'ETH',
    explorer: 'https://optimistic.etherscan.io',
    color: '#FF0420',
    glowClass: 'shadow-[0_0_10px_rgba(255,4,32,0.5)]',
    category: 'optimistic_rollups',
    dexCount: 4,
    chainId: 10,
  },
  base: {
    id: 'base',
    name: 'Base',
    symbol: 'BASE',
    icon: '/chains/base.svg',
    nativeToken: 'ETH',
    explorer: 'https://basescan.org',
    color: '#0052FF',
    glowClass: 'shadow-[0_0_10px_rgba(0,82,255,0.5)]',
    category: 'optimistic_rollups',
    dexCount: 6,
    chainId: 8453,
  },
  blast: {
    id: 'blast',
    name: 'Blast',
    symbol: 'BLAST',
    icon: '/chains/blast.svg',
    nativeToken: 'ETH',
    explorer: 'https://blastscan.io',
    color: '#FCFC03',
    glowClass: 'shadow-[0_0_10px_rgba(252,252,3,0.5)]',
    category: 'optimistic_rollups',
    dexCount: 4,
    chainId: 81457,
  },
  mantle: {
    id: 'mantle',
    name: 'Mantle',
    symbol: 'MNT',
    icon: '/chains/mantle.svg',
    nativeToken: 'MNT',
    explorer: 'https://mantlescan.xyz',
    color: '#000000',
    glowClass: 'shadow-[0_0_10px_rgba(0,0,0,0.5)]',
    category: 'optimistic_rollups',
    dexCount: 3,
    chainId: 5000,
  },

  // Tier 3 — OP Stack
  mode: {
    id: 'mode',
    name: 'Mode',
    symbol: 'MODE',
    icon: '/chains/mode.svg',
    nativeToken: 'ETH',
    explorer: 'https://modescan.io',
    color: '#DFFE00',
    glowClass: 'shadow-[0_0_10px_rgba(223,254,0,0.5)]',
    category: 'op_stack',
    dexCount: 1,
    chainId: 34443,
  },
  zora: {
    id: 'zora',
    name: 'Zora',
    symbol: 'ZORA',
    icon: '/chains/zora.svg',
    nativeToken: 'ETH',
    explorer: 'https://zorascan.xyz',
    color: '#5B5BD6',
    glowClass: 'shadow-[0_0_10px_rgba(91,91,214,0.5)]',
    category: 'op_stack',
    dexCount: 1,
    chainId: 7777777,
  },
  worldchain: {
    id: 'worldchain',
    name: 'World Chain',
    symbol: 'WLD',
    icon: '/chains/worldchain.svg',
    nativeToken: 'ETH',
    explorer: 'https://worldscan.org',
    color: '#000000',
    glowClass: 'shadow-[0_0_10px_rgba(50,50,50,0.5)]',
    category: 'op_stack',
    dexCount: 1,
    chainId: 480,
  },
  fraxtal: {
    id: 'fraxtal',
    name: 'Fraxtal',
    symbol: 'FRAX',
    icon: '/chains/fraxtal.svg',
    nativeToken: 'frxETH',
    explorer: 'https://fraxscan.com',
    color: '#000000',
    glowClass: 'shadow-[0_0_10px_rgba(50,50,50,0.5)]',
    category: 'op_stack',
    dexCount: 0,
    chainId: 252,
  },
  ink: {
    id: 'ink',
    name: 'Ink',
    symbol: 'INK',
    icon: '/chains/ink.svg',
    nativeToken: 'ETH',
    explorer: 'https://inkscan.xyz',
    color: '#7B61FF',
    glowClass: 'shadow-[0_0_10px_rgba(123,97,255,0.5)]',
    category: 'op_stack',
    dexCount: 0,
    chainId: 57073,
  },
  lisk: {
    id: 'lisk',
    name: 'Lisk',
    symbol: 'LSK',
    icon: '/chains/lisk.svg',
    nativeToken: 'ETH',
    explorer: 'https://liskscan.com',
    color: '#0D47A1',
    glowClass: 'shadow-[0_0_10px_rgba(13,71,161,0.5)]',
    category: 'op_stack',
    dexCount: 0,
    chainId: 1135,
  },
  soneium: {
    id: 'soneium',
    name: 'Soneium',
    symbol: 'SON',
    icon: '/chains/soneium.svg',
    nativeToken: 'ETH',
    explorer: 'https://soneiumscan.org',
    color: '#1A1A2E',
    glowClass: 'shadow-[0_0_10px_rgba(26,26,46,0.5)]',
    category: 'op_stack',
    dexCount: 0,
    chainId: 1868,
  },
  unichain: {
    id: 'unichain',
    name: 'Unichain',
    symbol: 'UNI',
    icon: '/chains/unichain.svg',
    nativeToken: 'ETH',
    explorer: 'https://uniscan.xyz',
    color: '#FF007A',
    glowClass: 'shadow-[0_0_10px_rgba(255,0,122,0.5)]',
    category: 'op_stack',
    dexCount: 0,
    chainId: 130,
  },
  cyber: {
    id: 'cyber',
    name: 'Cyber',
    symbol: 'CYBER',
    icon: '/chains/cyber.svg',
    nativeToken: 'ETH',
    explorer: 'https://cyberscan.co',
    color: '#5D5FEF',
    glowClass: 'shadow-[0_0_10px_rgba(93,95,239,0.5)]',
    category: 'op_stack',
    dexCount: 0,
    chainId: 7560,
  },
  redstone: {
    id: 'redstone',
    name: 'Redstone',
    symbol: 'RED',
    icon: '/chains/redstone.svg',
    nativeToken: 'ETH',
    explorer: 'https://redstonescan.io',
    color: '#FF4500',
    glowClass: 'shadow-[0_0_10px_rgba(255,69,0,0.5)]',
    category: 'op_stack',
    dexCount: 0,
    chainId: 690,
  },

  // Tier 4 — ZK Rollups
  zksync: {
    id: 'zksync',
    name: 'zkSync Era',
    symbol: 'ZK',
    icon: '/chains/zksync.svg',
    nativeToken: 'ETH',
    explorer: 'https://era.zksync.network',
    color: '#8C8DFC',
    glowClass: 'shadow-[0_0_10px_rgba(140,141,252,0.5)]',
    category: 'zk_rollups',
    dexCount: 3,
    chainId: 324,
  },
  linea: {
    id: 'linea',
    name: 'Linea',
    symbol: 'LINEA',
    icon: '/chains/linea.svg',
    nativeToken: 'ETH',
    explorer: 'https://lineascan.build',
    color: '#121212',
    glowClass: 'shadow-[0_0_10px_rgba(18,18,18,0.5)]',
    category: 'zk_rollups',
    dexCount: 3,
    chainId: 59144,
  },
  scroll: {
    id: 'scroll',
    name: 'Scroll',
    symbol: 'SCROLL',
    icon: '/chains/scroll.svg',
    nativeToken: 'ETH',
    explorer: 'https://scrollscan.com',
    color: '#FFEEDA',
    glowClass: 'shadow-[0_0_10px_rgba(255,238,218,0.5)]',
    category: 'zk_rollups',
    dexCount: 2,
    chainId: 534352,
  },
  polygon_zkevm: {
    id: 'polygon_zkevm',
    name: 'Polygon zkEVM',
    symbol: 'MATIC',
    icon: '/chains/polygon.svg',
    nativeToken: 'ETH',
    explorer: 'https://zkevm.polygonscan.com',
    color: '#7B3FE4',
    glowClass: 'shadow-[0_0_10px_rgba(123,63,228,0.5)]',
    category: 'zk_rollups',
    dexCount: 2,
    chainId: 1101,
  },
  abstract: {
    id: 'abstract',
    name: 'Abstract',
    symbol: 'ABS',
    icon: '/chains/abstract.svg',
    nativeToken: 'ETH',
    explorer: 'https://abscan.org',
    color: '#00D395',
    glowClass: 'shadow-[0_0_10px_rgba(0,211,149,0.5)]',
    category: 'zk_rollups',
    dexCount: 0,
    chainId: 2741,
  },
  immutable_zkevm: {
    id: 'immutable_zkevm',
    name: 'Immutable zkEVM',
    symbol: 'IMX',
    icon: '/chains/immutable.svg',
    nativeToken: 'IMX',
    explorer: 'https://explorer.immutable.com',
    color: '#00BFFF',
    glowClass: 'shadow-[0_0_10px_rgba(0,191,255,0.5)]',
    category: 'zk_rollups',
    dexCount: 0,
    chainId: 13371,
  },
  morph: {
    id: 'morph',
    name: 'Morph',
    symbol: 'MORPH',
    icon: '/chains/morph.svg',
    nativeToken: 'ETH',
    explorer: 'https://morphscan.io',
    color: '#2D8C3C',
    glowClass: 'shadow-[0_0_10px_rgba(45,140,60,0.5)]',
    category: 'zk_rollups',
    dexCount: 0,
    chainId: 2818,
  },

  // Tier 5 — Other L2/L3
  gravity: {
    id: 'gravity',
    name: 'Gravity',
    symbol: 'G',
    icon: '/chains/gravity.svg',
    nativeToken: 'G',
    explorer: 'https://gravityscan.io',
    color: '#6366F1',
    glowClass: 'shadow-[0_0_10px_rgba(99,102,241,0.5)]',
    category: 'other_l2',
    dexCount: 0,
    chainId: 1625,
  },
  hemi: {
    id: 'hemi',
    name: 'Hemi',
    symbol: 'HEMI',
    icon: '/chains/hemi.svg',
    nativeToken: 'ETH',
    explorer: 'https://hemiscan.io',
    color: '#FF6B35',
    glowClass: 'shadow-[0_0_10px_rgba(255,107,53,0.5)]',
    category: 'other_l2',
    dexCount: 0,
    chainId: 43111,
  },
  xai: {
    id: 'xai',
    name: 'Xai',
    symbol: 'XAI',
    icon: '/chains/xai.svg',
    nativeToken: 'XAI',
    explorer: 'https://xaiscan.io',
    color: '#F5274E',
    glowClass: 'shadow-[0_0_10px_rgba(245,39,78,0.5)]',
    category: 'other_l2',
    dexCount: 0,
    chainId: 660279,
  },
  b3: {
    id: 'b3',
    name: 'B3',
    symbol: 'B3',
    icon: '/chains/b3.svg',
    nativeToken: 'ETH',
    explorer: 'https://b3scan.io',
    color: '#1E40AF',
    glowClass: 'shadow-[0_0_10px_rgba(30,64,175,0.5)]',
    category: 'other_l2',
    dexCount: 0,
    chainId: 8333,
  },
  sei: {
    id: 'sei',
    name: 'Sei',
    symbol: 'SEI',
    icon: '/chains/sei.svg',
    nativeToken: 'SEI',
    explorer: 'https://seitrace.com',
    color: '#9B1C2E',
    glowClass: 'shadow-[0_0_10px_rgba(155,28,46,0.5)]',
    category: 'other_l2',
    dexCount: 1,
    chainId: 1329,
  },
  peaq: {
    id: 'peaq',
    name: 'Peaq',
    symbol: 'PEAQ',
    icon: '/chains/peaq.svg',
    nativeToken: 'PEAQ',
    explorer: 'https://peaqscan.io',
    color: '#00C896',
    glowClass: 'shadow-[0_0_10px_rgba(0,200,150,0.5)]',
    category: 'other_l2',
    dexCount: 0,
    chainId: 3338,
  },
};

export const getChainConfig = (chainId: string): ChainConfig | undefined => {
  return chains[chainId];
};

export const getExplorerTxUrl = (chainId: string, txHash: string): string => {
  const chain = chains[chainId];
  if (!chain) return '#';
  if (chainId === 'solana') {
    return `${chain.explorer}/tx/${txHash}`;
  }
  if (chainId === 'ton') {
    return `${chain.explorer}/transaction/${txHash}`;
  }
  return `${chain.explorer}/tx/${txHash}`;
};

export const getExplorerAddressUrl = (chainId: string, address: string): string => {
  const chain = chains[chainId];
  if (!chain) return '#';
  if (chainId === 'solana') {
    return `${chain.explorer}/account/${address}`;
  }
  if (chainId === 'ton') {
    return `${chain.explorer}/address/${address}`;
  }
  return `${chain.explorer}/address/${address}`;
};

// Get list of all supported chains
export const getAllChains = (): string[] => Object.keys(chains);

// Get list of all supported chains as typed Chain array
export const getSupportedChains = (): Chain[] =>
  Object.keys(chains) as Chain[];

// Get chains grouped by category
export const getChainsByCategory = (): Record<ChainCategory, ChainConfig[]> => {
  const grouped: Record<ChainCategory, ChainConfig[]> = {
    non_evm: [],
    major_l1: [],
    optimistic_rollups: [],
    op_stack: [],
    zk_rollups: [],
    other_l2: [],
  };

  for (const chain of Object.values(chains)) {
    grouped[chain.category].push(chain);
  }

  return grouped;
};

// Get chains with at least one DEX (active for arbitrage)
export const getChainsWithDEXes = (): ChainConfig[] =>
  Object.values(chains).filter(c => c.dexCount > 0);
