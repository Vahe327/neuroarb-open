import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import path from 'path';

export default defineConfig(({ mode }) => ({
  plugins: [react()],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, './src'),
    },
  },
  server: {
    port: 3000,
    host: true,
  },
  build: {
    outDir: 'dist',
    // Disable source maps in production to prevent exposing source code
    // Use 'hidden' if error tracking (e.g. Sentry) needs them server-side
    sourcemap: mode === 'development',
  },
  // Strip console.log and debugger in production builds
  esbuild: {
    drop: mode === 'production' ? ['console', 'debugger'] : [],
  },
}));
