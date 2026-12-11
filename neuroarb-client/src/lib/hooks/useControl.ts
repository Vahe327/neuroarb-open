import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query';
import { controlApi } from '@/lib/api/control';
import { useAppStore } from '@/store/appStore';
import type { Chain } from '@/types';
import toast from 'react-hot-toast';

export function useSystemStatus() {
  const setSystemStatus = useAppStore((s) => s.setSystemStatus);
  const systemStatus = useAppStore((s) => s.systemStatus);

  const query = useQuery({
    queryKey: ['system', 'status'],
    queryFn: async () => {
      const response = await controlApi.getStatus();
      setSystemStatus(response.status);
      return response;
    },
    staleTime: 5000,
    refetchInterval: (query) => {
      if (query.state.error) return false;
      return 10000;
    },
    retry: 1,
    placeholderData: (prev) => prev,
  });

  return {
    status: systemStatus || query.data?.status,
    isLoading: query.isLoading,
    isError: query.isError,
    error: query.error,
    refetch: query.refetch,
  };
}

export function useSystemControl() {
  const queryClient = useQueryClient();
  const setSystemStatus = useAppStore((s) => s.setSystemStatus);

  const pauseMutation = useMutation({
    mutationFn: () => controlApi.pause(),
    onSuccess: (response) => {
      setSystemStatus(response.status);
      queryClient.invalidateQueries({ queryKey: ['system', 'status'] });
      toast.success('System paused');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to pause system');
    },
  });

  const resumeMutation = useMutation({
    mutationFn: () => controlApi.resume(),
    onSuccess: (response) => {
      setSystemStatus(response.status);
      queryClient.invalidateQueries({ queryKey: ['system', 'status'] });
      toast.success('System resumed');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to resume system');
    },
  });

  const emergencyStopMutation = useMutation({
    mutationFn: () => controlApi.emergencyStop(),
    onSuccess: (response) => {
      setSystemStatus(response.status);
      queryClient.invalidateQueries({ queryKey: ['system', 'status'] });
      toast.success('Emergency stop activated');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to activate emergency stop');
    },
  });

  const rebalanceMutation = useMutation({
    mutationFn: (chain?: Chain) => controlApi.rebalance(chain),
    onSuccess: (response) => {
      toast.success(response.message || 'Rebalancing initiated');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to initiate rebalancing');
    },
  });

  return {
    pause: pauseMutation.mutate,
    isPausing: pauseMutation.isPending,
    resume: resumeMutation.mutate,
    isResuming: resumeMutation.isPending,
    emergencyStop: emergencyStopMutation.mutate,
    isEmergencyStopping: emergencyStopMutation.isPending,
    rebalance: rebalanceMutation.mutate,
    isRebalancing: rebalanceMutation.isPending,
  };
}

export function useBotControl() {
  const queryClient = useQueryClient();
  const setSystemStatus = useAppStore((s) => s.setSystemStatus);

  const startMutation = useMutation({
    mutationFn: () => controlApi.resume(),
    onSuccess: (response) => {
      setSystemStatus(response.status);
      queryClient.invalidateQueries({ queryKey: ['system', 'status'] });
      toast.success('Bot started');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to start the bot');
    },
  });

  const stopMutation = useMutation({
    mutationFn: () => controlApi.pause(),
    onSuccess: (response) => {
      setSystemStatus(response.status);
      queryClient.invalidateQueries({ queryKey: ['system', 'status'] });
      toast.success('Bot stopped');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to stop the bot');
    },
  });

  const restartMutation = useMutation({
    mutationFn: async () => {
      await controlApi.pause();
      return controlApi.resume();
    },
    onSuccess: (response) => {
      setSystemStatus(response.status);
      queryClient.invalidateQueries({ queryKey: ['system', 'status'] });
      toast.success('Bot restarted');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Failed to restart the bot');
    },
  });

  const emergencyStopMutation = useMutation({
    mutationFn: () => controlApi.emergencyStop(),
    onSuccess: (response) => {
      setSystemStatus(response.status);
      queryClient.invalidateQueries({ queryKey: ['system', 'status'] });
      toast.success('Emergency stop activated');
    },
    onError: (error: Error) => {
      toast.error(error.message || 'Emergency stop failed');
    },
  });

  return {
    start: startMutation.mutate,
    isStarting: startMutation.isPending,
    stop: stopMutation.mutate,
    isStopping: stopMutation.isPending,
    restart: restartMutation.mutate,
    isRestarting: restartMutation.isPending,
    emergencyStop: emergencyStopMutation.mutate,
    isEmergencyStopping: emergencyStopMutation.isPending,
  };
}
