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
    },
  },
  build: {
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            {
              name: 'vendor-core',
              priority: 30,
              test: /[\\/]node_modules[\\/](react|react-dom|scheduler|use-sync-external-store|clsx|tailwind-merge|class-variance-authority|@tanstack[\\/](react-query|query-core|react-router|router-core|history|react-store|store)|react-intl|@formatjs[\\/][^\\/]+|intl-messageformat)[\\/]/,
            },
            {
              name: 'icons-shared',
              priority: 26,
              minShareCount: 4,
              test: /[\\/]node_modules[\\/]lucide-react[\\/]dist[\\/]esm[\\/]icons[\\/]/,
            },
            {
              name: 'entry-ui',
              priority: 25,
              test: /[\\/](node_modules[\\/](@floating-ui|@base-ui[\\/]react[\\/]esm[\\/](utils|internals|floating-ui-react|merge-props|use-render|direction-provider|csp-provider|menu|tooltip|collapsible|separator)|@base-ui[\\/]utils|lucide-react[\\/]dist[\\/]esm[\\/]icons[\\/]search\.m?js)[\\/]?|src[\\/](app[\\/](?:lazy-route|route-preload)\.tsx?$|shared[\\/](api[\\/]client\.ts|i18n[\\/](index|context|formatters|I18nProvider)\.tsx?$|lib[\\/]|navigation[\\/](?!placeholder-icons\.ts$)|icons[\\/]product-icons\.tsx$|ui[\\/](button|skeleton|tooltip|dropdown-menu|collapsible|empty|optional-lazy-boundary|separator|sidebar)\.tsx$)))/,
            },
            {
              name: 'ui-shared',
              priority: 20,
              minShareCount: 2,
              test: /[\\/]src[\\/]shared[\\/]ui[\\/](alert|badge|card|dialog|field|input|label|metric-strip|popover|resource-list-pagination|resource-page-header|resource-table|select|table|textarea)\.tsx$/,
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
