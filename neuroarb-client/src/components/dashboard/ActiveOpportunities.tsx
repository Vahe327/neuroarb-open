import { Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import { cn } from '@/lib/utils/cn';
import { useOpportunities } from '@/lib/hooks/useOpportunities';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Skeleton } from '@/components/ui/Skeleton';
import { EmptyState } from '@/components/ui/EmptyState';
import { ChainBadge } from '@/components/common/ChainIcon';
import { TokenPair } from '@/components/common/TokenIcon';
import { ProfitDisplay } from '@/components/common/PriceDisplay';
import { SafetyBadge } from '@/components/common/SafetyBadge';
import { formatPercent, formatCurrency, getTokenSymbol } from '@/lib/utils/format';
import { ArrowRight, Sparkles, Zap, Flame, Gem } from 'lucide-react';
import type { Opportunity } from '@/types';

function getOpportunityIcon(spread: number | string) {
  const spreadNum = new Decimal(spread || '0').toNumber();
  if (spreadNum >= 3) return { icon: Flame, color: '#FF006E' };
  if (spreadNum >= 2) return { icon: Gem, color: '#7B61FF' };
  return { icon: Zap, color: '#00D4FF' };
}

function OpportunityItem({ opportunity, index }: { opportunity: Opportunity; index: number }) {
  const { icon: Icon, color } = getOpportunityIcon(opportunity.spreadPercent);

  return (
    <div
      className={cn(
        'p-3 rounded-xl border border-border/50',
        'hover:border-accent-primary/30 hover:shadow-card-hover',
        'transition-all duration-300 cursor-pointer',
        'opacity-0 animate-slide-up',
        'relative overflow-hidden'
      )}
      style={{ animationDelay: `${index * 50}ms`, animationFillMode: 'forwards' }}
    >
      {/* Pulse border effect */}
      <div
        className="absolute inset-0 rounded-xl opacity-30 animate-pulse-glow pointer-events-none"
        style={{ boxShadow: `inset 0 0 0 1px ${color}30` }}
      />

      <div className="flex items-center gap-3 relative z-10">
        <div
          className="w-10 h-10 rounded-xl flex items-center justify-center shrink-0"
          style={{ backgroundColor: `${color}15`, color }}
        >
          <Icon className="h-5 w-5" />
        </div>

        <div className="flex-1 min-w-0">
          <div className="flex items-center gap-2 mb-1">
            <TokenPair tokens={opportunity.tokens.slice(0, 2)} addresses={opportunity.tokenAddresses?.slice(0, 2)} chain={opportunity.chain} size="sm" />
            <span className="font-medium text-white text-sm">
              {opportunity.tokens.map(t => getTokenSymbol(t)).join(' → ')}
            </span>
          </div>
          <div className="flex items-center gap-2">
            <ChainBadge chain={opportunity.chain} className="scale-90 origin-left" />
            <span className="text-xs text-gray-500">
              Liq: {formatCurrency(opportunity.liquidityUsd, { compact: true })}
            </span>
          </div>
        </div>

        <div className="text-right shrink-0">
          <p
            className="text-lg font-bold font-mono"
            style={{ color }}
          >
            {formatPercent(opportunity.spreadPercent)}
          </p>
          <div className="flex items-center gap-2 justify-end mt-1">
            <ProfitDisplay value={opportunity.netProfitUsd} size="sm" />
            <SafetyBadge score={opportunity.safetyScore} size="sm" />
          </div>
        </div>
      </div>
    </div>
  );
}

export function ActiveOpportunities() {
  const { t } = useTranslation('dashboard');
  const { t: tc } = useTranslation();
  const { t: to } = useTranslation('opportunities');
  const { opportunities, isLoading, isError, refetch } = useOpportunities();

  const displayOpportunities = opportunities.slice(0, 5);

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2">
          <span className="relative">
            {t('activeOpportunities.title')}
            {opportunities.length > 0 && (
              <span className="absolute -right-3 -top-1 w-2 h-2 bg-success rounded-full animate-pulse" />
            )}
          </span>
        </CardTitle>
        <Link
          to="/opportunities"
          className="text-sm text-accent-primary hover:underline flex items-center gap-1"
        >
          {tc('viewAll')}
          <ArrowRight className="h-3 w-3" />
        </Link>
      </CardHeader>

      {isLoading && opportunities.length === 0 ? (
        <div className="space-y-3">
          {Array.from({ length: 3 }).map((_, i) => (
            <div key={i} className="p-3 rounded-xl border border-border/50">
              <div className="flex items-center gap-3">
                <Skeleton className="w-10 h-10 rounded-xl" />
                <div className="flex-1">
                  <Skeleton className="h-4 w-32 mb-2" />
                  <Skeleton className="h-3 w-24" />
                </div>
                <Skeleton className="h-8 w-16" />
              </div>
            </div>
          ))}
        </div>
      ) : isError ? (
        <EmptyState
          title={tc('error')}
          description={t('activeOpportunities.noOpportunities')}
          action={{ label: tc('refresh'), onClick: refetch }}
        />
      ) : displayOpportunities.length === 0 ? (
        <EmptyState
          icon={<Sparkles className="h-12 w-12" />}
          title={to('empty.title')}
          description={to('scanning')}
        />
      ) : (
        <div className="space-y-3">
          {displayOpportunities.map((opp, index) => (
            <OpportunityItem key={opp.id} opportunity={opp} index={index} />
          ))}
        </div>
      )}
    </Card>
  );
}
