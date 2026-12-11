import { config } from '@/config';

/**
 * Separate WebSocket client for Sonic Rust bot.
 *
 * Isolated from the main Go backend WS to prevent traffic interference.
 *
 * Rust bot sends these message types:
 * - "subscribed" → initial connection confirmation
 * - "execution_monitor" → stats every 5s (pipeline, wallet, timing)
 * - "opportunity" → new opportunity detected
 * - "onchain_eval" → simulation/execution result for an opportunity
 * - "trade_update" → TX execution result
 * - "pong" → heartbeat response
 */

// Message types that the Sonic Rust bot actually sends
type SonicMessageType =
  | 'subscribed'
  | 'execution_monitor'
  | 'opportunity'
  | 'onchain_eval'
  | 'trade_update'
  | 'chain_event'
  | 'pong';

type MessageHandler = (data: unknown) => void;
type ConnectionHandler = () => void;

interface SonicWSMessage {
  type: SonicMessageType;
  data: unknown;
  time?: string;
}

class SonicWebSocketClient {
  private ws: WebSocket | null = null;
  private handlers: Map<SonicMessageType, Set<MessageHandler>> = new Map();
  private connectHandlers: Set<ConnectionHandler> = new Set();
  private disconnectHandlers: Set<ConnectionHandler> = new Set();
  private reconnectAttempts = 0;
  private reconnectDelay = 1000;
  private maxReconnectDelay = 30000;
  private reconnectTimeout: ReturnType<typeof setTimeout> | null = null;
  private pingInterval: ReturnType<typeof setInterval> | null = null;
  private pongTimeout: ReturnType<typeof setTimeout> | null = null;
  private staleCheckInterval: ReturnType<typeof setInterval> | null = null;
  private shouldReconnect = false;
  private connected = false;
  private lastDataAt = 0;
  private connecting = false;

  constructor() {
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', () => {
        if (document.visibilityState === 'visible' && this.shouldReconnect) {
          if (!this.isConnected) {
            this.reconnectAttempts = 0;
            this.doConnect();
          } else if (Date.now() - this.lastDataAt > 30_000) {
            this.cleanup();
            this.reconnectAttempts = 0;
            this.doConnect();
          }
        }
      });
    }
  }

  connect() {
    this.shouldReconnect = true;
    this.reconnectAttempts = 0;
    this.connected = false;
    this.lastDataAt = 0;
    this.doConnect();
  }

  private doConnect() {
    if (this.ws?.readyState === WebSocket.OPEN) return;
    if (this.connecting) return;
    this.connecting = true;

    this.cleanup();

    try {
      const url = config.sonicWsUrl;
      this.ws = new WebSocket(url);

      const connectionTimeout = setTimeout(() => {
        if (this.ws?.readyState === WebSocket.CONNECTING) {
          this.ws.close();
        }
      }, 5000);

      this.ws.onopen = () => {
        clearTimeout(connectionTimeout);
        this.connecting = false;
        // Don't mark connected yet — wait for "subscribed" from Rust bot
      };

      this.ws.onmessage = (event) => {
        try {
          const message: SonicWSMessage = JSON.parse(event.data);
          this.lastDataAt = Date.now();

          // Handle pong
          if (message.type === 'pong') {
            if (this.pongTimeout) {
              clearTimeout(this.pongTimeout);
              this.pongTimeout = null;
            }
            return;
          }

          // Handle subscribed confirmation from Rust bot
          if (message.type === 'subscribed' && !this.connected) {
            this.connected = true;
            this.reconnectAttempts = 0;
            this.startHeartbeat();
            this.startStaleCheck();
            this.connectHandlers.forEach((h) => h());
            return;
          }

          // Dispatch data messages
          if (this.connected) {
            this.dispatch(message.type, message.data);
          }
        } catch {
          // Ignore parse errors
        }
      };

      this.ws.onclose = () => {
        clearTimeout(connectionTimeout);
        this.connecting = false;
        const wasConnected = this.connected;
        this.connected = false;
        this.stopHeartbeat();
        this.stopStaleCheck();

        if (wasConnected) {
          this.disconnectHandlers.forEach((h) => h());
        }

        if (this.shouldReconnect) {
          this.attemptReconnect();
        }
      };

      this.ws.onerror = () => {
        clearTimeout(connectionTimeout);
        this.connecting = false;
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
    this.pingInterval = setInterval(() => {
      if (this.ws?.readyState === WebSocket.OPEN) {
        // Rust bot expects {"type":"ping"} and responds with {"type":"pong"}
        this.ws.send(JSON.stringify({ type: 'ping' }));
        this.pongTimeout = setTimeout(() => {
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

  private startStaleCheck() {
    this.stopStaleCheck();
    this.staleCheckInterval = setInterval(() => {
      if (this.connected && this.lastDataAt > 0) {
        if (Date.now() - this.lastDataAt > 60_000) {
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
    this.connected = false;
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
    const delay = Math.min(
      this.reconnectDelay * Math.pow(2, Math.min(this.reconnectAttempts - 1, 5)),
      this.maxReconnectDelay
    );
    this.reconnectTimeout = setTimeout(() => {
      this.doConnect();
    }, delay);
  }

  disconnect() {
    this.shouldReconnect = false;
    this.cleanup();
  }

  subscribe(type: SonicMessageType, handler: MessageHandler): () => void {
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

  private dispatch(type: SonicMessageType, data: unknown) {
    const handlers = this.handlers.get(type);
    if (handlers) {
      handlers.forEach((handler) => {
        try {
          handler(data);
        } catch {
          // Prevent one handler from breaking others
        }
      });
    }
  }

  send(type: string, data: unknown) {
    if (this.ws?.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify({ type, data }));
    }
  }

  get isConnected(): boolean {
    return this.ws?.readyState === WebSocket.OPEN && this.connected;
  }

  get connectionState(): 'connecting' | 'connected' | 'disconnected' | 'reconnecting' {
    if (this.reconnectTimeout) return 'reconnecting';
    if (this.connecting) return 'connecting';
    if (!this.ws) return 'disconnected';
    if (this.ws.readyState === WebSocket.OPEN && this.connected) return 'connected';
    if (this.ws.readyState === WebSocket.CONNECTING) return 'connecting';
    return 'disconnected';
  }

  get reconnectAttemptsCount(): number {
    return this.reconnectAttempts;
  }

  forceReconnect() {
    this.reconnectAttempts = 0;
    this.shouldReconnect = true;
    this.cleanup();
    this.doConnect();
  }
}

export const sonicWsClient = new SonicWebSocketClient();
export type { SonicMessageType, SonicWSMessage };
