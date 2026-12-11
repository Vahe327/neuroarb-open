import { format, formatDistanceToNow, parseISO } from 'date-fns';
import Decimal from 'decimal.js';

export function formatCurrency(
  value: number | string,
  options: {
    currency?: string;
    minimumFractionDigits?: number;
    maximumFractionDigits?: number;
    compact?: boolean;
  } = {}
): string {
  const {
    currency = 'USD',
    minimumFractionDigits = 2,
    compact = false,
  } = options;

  let dec: Decimal;
  try {
    dec = new Decimal(value || 0);
  } catch {
    return '$0.00';
  }

  // Auto-scale decimals for small values when not explicitly set
  let maximumFractionDigits = options.maximumFractionDigits;
  if (maximumFractionDigits === undefined) {
    const abs = dec.abs();
    if (abs.isZero()) maximumFractionDigits = 2;
    else if (abs.gte(1)) maximumFractionDigits = 2;
    else if (abs.gte(0.01)) maximumFractionDigits = 4;
    else maximumFractionDigits = 6;
  }

  if (compact && dec.abs().gte(1000)) {
    // For compact notation we need a JS number for Intl, but this is display-only
    const formatter = new Intl.NumberFormat('en-US', {
      style: 'currency',
      currency,
      notation: 'compact',
      maximumFractionDigits: 1,
    });
    return formatter.format(dec.toNumber());
  }

  // Format with Decimal precision: build currency string manually
  // to avoid losing precision through parseFloat
  const isNeg = dec.isNeg();
  const abs = dec.abs();
  const fixed = abs.toFixed(maximumFractionDigits);

  // Pad with trailing zeros if needed
  const parts = fixed.split('.');
  const intPart = parts[0];
  let fracPart = parts[1] || '';
  while (fracPart.length < minimumFractionDigits) {
    fracPart += '0';
  }

  // Add thousands separators
  const intFormatted = intPart.replace(/\B(?=(\d{3})+(?!\d))/g, ',');

  const symbol = currency === 'USD' ? '$' : currency;
  const formatted = fracPart ? `${symbol}${intFormatted}.${fracPart}` : `${symbol}${intFormatted}`;
  return isNeg ? `-${formatted}` : formatted;
}

export function formatNumber(
  value: number | string,
  options: {
    minimumFractionDigits?: number;
    maximumFractionDigits?: number;
    compact?: boolean;
  } = {}
): string {
  const {
    minimumFractionDigits = 0,
    maximumFractionDigits = 6,
    compact = false,
  } = options;

  let dec: Decimal;
  try {
    dec = new Decimal(value || 0);
  } catch {
    return '0';
  }

  if (compact) {
    // For compact notation we need Intl (display-only abbreviation)
    const formatter = new Intl.NumberFormat('en-US', {
      minimumFractionDigits,
      maximumFractionDigits,
      notation: 'compact',
    });
    return formatter.format(dec.toNumber());
  }

  // Format with Decimal precision
  const isNeg = dec.isNeg();
  const abs = dec.abs();
  const fixed = abs.toFixed(maximumFractionDigits);

  const parts = fixed.split('.');
  const intPart = parts[0];
  let fracPart = parts[1] || '';

  // Trim trailing zeros down to minimumFractionDigits
  while (fracPart.length > minimumFractionDigits && fracPart.endsWith('0')) {
    fracPart = fracPart.slice(0, -1);
  }
  // Pad with trailing zeros if needed
  while (fracPart.length < minimumFractionDigits) {
    fracPart += '0';
  }

  // Add thousands separators
  const intFormatted = intPart.replace(/\B(?=(\d{3})+(?!\d))/g, ',');

  const formatted = fracPart ? `${intFormatted}.${fracPart}` : intFormatted;
  return isNeg ? `-${formatted}` : formatted;
}

export function formatPercent(
  value: number | string,
  options: {
    minimumFractionDigits?: number;
    maximumFractionDigits?: number;
    showSign?: boolean;
  } = {}
): string {
  const {
    minimumFractionDigits = 2,
    maximumFractionDigits = 2,
    showSign = false,
  } = options;

  let dec: Decimal;
  try {
    dec = new Decimal(value || 0);
  } catch {
    return '0%';
  }

  const isNeg = dec.isNeg();
  const abs = dec.abs();
  const fixed = abs.toFixed(maximumFractionDigits);

  const parts = fixed.split('.');
  const intPart = parts[0];
  let fracPart = parts[1] || '';

  // Pad with trailing zeros if needed
  while (fracPart.length < minimumFractionDigits) {
    fracPart += '0';
  }

  const numStr = fracPart ? `${intPart}.${fracPart}` : intPart;
  const sign = showSign && !isNeg && !dec.isZero() ? '+' : '';
  const negSign = isNeg ? '-' : '';
  return `${negSign}${sign}${numStr}%`;
}

export function formatTokenAmount(
  value: string | number,
  decimals: number = 18,
  displayDecimals: number = 4
): string {
  try {
    const decimal = new Decimal(value);
    const divisor = new Decimal(10).pow(decimals);
    const result = decimal.div(divisor);
    return result.toFixed(displayDecimals);
  } catch {
    return '0';
  }
}

export function formatDate(date: string | Date, formatStr: string = 'MMM d, yyyy'): string {
  try {
    const parsedDate = typeof date === 'string' ? parseISO(date) : date;
    return format(parsedDate, formatStr);
  } catch {
    return '-';
  }
}

export function formatDateTime(date: string | Date): string {
  return formatDate(date, 'MMM d, yyyy HH:mm');
}

export function formatTime(date: string | Date): string {
  return formatDate(date, 'HH:mm:ss');
}

export function formatTimeAgo(date: string | Date): string {
  try {
    const parsedDate = typeof date === 'string' ? parseISO(date) : date;
    return formatDistanceToNow(parsedDate, { addSuffix: true });
  } catch {
    return '-';
  }
}

export function formatDuration(seconds: number): string {
  if (seconds < 60) return `${seconds}s`;

  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const secs = seconds % 60;

  if (hours > 0) {
    return `${hours}h ${minutes}m`;
  }

  return `${minutes}m ${secs}s`;
}

export function formatDurationMs(ms: number): string {
  if (ms < 1000) return `${ms}ms`;
  return formatDuration(Math.floor(ms / 1000));
}

export function formatAddress(address: string, chars: number = 6): string {
  if (!address || address.length < chars * 2 + 2) return address;
  return `${address.slice(0, chars + 2)}...${address.slice(-chars)}`;
}

// Known token addresses to symbols mapping (multi-chain)
const TOKEN_SYMBOLS: Record<string, string> = {
  // BSC
  '0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c': 'WBNB',
  '0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56': 'BUSD',
  '0x55d398326f99059fF775485246999027B3197955': 'USDT',
  '0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d': 'USDC',
  '0x2170Ed0880ac9A755fd29B2688956BD959F933F8': 'ETH',
  '0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c': 'BTCB',
  '0x0E09FaBB73Bd3Ade0a17ECC321fD13a19e81cE82': 'CAKE',
  '0x1D2F0da169ceB9fC7B3144628dB156f3F6c60dBE': 'XRP',
  '0x3EE2200Efb3400fAbB9AacF31297cBdD1d435D47': 'ADA',
  '0xbA2aE424d960c26247Dd6c32edC70B295c744C43': 'DOGE',
  '0xF8A0BF9cF54Bb92F17374d9e9A321E6a111a51bD': 'LINK',
  '0x4338665CBB7B2485A8855A139b75D5e34AB0DB94': 'LTC',
  '0x7083609fCE4d1d8Dc0C979AAb8c869Ea2C873402': 'DOT',
  '0x1AF3F329e8BE154074D8769D1FFa4eE058B1DBc3': 'DAI',
  '0xBf5140A22578168FD562DCcF235E5D43A02ce9B1': 'UNI',
  '0x947950BcC74888a40Ffa2593C5798F11Fc9124C4': 'SUSHI',
  '0xfb6115445Bff7b52FeB98650C87f44907E58f802': 'AAVE',
  '0xcF6BB5389c92Bdda8a3747Ddb454cB7a64626C63': 'XVS',
  '0x8595F9dA7b868b1822194fAEd312235E43007b49': 'BTT',
  // Arbitrum
  '0x82aF49447D8a07e3bd95BD0d56f35241523fBab1': 'WETH',
  '0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9': 'USDT',
  '0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8': 'USDC.e',
  '0xaf88d065e77c8cC2239327C5EDb3A432268e5831': 'USDC',
  '0xDA10009cBd5D07dd0CeCc66161FC93D7c9000da1': 'DAI',
  '0x2f2a2543B76A4166549F7aaB2e75Bef0aefC5B0f': 'WBTC',
  '0xf97f4df75117a78c1A5a0DBb814Af92458539FB4': 'LINK',
  '0xFa7F8980b0f1E64A2062791cc3b0871572f1F7f0': 'UNI',
  '0x912CE59144191C1204E64559FE8253a0e49E6548': 'ARB',
  '0xfc5A1A6EB076a2C7aD06eD22C90d7E710E35ad0a': 'GMX',
  // Polygon
  '0x0d500B1d8E8eF31E21C99d1Db9A6444d3ADf1270': 'WMATIC',
  '0xc2132D05D31c914a87C6611C10748AEb04B58e8F': 'USDT',
  '0x2791Bca1f2de4661ED88A30C99A7a9449Aa84174': 'USDC.e',
  '0x3c499c542cEF5E3811e1192ce70d8cC03d5c3359': 'USDC',
  '0x7ceB23fD6bC0adD59E62ac25578270cFf1b9f619': 'WETH',
  '0x1BFD67037B42Cf73acF2047067bd4F2C47D9BfD6': 'WBTC',
  '0x53E0bca35eC356BD5ddDFebbD1Fc0fD03FaBad39': 'LINK',
  '0x8f3Cf7ad23Cd3CaDbD9735AFf958023239c6A063': 'DAI',
  // Avalanche
  '0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7': 'WAVAX',
  '0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7': 'USDT',
  '0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E': 'USDC',
  '0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB': 'WETH.e',
  '0x152b9d0FdC40C096DE345fF86170A5B41cEfE5B0': 'BTCB',
  // Base
  '0x4200000000000000000000000000000000000006': 'WETH',
  '0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913': 'USDC',
  '0x50c5725949A6F0c72E6C4a641F24049A917DB0Cb': 'DAI',
  // Optimism
  '0x4200000000000000000000000000000000000042': 'OP',
  '0x94b008aA00579c1307B0EF2c499aD98a8ce58e58': 'USDT',
  '0x7F5c764cBc14f9669B88837ca1490cCa17c31607': 'USDC.e',
  '0x0b2C639c533813f4Aa9D7837CAf62653d097Ff85': 'USDC',
  // Fantom
  '0x21be370D5312f44cB42ce377BC9b8a0cEF1A4C83': 'WFTM',
  '0x049d68029688eAbF473097a2fC38ef61633A3C7A': 'fUSDT',
  '0x04068DA6C83AFCFA0e13ba15A6696662335D5B75': 'USDC',
  // zkSync
  '0x5AEa5775959fBC2557Cc8789bC1bf90A239D9a91': 'WETH',
  '0x493257fD37EDB34451f62EDf8D2a0C418852bA4C': 'USDT',
  '0x3355df6D4c9C3035724Fd0e3914dE96A5a83aaf4': 'USDC',
  // Linea
  '0xe5D7C2a44FfDDf6b295A15c148167daaAf5Cf34f': 'WETH',
  '0xA219439258ca9da29E9Cc4cE5596924745e12B93': 'USDT',
  '0x176211869cA2b568f2A7D4EE941E073a821EE1ff': 'USDC',
  // TON
  'EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c': 'TON',
  'EQBynBO23ywHy_CgarY9NK9FTz0yDsG82PtcbSTQgGoXwiuA': 'jUSDT',
  'EQB-MPwrd1G6WKNkLz_VnV6WqBDd142KMQv-g1O-8QUA3728': 'jUSDC',
  'EQB-MPwrd1G6WKNkLz_VnV6WqBDd_9BAoR8ige0IWuApQg0i': 'jUSDC',
  'EQCxE6mUtQJKFnGfaROTKOt1lZbDiiX1kCixRv7Nw2Id_sDs': 'USDT',
  'EQDQoc5M3Bh8eWFephi9bClhevelbZZvWhkqdo80XuY_0qXv': 'WTON',
  'EQAvlWFDxGF2lXm67y4yzC17wYKD9A0guwPkMs1gOsM__NOT': 'NOT',
  'EQCHXX3W3lu1gHFkcGXVuU1AeRayrAHajgw1GBvE5IxMAJOR': 'MAJOR',
  'EQBLk9dYEwZLMuRLTgsasGqnzCIKg65ypwqZrozIpQ4icle2': 'SCALE',
  'EQD6ixDKV3pegpJu2758s62OrwXk00ml71wn7o5uzHU19BPt': 'DOGS',
  'EQCzR0xHq1aa-gtKdDsZTIYN1L5ASDbnNzSDzBeBzRta9ay6': 'GRAM',
  'EQBhI4NZ7wI257QnPpY6SI9wZmFTX-8nEqyMAvapaynBu8Z5': 'DFC',
  'EQDjlHCmMGzlU04l7Dk2opXmPcOqV05-uXfPcccotmBSCoJW': 'STON',
  'EQCvxJy4eG8hyHBFsZ7DUdtfLLgJKEL6LfC5bUq3s3NE4BtR': 'STON',
  'EQCM3B12QK1e4yZSf8GtBRT0aLMNyEsBc_DhVfRRtOEffLez': 'pTON',
  'EQBpGe02gfS7GRYRfX3WVWbAYQOf7XhemeWQaWya-VX1VdSO': 'HMSTR',
  'EQD0KpcRMh-sKO2z5-vOjgvFjTT58tO-2Nmvxqg5ocFQFtWz': 'PUNK',
  'EQBxVlCHfactHMnPj-yp-5hZkb4r7txhjwx02rNDNlQSTc0g': 'JETTON',
  'EQA2kCVNwVsil2EM2mB0SkXytxCqWFXf9tAemCt4S0f-iGcc': 'RAFF',
  'EQBl3gg6AAh8XH0VJ6fVPb7v6uNr6Fj7bMYhnAW7K0YQ-J68': 'KINGY',
  'EQD-cvR0Nz6XAyRBvbhz-abTrRC6sI5tvHvvpeQraV9UAAD7': 'CATI',
  'EQBX6K9aXVl3nXhf1WifFgP2LgiDvt1Sere-_b2o_cQ_qiGu': 'BOLT',
  'EQBlqsm144Dq6SjbPI4jjZvA1hqTIP3CvHovbIfW_t-SCALE': 'SCALE',
  // Solana (program-derived addresses)
  'So11111111111111111111111111111111111111112': 'SOL',
  'Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB': 'USDT',
  'EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v': 'USDC',
  '7vfCXTUXx5WJV5JADk17DUJ4ksgau7utNKj4b963voxs': 'WETH',
  'mSoLzYCxHdYgdzU16g5QSh3i5K3z3KZK7ytfqcJm7So': 'mSOL',
  'J1toso1uCk3RLmjorhTtrVwY9HJ7X8V9yYac6Y7kGCPn': 'JitoSOL',
  '7dHbWXmci3dT8UFYWYZweBLXgycu7Y3iL6trKn1Y7ARj': 'stSOL',
  '27G8MtK7VtTcCHkpASjSDdkWWYfoqT6ggEuKidVJidD4': 'JLP',
  'CbBTcf3aa2kLZSNqB8EYQDmUq6GRo9JMXZHVM3K2djh5': 'cbBTC',
  'DezXAZ8z7PnrnRJjz3wXBoRgixCa6xjnB7YaB1pPB263': 'BONK',
  'EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm': 'WIF',
  'JUPyiwrYJFskUPiHa7hkeR8VUtAeFoSYbKedZNsDvCN': 'JUP',
  'HZ1JovNiVvGrGNiiYvEozEVgZ58xaU3RKwX8eACQBCt3': 'PYTH',
  'rndrizKT3MK1iimdxRdWabcF7Zg7AR5T4nud4EkHBof': 'RNDR',
  'hntyVP6YFm1Hg25TN9WGLqM12b8TQmcknKrdu1oxWux': 'HNT',
  '4k3Dyjzvzp8eMZWUXbBCjEvwSkkk59S5iCNLY3QrkX6R': 'RAY',
};

// Detect if a string looks like a blockchain address rather than a token symbol
function isAddress(value: string): boolean {
  if (!value) return false;
  // EVM address
  if (value.startsWith('0x') && value.length >= 40) return true;
  // TON address (EQ... or UQ...)
  if ((value.startsWith('EQ') || value.startsWith('UQ')) && value.length >= 40) return true;
  // Solana address (base58, 32-44 chars, no special prefixes)
  if (value.length >= 32 && value.length <= 44 && /^[1-9A-HJ-NP-Za-km-z]+$/.test(value)) return true;
  // Truncated address from backend (e.g. "0xab12cd..." or "EQA2kCVN...")
  if (value.endsWith('...') && value.length >= 8) return true;
  return false;
}

// Get token symbol from address or return shortened address
export function getTokenSymbol(addressOrSymbol: string): string {
  if (!addressOrSymbol) return '???';

  // If it's already a clean symbol (short, not an address pattern)
  if (addressOrSymbol.length <= 10 && !isAddress(addressOrSymbol)) {
    return addressOrSymbol.toUpperCase();
  }

  // Check known tokens map (case-insensitive for EVM)
  const knownSymbol = TOKEN_SYMBOLS[addressOrSymbol] ||
    TOKEN_SYMBOLS[addressOrSymbol.toLowerCase()] ||
    Object.entries(TOKEN_SYMBOLS).find(([addr]) =>
      addr.toLowerCase() === addressOrSymbol.toLowerCase()
    )?.[1];

  if (knownSymbol) {
    return knownSymbol;
  }

  // If not an address, treat as symbol (e.g. "BABY MOON", "UNKNOWN")
  if (!isAddress(addressOrSymbol)) {
    return addressOrSymbol.toUpperCase();
  }

  // Shorten known address formats for display
  if (addressOrSymbol.startsWith('0x') && addressOrSymbol.length > 10) {
    return `0x${addressOrSymbol.slice(2, 6)}..${addressOrSymbol.slice(-4)}`;
  }
  if ((addressOrSymbol.startsWith('EQ') || addressOrSymbol.startsWith('UQ')) && addressOrSymbol.length > 10) {
    return `${addressOrSymbol.slice(0, 4)}..${addressOrSymbol.slice(-4)}`;
  }

  // Already truncated by backend (e.g. "EQA2kCVN...")
  if (addressOrSymbol.endsWith('...')) {
    return addressOrSymbol;
  }

  return addressOrSymbol.length > 8 ? `${addressOrSymbol.slice(0, 6)}..` : addressOrSymbol.toUpperCase();
}

export function formatTxHash(hash: string, chars: number = 8): string {
  if (!hash || hash.length < chars * 2 + 2) return hash;
  return `${hash.slice(0, chars + 2)}...${hash.slice(-chars)}`;
}

export function formatChange(value: number | string): {
  text: string;
  isPositive: boolean;
  isNegative: boolean;
} {
  let dec: Decimal;
  try {
    dec = new Decimal(value || 0);
  } catch {
    dec = new Decimal(0);
  }
  const isPositive = dec.gt(0);
  const isNegative = dec.lt(0);
  const sign = isPositive ? '+' : '';
  const text = `${sign}${formatPercent(value)}`;

  return { text, isPositive, isNegative };
}
