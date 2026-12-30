import tailwindcss from '@tailwindcss/vite';
import react from '@vitejs/plugin-react';
import { fileURLToPath, URL } from 'node:url';
import { defineConfig } from 'vite';
import { harnessPlugin } from './harness-plugin';

const backendTarget = process.env.VITE_API_PROXY_TARGET ?? 'http://127.0.0.1:38080';

export default defineConfig({
  plugins: [harnessPlugin(), react(), tailwindcss()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
      luxon: fileURLToPath(new URL('./node_modules/luxon/build/es6/luxon.mjs', import.meta.url)),
    },
  },
  build: {
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            { name: 'shared', test: /\/src\//, minShareCount: 10 },
            {
              name: 'vendor-react',
              test: /node_modules\/(react|react-dom|scheduler|react-is)\//,
              priority: 40,
            },
            {
              name: 'vendor-tanstack',
              test: /node_modules\/@tanstack\//,
              priority: 35,
            },
            {
              name: 'vendor-ui',
              test: /node_modules\/(@base-ui|@floating-ui|@shadcn|lucide-react|sonner|cmdk|clsx|tailwind-merge|class-variance-authority|input-otp)\//,
              priority: 30,
            },
            {
              name: 'vendor-anthropic',
              test: /node_modules\/@anthropic-ai\/sdk\//,
              priority: 30,
            },
            {
              name: 'vendor-zod',
              test: /node_modules\/zod\//,
              priority: 30,
            },
            {
              name: 'vendor-intl',
              test: /node_modules\/(react-intl|@formatjs|intl-messageformat)\//,
              priority: 30,
            },
            {
              name: 'vendor-markdown',
              test: /node_modules\/(react-markdown|remark-|micromark|mdast-|hast-|unist-|unified|vfile|property-information)\//,
              priority: 25,
            },
            {
              name: 'vendor-hljs',
              test: /node_modules\/highlight\.js\//,
              priority: 25,
            },
            {
              name: 'vendor-yaml',
              test: /node_modules\/yaml\//,
              priority: 25,
            },
            {
              name: 'vendor-schedule',
              test: /node_modules\/(luxon|cron-parser)\//,
              priority: 25,
            },
            {
              name: 'vendor-diff',
              test: /node_modules\/(diff|anser)\//,
              priority: 25,
            },
          ],
        },
      },
    },
  },
  server: {
    allowedHosts: ['oma.duck.ai', '.localhost'],
    proxy: {
      '/api': {
        target: backendTarget,
        changeOrigin: true,
      },
      '/v1': {
        target: backendTarget,
        changeOrigin: false,
      },
      '/auth': {
        target: backendTarget,
        changeOrigin: true,
      },
      '/oauth': {
        target: backendTarget,
        changeOrigin: true,
      },
      '/web-api': {
        target: backendTarget,
        changeOrigin: true,
      },
    },
  },
});
