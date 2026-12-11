import { useEffect } from 'react';
import { useOpportunityStore } from '@/store/opportunityStore';
import { usePriceStore } from '@/store/priceStore';

/**
 * Hook to automatically clean up expired opportunities and stale prices.
 * Should be used at the top level of the app (e.g., in Layout or App).
 */
export function useCleanup() {
  const clearExpired = useOpportunityStore((s) => s.clearExpired);
  const evictStalePrices = usePriceStore((s) => s.evictStalePrices);

  useEffect(() => {
    // Clean up expired opportunities every 5 seconds
    const oppInterval = setInterval(() => {
      clearExpired();
    }, 5000);

    // Evict stale prices every 10 seconds
    const priceInterval = setInterval(() => {
      evictStalePrices();
    }, 10_000);

    // Initial cleanup
    clearExpired();
    evictStalePrices();

    return () => {
      clearInterval(oppInterval);
      clearInterval(priceInterval);
    };
  }, [clearExpired, evictStalePrices]);
}
