import { config } from '@/config';
import type { WSMessage, WSMessageType } from '@/types';

type MessageHandler = (data: unknown) => void;
type ConnectionHandler = () => void;
type TokenRefresher = () => Promise<string | null>;

/**
 * SECURITY: Token is sent as the first message after WebSocket connection,
 * NOT as a URL query parameter. This prevents token leakage in server logs,
 * browser history, and proxy logs.
 *
 * Protocol:
 * 1. Connect to WS URL without token
 * 2. Send { type: "auth", data: { token: "..." } } as first message
 * 3. Server validates token and either keeps connection or closes with 4001
 * 4. On successful auth, server sends { type: "subscribed" } or starts streaming
 *
 * Reliability:
 * - Ping every 15s, pong timeout 10s → detects dead connections in 25s
 * - Exponential backoff reconnect (1s → 30s max), no attempt limit
 * - Reconnects on page visibility change (tab switch back)
 * - Force reconnect if no data received for 60s
 * - Token refresher callback ensures fresh token on each reconnect
 */
class WebSocketClient {
  private ws: WebSocket | null = null;
  private handlers: Map<WSMessageType, Set<MessageHandler>> = new Map();
  private connectHandlers: Set<ConnectionHandler> = new Set();
  private disconnectHandlers: Set<ConnectionHandler> = new Set();
  private reconnectAttempts = 0;
  private reconnectDelay = 1000;
  private maxReconnectDelay = 30000;
  private token: string | null = null;
  private reconnectTimeout: ReturnType<typeof setTimeout> | null = null;
  private pingInterval: ReturnType<typeof setInterval> | null = null;
  private pongTimeout: ReturnType<typeof setTimeout> | null = null;
  private staleCheckInterval: ReturnType<typeof setInterval> | null = null;
  private shouldReconnect = true;
  private authenticated = false;
  private lastDataAt = 0;
  private tokenRefresher: TokenRefresher | null = null;
  private connecting = false; // Guard against concurrent doConnect calls

  constructor() {
    // Reconnect when tab becomes visible again
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', () => {
        if (document.visibilityState === 'visible' && this.shouldReconnect && this.token) {
          // If WS is not connected or stale, force reconnect
          if (!this.isConnected) {
            this.reconnectAttempts = 0;
            this.doConnect();
          } else if (Date.now() - this.lastDataAt > 30_000) {
            // Connected but no data for 30s → stale connection, reconnect
            this.cleanup();
            this.reconnectAttempts = 0;
            this.doConnect();
          }
        }
      });
    }
  }

  /**
   * Set a callback to refresh the auth token before reconnecting.
   * This ensures each reconnect attempt uses a fresh, non-expired token.
   */
  setTokenRefresher(fn: TokenRefresher) {
    this.tokenRefresher = fn;
  }

  connect(token: string) {
    this.token = token;
    this.shouldReconnect = true;
    this.reconnectAttempts = 0;
    this.authenticated = false;
    this.lastDataAt = 0;
    this.doConnect();
  }

  /** Update the stored token without reconnecting (e.g., after token refresh) */
  updateToken(token: string) {
    this.token = token;
  }

  private doConnect() {
    if (this.ws?.readyState === WebSocket.OPEN) return;
    if (this.connecting) return; // Prevent concurrent connect attempts
    this.connecting = true;

    // Clean up existing connection
    this.cleanup();

    try {
      // SECURITY: Connect WITHOUT token in URL
      const url = config.wsUrl;
      this.ws = new WebSocket(url);

      // Connection timeout - don't wait forever
      const connectionTimeout = setTimeout(() => {
        if (this.ws?.readyState === WebSocket.CONNECTING) {
          this.ws.close();
        }
      }, 5000);

      this.ws.onopen = () => {
        clearTimeout(connectionTimeout);
        this.connecting = false;
        this.authenticated = false;

        // SECURITY: Send token as first message, not in URL
        if (this.token && this.ws?.readyState === WebSocket.OPEN) {
          this.ws.send(JSON.stringify({ type: 'auth', data: { token: this.token } }));
        } else {
          // No token available, close connection
          this.ws?.close(4001, 'No auth token');
        }
      };

      this.ws.onmessage = (event) => {
        try {
          const message: WSMessage = JSON.parse(event.data);
          this.lastDataAt = Date.now();

          // Handle auth response - server confirms authentication
          if (message.type === 'subscribed' && !this.authenticated) {
            this.authenticated = true;
            this.reconnectAttempts = 0;
            this.startHeartbeat();
            this.startStaleCheck();
            this.connectHandlers.forEach((handler) => handler());
            return;
          }

          // Handle pong response
          if (message.type === 'pong') {
            if (this.pongTimeout) {
              clearTimeout(this.pongTimeout);
              this.pongTimeout = null;
            }
            return;
          }

          // Only dispatch data messages if authenticated
          if (this.authenticated) {
            this.dispatch(message.type, message.data);
          }
        } catch {
          // Failed to parse message - ignore silently
        }
      };

      this.ws.onclose = () => {
        clearTimeout(connectionTimeout);
        this.connecting = false;
        const wasAuthenticated = this.authenticated;
        this.authenticated = false;
        this.stopHeartbeat();
        this.stopStaleCheck();

        if (wasAuthenticated) {
          this.disconnectHandlers.forEach((handler) => handler());
        }

        if (this.shouldReconnect) {
          this.attemptReconnect();
        }
      };

      this.ws.onerror = () => {
        clearTimeout(connectionTimeout);
        this.connecting = false;
        // Error details are intentionally not logged - may contain sensitive info
      };
    } catch {
      this.connecting = false;
      if (this.shouldReconnect) {
        this.attemptReconnect();
      }
    }
  }

  private startHeartbeat() {
    this.stopHeartbeat();

    // Send ping every 15 seconds for fast dead connection detection
    this.pingInterval = setInterval(() => {
      if (this.ws?.readyState === WebSocket.OPEN) {
        this.ws.send(JSON.stringify({ type: 'ping' }));

        // Expect pong within 10 seconds
        this.pongTimeout = setTimeout(() => {
          // No pong received → connection is dead, force close & reconnect
          this.ws?.close(4000, 'Pong timeout');
        }, 10_000);
      }
    }, 15_000);
  }

  private stopHeartbeat() {
    if (this.pingInterval) {
      clearInterval(this.pingInterval);
      this.pingInterval = null;
    }
    if (this.pongTimeout) {
      clearTimeout(this.pongTimeout);
      this.pongTimeout = null;
    }
  }

  /** Detect stale connections that appear open but receive no data */
  private startStaleCheck() {
    this.stopStaleCheck();

    this.staleCheckInterval = setInterval(() => {
      if (this.authenticated && this.lastDataAt > 0) {
        const silenceMs = Date.now() - this.lastDataAt;
        // If no data for 60 seconds, the connection is likely dead
        // (server sends liquidation_stats every 5s, execution_monitor every 2s)
        if (silenceMs > 60_000) {
          this.cleanup();
          this.reconnectAttempts = 0;
          this.doConnect();
        }
      }
    }, 10_000);
  }

  private stopStaleCheck() {
    if (this.staleCheckInterval) {
      clearInterval(this.staleCheckInterval);
      this.staleCheckInterval = null;
    }
  }

  private cleanup() {
    this.stopHeartbeat();
    this.stopStaleCheck();
    this.authenticated = false;
    if (this.reconnectTimeout) {
      clearTimeout(this.reconnectTimeout);
      this.reconnectTimeout = null;
    }
    if (this.ws) {
      this.ws.onopen = null;
      this.ws.onmessage = null;
      this.ws.onclose = null;
      this.ws.onerror = null;
      if (this.ws.readyState === WebSocket.OPEN || this.ws.readyState === WebSocket.CONNECTING) {
        this.ws.close();
      }
      this.ws = null;
    }
  }

  private attemptReconnect() {
    if (!this.shouldReconnect) return;

    this.reconnectAttempts++;

    // Exponential backoff with max delay, NO max attempts limit
    const delay = Math.min(
      this.reconnectDelay * Math.pow(2, Math.min(this.reconnectAttempts - 1, 5)),
      this.maxReconnectDelay
    );

    this.reconnectTimeout = setTimeout(async () => {
      // Refresh token before reconnecting to ensure it's not expired.
      // This prevents the reconnect loop with a stale token.
      if (this.tokenRefresher) {
        try {
          const freshToken = await this.tokenRefresher();
          if (freshToken) {
            this.token = freshToken;
          }
        } catch {
          // Token refresh failed — try with existing token
        }
      }
      this.doConnect();
    }, delay);
  }

  disconnect() {
    this.shouldReconnect = false;
    this.cleanup();
  }

  subscribe(type: WSMessageType, handler: MessageHandler): () => void {
    if (!this.handlers.has(type)) {
      this.handlers.set(type, new Set());
    }
    this.handlers.get(type)!.add(handler);

    return () => {
      this.handlers.get(type)?.delete(handler);
    };
  }

  onConnect(handler: ConnectionHandler): () => void {
    this.connectHandlers.add(handler);
    // If already connected and authenticated, fire handler immediately.
    // This covers components that mount after the WebSocket is established.
    if (this.isConnected) {
      handler();
    }
    return () => {
      this.connectHandlers.delete(handler);
    };
  }

  onDisconnect(handler: ConnectionHandler): () => void {
    this.disconnectHandlers.add(handler);
    return () => {
      this.disconnectHandlers.delete(handler);
    };
  }

  private dispatch(type: WSMessageType, data: unknown) {
    const handlers = this.handlers.get(type);
    if (handlers) {
      handlers.forEach((handler) => {
        try {
          handler(data);
        } catch {
          // Handler errors are caught to prevent one bad handler from breaking others
        }
      });
    }
  }

  send(type: string, data: unknown) {
    if (this.ws?.readyState === WebSocket.OPEN && this.authenticated) {
      this.ws.send(JSON.stringify({ type, data }));
    }
  }

  get isConnected(): boolean {
    return this.ws?.readyState === WebSocket.OPEN && this.authenticated;
  }

  get connectionState(): 'connecting' | 'connected' | 'disconnected' | 'reconnecting' {
    if (this.reconnectTimeout) return 'reconnecting';
    if (this.connecting) return 'connecting';
    if (!this.ws) return 'disconnected';
    if (this.ws.readyState === WebSocket.OPEN && this.authenticated) return 'connected';
    if (this.ws.readyState === WebSocket.CONNECTING || (this.ws.readyState === WebSocket.OPEN && !this.authenticated)) {
      return 'connecting';
    }
    return 'disconnected';
  }

  get reconnectAttemptsCount(): number {
    return this.reconnectAttempts;
  }

  // Force reconnect (e.g., when user clicks "Reconnect" button)
  forceReconnect() {
    if (this.token) {
      this.reconnectAttempts = 0;
      this.shouldReconnect = true;
      this.cleanup();
      this.doConnect();
    }
  }
}

export const wsClient = new WebSocketClient();
