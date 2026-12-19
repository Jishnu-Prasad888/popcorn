/// <reference types="vitest/config" />
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

// In development the Vite dev server proxies API traffic to the Go backend,
// so the frontend uses same-origin /api/v1 URLs in every environment.
const apiTarget = process.env.POPCORN_API_TARGET ?? 'http://127.0.0.1:8045';

/**
 * The fonts ship as woff2 and woff. Every browser that can run this app reads
 * woff2, so the woff copies would only make the binary bigger.
 */
const woff2Only = {
  postcssPlugin: 'woff2-only',
  Declaration: {
    src(decl: { value: string }) {
      decl.value = decl.value.replace(/,\s*url\([^)]*\.woff\)\s*format\((['"])woff\1\)/g, '');
    },
  },
};

export default defineConfig({
  plugins: [react()],
  css: { postcss: { plugins: [woff2Only] } },
  server: {
    host: '0.0.0.0',
    port: 5173,
    proxy: {
      '/api': {
        target: apiTarget,
        changeOrigin: true,
      },
    },
  },
  build: {
    outDir: 'dist',
    // Maps are written for debugging but not referenced from the bundles, so
    // they can stay out of the embedded binary without browsers asking for
    // them.
    sourcemap: 'hidden',
  },
  test: {
    environment: 'jsdom',
    globals: true,
    setupFiles: ['./src/test/setup.ts'],
    css: false,
    // Comfortably above the 5s `asyncUtilTimeout` the setup file configures, so
    // a genuinely missing element is reported by the assertion that wanted it
    // rather than by a bare test timeout.
    testTimeout: 15_000,
  },
});
