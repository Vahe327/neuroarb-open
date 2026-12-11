interface Config {
  apiUrl: string;
  wsUrl: string;
  sonicWsUrl: string;
  appName: string;
  version: string;
}

// Development fallbacks - only used when env vars are not set in dev mode
const DEV_API_URL = 'http://localhost:8080/api/v1';
const DEV_WS_URL = 'ws://localhost:8080/api/v1/ws';
const DEV_SONIC_WS_URL = 'ws://localhost:8082/ws';

/**
 * Derive API and WS URLs that work both in dev (localhost) and production
 * (behind nginx reverse proxy on any domain).
 *
 * Production: use relative "/api/v1" for HTTP and auto-detect ws(s)://host/api/v1/ws
 * Development: use localhost:8080 directly
 */
function resolveApiUrl(): string {
  const env = import.meta.env.VITE_API_URL;
  if (import.meta.env.DEV) {
    return env || DEV_API_URL;
  }
  // Production: prefer relative path so it works on any domain via nginx proxy
  if (!env || env.includes('localhost')) {
    return '/api/v1';
  }
  return env;
}

function resolveWsUrl(): string {
  const env = import.meta.env.VITE_WS_URL;
  if (import.meta.env.DEV) {
    return env || DEV_WS_URL;
  }
  // Production: auto-detect protocol and host from current page
  if (!env || env.includes('localhost')) {
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    return `${proto}//${window.location.host}/api/v1/ws`;
  }
  return env;
}

function resolveSonicWsUrl(): string {
  const env = import.meta.env.VITE_SONIC_WS_URL;
  if (import.meta.env.DEV) {
    return env || DEV_SONIC_WS_URL;
  }
  if (!env || env.includes('localhost')) {
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    return `${proto}//${window.location.host}/api/sonic/ws`;
  }
  return env;
}

export const config: Config = {
  apiUrl: resolveApiUrl(),
  wsUrl: resolveWsUrl(),
  sonicWsUrl: resolveSonicWsUrl(),
  appName: import.meta.env.VITE_APP_NAME || 'NeuroArb',
  version: import.meta.env.VITE_VERSION || '1.0.0',
};

// Type-safe environment check
export const isDev = import.meta.env.DEV;
export const isProd = import.meta.env.PROD;
