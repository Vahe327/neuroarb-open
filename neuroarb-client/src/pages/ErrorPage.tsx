import { useRouteError, isRouteErrorResponse, Link } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { Home, ArrowLeft, AlertTriangle } from 'lucide-react';

export function ErrorPage() {
  const error = useRouteError();
  const { t } = useTranslation('common');

  let title = t('notFoundPage.title');
  let description = t('notFoundPage.description');
  let code = '404';
  let stack: string | undefined;

  if (isRouteErrorResponse(error)) {
    code = String(error.status);
    title = error.statusText || title;
    description = typeof error.data === 'string' ? error.data : description;
  } else if (error instanceof Error) {
    code = 'Error';
    title = error.message;
    description = 'A runtime error occurred while rendering this page.';
    stack = error.stack;
  }

  return (
    <div className="min-h-screen bg-bg-primary flex items-center justify-center p-4">
      <div className="text-center max-w-2xl">
        <div className="relative mb-8">
          <h1
            className="text-[100px] sm:text-[140px] font-bold text-transparent bg-clip-text bg-gradient-to-r from-accent-primary to-accent-secondary leading-none"
          >
            {code}
          </h1>
        </div>

        <h2 className="text-2xl font-bold text-white mb-3">{title}</h2>
        <p className="text-gray-400 mb-6">{description}</p>

        {stack && (
          <details className="mb-6 text-left">
            <summary className="text-sm text-gray-500 cursor-pointer hover:text-gray-300 flex items-center gap-2 justify-center">
              <AlertTriangle className="h-4 w-4" />
              Stack trace (for debugging)
            </summary>
            <pre className="mt-2 p-4 bg-bg-elevated rounded-lg text-xs text-red-400 overflow-x-auto whitespace-pre-wrap break-words max-h-64 overflow-y-auto border border-border">
              {stack}
            </pre>
          </details>
        )}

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
      </div>
    </div>
  );
}
