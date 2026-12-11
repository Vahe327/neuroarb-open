import { Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { Home, ArrowLeft, Search } from 'lucide-react';

export function NotFoundPage() {
  const { t } = useTranslation('common');

  return (
    <div className="min-h-screen bg-bg-primary flex items-center justify-center p-4">
      <div className="text-center max-w-md">
        {/* Glitch Effect 404 */}
        <div className="relative mb-8">
          <h1
            className="text-[120px] sm:text-[160px] font-bold text-transparent bg-clip-text bg-gradient-to-r from-accent-primary to-accent-secondary leading-none animate-pulse"
            style={{
              textShadow: '0 0 40px rgba(0, 212, 255, 0.3)',
            }}
          >
            404
          </h1>
          {/* Glitch layers */}
          <div
            className="absolute inset-0 text-[120px] sm:text-[160px] font-bold text-accent-primary/20 leading-none animate-pulse"
            style={{
              clipPath: 'polygon(0 0, 100% 0, 100% 45%, 0 45%)',
              transform: 'translate(-2px, 2px)',
            }}
          >
            404
          </div>
        </div>

        {/* Message */}
        <h2 className="text-2xl font-bold text-white mb-3">{t('notFoundPage.title')}</h2>
        <p className="text-gray-400 mb-8">
          {t('notFoundPage.description')}
        </p>

        {/* Actions */}
        <div className="flex flex-col sm:flex-row gap-3 justify-center">
          <Link to="/">
            <Button leftIcon={<Home className="h-4 w-4" />}>
              {t('notFoundPage.goToDashboard')}
            </Button>
          </Link>
          <Button
            variant="outline"
            onClick={() => window.history.back()}
            leftIcon={<ArrowLeft className="h-4 w-4" />}
          >
            {t('notFoundPage.goBack')}
          </Button>
        </div>

        {/* Decorative Elements */}
        <div className="mt-16 relative">
          <div className="absolute inset-0 flex items-center justify-center opacity-10">
            <Search className="h-48 w-48 text-accent-primary" />
          </div>
          <div className="grid grid-cols-3 gap-4 relative">
            {Array.from({ length: 9 }).map((_, i) => (
              <div
                key={i}
                className="h-2 rounded-full bg-gradient-to-r from-accent-primary/20 to-accent-secondary/20"
                style={{
                  animationDelay: `${i * 100}ms`,
                  animation: 'pulse 2s ease-in-out infinite',
                }}
              />
            ))}
          </div>
        </div>
      </div>
    </div>
  );
}
