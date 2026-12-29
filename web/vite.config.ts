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
          includeDependenciesRecursively: false,
          groups: [
            {
              name: 'vendor-codemirror',
              test: /[\\/]node_modules[\\/](@codemirror|@lezer|@uiw\/react-codemirror|yaml)[\\/]/,
            },
            {
              name: 'vendor-tiptap',
              test: /[\\/]node_modules[\\/](@tiptap|prosemirror-|orderedmap|rope-sequence|w3c-keyname)[\\/]/,
            },
            {
              name: 'vendor-charts',
              test: /[\\/]node_modules[\\/](recharts|d3-|victory-vendor|@reduxjs\/toolkit|redux|react-redux|reselect)[\\/]/,
            },
            {
              name: 'vendor-markdown',
              test: /[\\/]node_modules[\\/](highlight\.js|react-markdown|remark-|rehype-|unified|mdast-|micromark|hast-|unist-|vfile)[\\/]/,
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
