import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { useBotControl, useSystemStatus } from '@/lib/hooks/useControl';
import { Card, CardHeader, CardTitle } from '@/components/ui/Card';
import { Button } from '@/components/ui/Button';
import { Badge } from '@/components/ui/Badge';
import { Modal } from '@/components/ui/Modal';
import { StatusIndicator } from '@/components/common/StatusIndicator';
import { Play, Pause, RefreshCw, Power, AlertTriangle } from 'lucide-react';

export function BotControl() {
  const { t } = useTranslation();
  const { status, isLoading: statusLoading } = useSystemStatus();
  const { start, stop, restart, emergencyStop, isStarting, isStopping, isRestarting } = useBotControl();
  const [showEmergencyModal, setShowEmergencyModal] = useState(false);

  const isRunning = status?.isRunning ?? status?.running ?? false;
  const isAnyLoading = statusLoading || isStarting || isStopping || isRestarting;

  const handleEmergencyStop = () => {
    emergencyStop();
    setShowEmergencyModal(false);
  };

  return (
    <>
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            {t('botControl.title')}
            <StatusIndicator status={isRunning ? 'online' : 'offline'} pulse={isRunning} />
          </CardTitle>
          <Badge variant={isRunning ? 'success' : 'error'}>
            {isRunning ? t('status.running') : t('status.stopped')}
          </Badge>
        </CardHeader>

        <div className="space-y-4">
          {/* Main Controls */}
          <div className="grid grid-cols-2 gap-3">
            {isRunning ? (
              <Button
                variant="outline"
                onClick={() => stop()}
                loading={isStopping}
                disabled={isAnyLoading}
                leftIcon={<Pause className="h-4 w-4" />}
                className="border-warning text-warning hover:bg-warning/10"
              >
                {t('actions.pause')}
              </Button>
            ) : (
              <Button
                onClick={() => start()}
                loading={isStarting}
                disabled={isAnyLoading}
                leftIcon={<Play className="h-4 w-4" />}
              >
                {t('actions.start')}
              </Button>
            )}

            <Button
              variant="outline"
              onClick={() => restart()}
              loading={isRestarting}
              disabled={isAnyLoading}
              leftIcon={<RefreshCw className="h-4 w-4" />}
            >
              {t('actions.restart')}
            </Button>
          </div>

          {/* Emergency Stop */}
          <Button
            variant="outline"
            onClick={() => setShowEmergencyModal(true)}
            disabled={!isRunning || isAnyLoading}
            leftIcon={<Power className="h-4 w-4" />}
            className="w-full border-error text-error hover:bg-error/10"
          >
            {t('botControl.emergencyStop')}
          </Button>

          {/* Status Info */}
          <div className="p-3 rounded-lg bg-bg-tertiary space-y-2">
            <div className="flex items-center justify-between text-sm">
              <span className="text-gray-500">{t('botControl.activeWorkers')}</span>
              <span className="font-mono text-white">{status?.activeWorkers ?? 0}</span>
            </div>
            <div className="flex items-center justify-between text-sm">
              <span className="text-gray-500">{t('botControl.queuedTasks')}</span>
              <span className="font-mono text-white">{status?.queueSize ?? 0}</span>
            </div>
            <div className="flex items-center justify-between text-sm">
              <span className="text-gray-500">{t('botControl.apiLatency')}</span>
              <span className="font-mono text-white">{status?.apiLatencyMs ?? 0}ms</span>
            </div>
          </div>
        </div>
      </Card>

      {/* Emergency Stop Confirmation Modal */}
      <Modal
        isOpen={showEmergencyModal}
        onClose={() => setShowEmergencyModal(false)}
        title={t('botControl.emergencyStop')}
      >
        <div className="space-y-4">
          <div className="flex items-start gap-3 p-4 rounded-xl bg-error/10 border border-error/30">
            <AlertTriangle className="h-5 w-5 text-error shrink-0 mt-0.5" />
            <div>
              <p className="font-medium text-error">{t('botControl.emergencyStopWarning')}</p>
              <p className="text-sm text-gray-400 mt-1">
                {t('botControl.emergencyStopDescription')}
              </p>
            </div>
          </div>

          <div className="flex gap-3">
            <Button
              variant="outline"
              onClick={() => setShowEmergencyModal(false)}
              className="flex-1"
            >
              {t('cancel')}
            </Button>
            <Button
              variant="danger"
              onClick={handleEmergencyStop}
              leftIcon={<Power className="h-4 w-4" />}
              className="flex-1"
            >
              {t('confirm')}
            </Button>
          </div>
        </div>
      </Modal>
    </>
  );
}
