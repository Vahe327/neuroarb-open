
import { config } from '@/config';

// CDN/API endpoints for token logos
const TRUSTWALLET_CDN = 'https://raw.githubusercontent.com/trustwallet/assets/master/blockchains';
const SOLANA_TOKEN_LIST = 'https://raw.githubusercontent.com/solana-labs/token-list/main/assets/mainnet';

// Chain name mapping for TrustWallet
const CHAIN_MAP: Record<string, string> = {
  bsc: 'smartchain',
  arbitrum: 'arbitrum',
  ethereum: 'ethereum',
  polygon: 'polygon',
  avalanche: 'avalanchec',
  optimism: 'optimism',
  base: 'base',
  solana: 'solana',
};

// Backend icon endpoint (preferred - cached in PostgreSQL)
function getBackendIconUrl(chain: string, address: string): string {
  return `${config.apiUrl}/tokens/icon/${encodeURIComponent(chain)}/${encodeURIComponent(address)}`;
}

/**
 * Get token logo URL - prefers backend-cached icons, falls back to CDN
 * @param symbol Token symbol
 * @param chain Chain name (ton, bsc, arbitrum, etc.)
 * @param address Token contract address
 * @returns Logo URL or null
 */
export function getTokenLogo(symbol: string, chain?: string, address?: string): string | null {
  if (!chain) return null;

  // For native tokens without address, use CDN directly (always available)
  if (!address || address === '' || address === 'native') {
    return getCDNTokenLogo(symbol, chain, address);
  }

  // For all tokens with addresses, prefer backend cached endpoint
  return getBackendIconUrl(chain.toLowerCase(), address);
}

/**
 * Original CDN-based token logo resolution (used as fallback)
 * @param symbol Token symbol
 * @param chain Chain name (ton, bsc, arbitrum, etc.)
 * @param address Token contract address
 * @returns Logo URL or null
 */
export function getCDNTokenLogo(_symbol: string, chain?: string, address?: string): string | null {
  if (!chain) return null;

  const lowerChain = chain.toLowerCase();

  // TON chain - CDN fallback not reliable, return null to show initials
  if (lowerChain === 'ton') {
    if (!address || address === 'native') {
      // Native TON
      return 'https://ton.org/download/ton_symbol.png';
    }
    // TON jetton CDN (cache.tonapi.io) requires auth - no reliable CDN fallback
    // Backend fetches icons via TonAPI REST v2 → metadata.image
    return null;
  }

  // Solana chain - use Solana token list or Jupiter
  if (lowerChain === 'solana') {
    if (!address || address === 'native') {
      // Native SOL
      return 'https://raw.githubusercontent.com/solana-labs/token-list/main/assets/mainnet/So11111111111111111111111111111111111111112/logo.png';
    }
    // SPL tokens - try Solana token list
    return `${SOLANA_TOKEN_LIST}/${address}/logo.png`;
  }

  // EVM chains - use TrustWallet assets
  if (address && address.startsWith('0x')) {
    const chainName = CHAIN_MAP[lowerChain];
    if (chainName) {
      // TrustWallet CDN - works with checksummed addresses
      return `${TRUSTWALLET_CDN}/${chainName}/assets/${address}/logo.png`;
    }
  }

  // Native tokens for EVM chains
  if (!address || address === 'native') {
    const chainName = CHAIN_MAP[lowerChain];
    if (chainName) {
      return `${TRUSTWALLET_CDN}/${chainName}/info/logo.png`;
    }
  }

  return null;
}

/**
 * Get chain logo URL
 */
export function getChainLogo(chain: string): string {
  const lowerChain = chain.toLowerCase();

  // Local chain icons
  const localIcons: Record<string, string> = {
    ton: '/chains/ton.svg',
    bsc: '/chains/bsc.svg',
    arbitrum: '/chains/arbitrum.svg',
    ethereum: '/chains/ethereum.svg',
    polygon: '/chains/polygon.svg',
    avalanche: '/chains/avalanche.svg',
    optimism: '/chains/optimism.svg',
    base: '/chains/base.svg',
    solana: '/chains/solana.svg',
  };

  return localIcons[lowerChain] || '';
}

/**
 * Check if token is a native token
 */
export function isNativeToken(symbol: string, chain?: string): boolean {
  if (!symbol) return false;

  const upperSymbol = symbol.toUpperCase();

  // Native tokens by chain
  const nativeTokens: Record<string, string[]> = {
    ton: ['TON'],
    bsc: ['BNB', 'WBNB'],
    arbitrum: ['ETH', 'WETH'],
    ethereum: ['ETH', 'WETH'],
    polygon: ['MATIC', 'WMATIC'],
    avalanche: ['AVAX', 'WAVAX'],
    optimism: ['ETH', 'WETH'],
    base: ['ETH', 'WETH'],
    solana: ['SOL', 'WSOL'],
  };

  if (chain) {
    const chainNatives = nativeTokens[chain.toLowerCase()];
    if (chainNatives && chainNatives.includes(upperSymbol)) {
      return true;
    }
  }

  // General check for common native tokens
  return ['TON', 'ETH', 'BNB', 'MATIC', 'AVAX', 'SOL'].includes(upperSymbol);
}
