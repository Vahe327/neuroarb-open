import { useParams, Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import Decimal from 'decimal.js';
import { useOpportunity } from '@/lib/hooks/useOpportunities';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Badge } from '@/components/ui/Badge';
import { Button } from '@/components/ui/Button';
import { Skeleton } from '@/components/ui/Skeleton';
import { ErrorState } from '@/components/ui/EmptyState';
import { ChainBadge } from '@/components/common/ChainIcon';
import { TokenPair } from '@/components/common/TokenIcon';
import { ProfitDisplay } from '@/components/common/PriceDisplay';
import { SafetyScoreBar, SafetyBadge } from '@/components/common/SafetyBadge';
import { TimeAgo } from '@/components/common/TimeAgo';
import { formatCurrency, formatPercent, getTokenSymbol } from '@/lib/utils/format';
import {
  ArrowLeft,
  ArrowRight,
  Zap,
  Flame,
  Gem,
  Clock,
  TrendingUp,
  Shield,
  Fuel,
  Layers,
  Play
} from 'lucide-react';

function getOpportunityTier(spread: number | string): { icon: typeof Zap; color: string; label: string } {
  const spreadNum = new Decimal(spread || '0').toNumber();
  if (spreadNum >= 3) return { icon: Flame, color: '#FF006E', label: 'Hot' };
  if (spreadNum >= 2) return { icon: Gem, color: '#7B61FF', label: 'Premium' };
  return { icon: Zap, color: '#00D4FF', label: 'Standard' };
}

function DetailRow({ label, value, icon: Icon, className }: {
  label: string;
  value: React.ReactNode;
  icon?: typeof Clock;
  className?: string;
}) {
  return (
    <div className={`flex items-center justify-between py-3 border-b border-border/50 ${className}`}>
      <span className="text-gray-500 text-sm flex items-center gap-2">
        {Icon && <Icon className="h-4 w-4" />}
        {label}
      </span>
      <span className="text-white font-medium">{value}</span>
    </div>
  );
}

export function OpportunityDetailsPage() {
  const { t } = useTranslation('opportunities');
  const { t: tc } = useTranslation('common');
  const { id } = useParams<{ id: string }>();
  const { opportunity, isLoading, isError } = useOpportunity(id || '');

  if (isLoading) {
    return (
      <div className="space-y-6">
        <div className="flex items-center gap-4">
          <Skeleton className="w-10 h-10" />
          <Skeleton className="h-8 w-48" />
        </div>
        <Skeleton className="h-96 w-full" />
      </div>
    );
  }

  if (isError || !opportunity) {
    return (
      <ErrorState
        title={tc('notFound')}
        description={t('empty.description')}
      />
    );
  }

  const tier = getOpportunityTier(opportunity.spreadPercent);
  const TierIcon = tier.icon;

  const timeLeft = new Date(opportunity.expiresAt).getTime() - Date.now();
  const isExpiringSoon = timeLeft < 60000;
  const isExpired = timeLeft <= 0;

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex items-center gap-4">
        <Link
          to="/opportunities"
          className="p-2 rounded-lg hover:bg-white/5 transition-colors"
        >
          <ArrowLeft className="h-5 w-5 text-gray-400" />
        </Link>
        <div className="flex-1">
          <div className="flex items-center gap-3">
            <div
              className="w-14 h-14 rounded-xl flex items-center justify-center"
              style={{ backgroundColor: `${tier.color}15`, color: tier.color }}
            >
              <TierIcon className="h-7 w-7" />
            </div>
            <div>
              <h1 className="text-xl font-bold text-white flex items-center gap-2">
                <TokenPair tokens={opportunity.tokens.slice(0, 2)} addresses={opportunity.tokenAddresses?.slice(0, 2)} chain={opportunity.chain} size="lg" />
                {opportunity.tokens.map((token, i) => (
                  <span key={i} className="flex items-center gap-2">
                    {getTokenSymbol(token)}
                    {i < opportunity.tokens.length - 1 && (
                      <ArrowRight className="h-4 w-4 text-accent-primary" />
                    )}
                  </span>
                ))}
              </h1>
              <div className="flex items-center gap-2 mt-1">
                <ChainBadge chain={opportunity.chain} />
                <Badge
                  style={{ backgroundColor: `${tier.color}15`, color: tier.color }}
                >
                  {tier.label}
                </Badge>
                {isExpired ? (
                  <Badge variant="error">{tc('expired')}</Badge>
                ) : isExpiringSoon ? (
                  <Badge variant="warning" pulse>{t('card.expiresIn')}</Badge>
                ) : null}
              </div>
            </div>
          </div>
        </div>
        <div className="text-right">
          <p
            className="text-2xl sm:text-3xl font-bold font-mono"
            style={{ color: tier.color }}
          >
            {formatPercent(opportunity.spreadPercent)}
          </p>
          <p className="text-sm text-gray-500">{t('card.spread')}</p>
        </div>
      </div>

      <div className="grid grid-cols-1 lg:grid-cols-2 gap-6">
        {/* Opportunity Details */}
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2">
              <TrendingUp className="h-5 w-5 text-accent-primary" />
              {t('card.details')}
            </CardTitle>
          </CardHeader>
          <div className="space-y-0">
            <DetailRow
              label={t('card.path')}
              value={opportunity.tokens.map(t => getTokenSymbol(t)).join(' → ')}
              icon={Layers}
            />
            <DetailRow
              label="DEXes"
              value={opportunity.dexes.join(' → ')}
            />
            <DetailRow
              label={t('card.spread')}
              value={
                <span style={{ color: tier.color }} className="font-mono">
                  {formatPercent(opportunity.spreadPercent)}
                </span>
              }
              icon={TrendingUp}
            />
            <DetailRow
              label={t('card.liquidity')}
              value={formatCurrency(opportunity.liquidityUsd, { compact: true })}
            />
            <DetailRow
              label={tc('type')}
              value={
                <Badge variant="purple">
                  {opportunity.type.replace('_', ' ')}
                </Badge>
              }
            />
          </div>
        </Card>

        {/* Profit Analysis */}
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-2">
              <Zap className="h-5 w-5 text-success" />
              {t('card.profit')}
            </CardTitle>
          </CardHeader>
          <div className="space-y-0">
            <DetailRow
              label={t('card.profit')}
              value={
                <span className="text-success font-mono">
                  {formatCurrency(opportunity.estimatedProfitUsd)}
                </span>
              }
            />
            <DetailRow
              label={t('card.gas')}
              value={
                <span className="text-warning font-mono">
                  -{formatCurrency(opportunity.gasCostUsd)}
                </span>
              }
              icon={Fuel}
            />
            <DetailRow
              label={t('card.netProfit')}
              value={<ProfitDisplay value={opportunity.netProfitUsd} size="md" />}
            />
            <DetailRow
              label={t('card.safetyScore')}
              value={<SafetyBadge score={opportunity.safetyScore} />}
              icon={Shield}
            />
          </div>
        </Card>

        {/* Safety Analysis */}
        <Card className="lg:col-span-2">
          <CardHeader>
            <CardTitle className="flex items-center gap-2">
              <Shield className="h-5 w-5 text-accent-secondary" />
              {t('card.safetyScore')}
            </CardTitle>
          </CardHeader>
          <div className="space-y-4">
            <SafetyScoreBar score={opportunity.safetyScore} />
            <div className="grid grid-cols-2 gap-4">
              <div className="p-4 rounded-lg bg-bg-tertiary">
                <p className="text-sm text-gray-500 mb-1">{tc('discovered')}</p>
                <TimeAgo date={opportunity.timestamp} className="text-white font-medium" />
              </div>
              <div className="p-4 rounded-lg bg-bg-tertiary">
                <p className="text-sm text-gray-500 mb-1">{tc('expires')}</p>
                {isExpired ? (
                  <span className="text-error font-medium">{tc('expired')}</span>
                ) : (
                  <TimeAgo
                    date={opportunity.expiresAt}
                    className={isExpiringSoon ? 'text-warning font-medium' : 'text-white font-medium'}
                  />
                )}
              </div>
            </div>
          </div>
        </Card>

        {/* Action Button */}
        {!isExpired && (
          <div className="lg:col-span-2">
            <Button
              size="lg"
              className="w-full"
              style={{
                background: `linear-gradient(135deg, ${tier.color}, ${tier.color}99)`,
              }}
            >
              <Play className="h-5 w-5 mr-2" />
              {t('card.execute')}
            </Button>
          </div>
        )}
      </div>
    </div>
  );
}
