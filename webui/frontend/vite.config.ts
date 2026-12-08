import { resolve } from 'node:path';
import { defineConfig } from 'vite';

// The build goes to ../dist, which the Go package embeds. The nonce placeholder is replaced by the Go handler with a
// fresh value on every page load (see webui.go); keep the two in sync.
export default defineConfig({
  base: '/',
  html: { cspNonce: 'WEBUI_CSP_NONCE' },
  server: {
    proxy: {
      '/v1': {
        target: process.env.WEBUI_BACKEND ?? 'http://127.0.0.1:7681',
        ws: true,
      },
    },
  },
  build: {
    outDir: '../dist',
    emptyOutDir: true,
    target: 'es2022',
    modulePreload: { polyfill: false },
    assetsInlineLimit: 0,
    rollupOptions: {
      input: {
        main: resolve(import.meta.dirname, 'index.html'),
        window: resolve(import.meta.dirname, 'window.html'),
      },
    },
  },
});
