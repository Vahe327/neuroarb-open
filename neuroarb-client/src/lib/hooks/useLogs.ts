import { useEffect, useRef } from 'react';
import { wsClient } from '@/lib/websocket/client';
import { useLogStore } from '@/store/logStore';
import type { LogEntry } from '@/types';

/**
 * Hook that subscribes to log streaming when mounted and unsubscribes on unmount.
 * Uses onConnect to ensure subscription is sent after WS authentication
 * and re-sent on every reconnection.
 * Uses onDisconnect to reset isSubscribed so the badge shows "Connecting...".
 */
export function useLogs() {
  const addEntry = useLogStore((s) => s.addEntry);
  const addEntries = useLogStore((s) => s.addEntries);
  const setSubscribed = useLogStore((s) => s.setSubscribed);
  const filterLevel = useLogStore((s) => s.filterLevel);

  const addEntryRef = useRef(addEntry);
  const addEntriesRef = useRef(addEntries);
  const setSubscribedRef = useRef(setSubscribed);
  const filterLevelRef = useRef(filterLevel);
  addEntryRef.current = addEntry;
  addEntriesRef.current = addEntries;
  setSubscribedRef.current = setSubscribed;
  filterLevelRef.current = filterLevel;

  useEffect(() => {
    // Function to send subscription — called on connect and reconnect
    const sendSubscribe = () => {
      wsClient.send('subscribe_logs', { level: filterLevelRef.current });
    };

    // Register message handlers FIRST, before triggering subscription.
    // This ensures logs_subscribed/log_entry handlers are in place
    // when the server responds to subscribe_logs.
    const unsubLogsSubscribed = wsClient.subscribe('logs_subscribed', () => {
      setSubscribedRef.current(true);
    });
    const unsubLogEntry = wsClient.subscribe('log_entry', (data) => {
      addEntryRef.current(data as LogEntry);
    });
    const unsubLogBatch = wsClient.subscribe('log_entry_batch', (data) => {
      if (Array.isArray(data)) {
        addEntriesRef.current(data as LogEntry[]);
      }
    });

    // onConnect fires sendSubscribe immediately if already connected,
    // or defers to when WS authenticates. This handles both SPA navigation
    // (WS already up) and page refresh (WS connecting).
    const unsubConnect = wsClient.onConnect(sendSubscribe);

    // On disconnect, reset isSubscribed so the badge shows "Connecting..."
    const unsubDisconnect = wsClient.onDisconnect(() => {
      setSubscribedRef.current(false);
    });

    return () => {
      wsClient.send('unsubscribe_logs', {});
      setSubscribedRef.current(false);
      unsubConnect();
      unsubDisconnect();
      unsubLogsSubscribed();
      unsubLogEntry();
      unsubLogBatch();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // Re-subscribe when filter level changes
  const prevLevel = useRef(filterLevel);
  useEffect(() => {
    if (prevLevel.current !== filterLevel) {
      prevLevel.current = filterLevel;
      filterLevelRef.current = filterLevel;
      if (wsClient.isConnected) {
        wsClient.send('subscribe_logs', { level: filterLevel });
      }
    }
  }, [filterLevel]);
}
