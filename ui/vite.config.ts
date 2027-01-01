import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import path from 'path'

// https://vite.dev/config/
export default defineConfig(async ({ mode }) => {
  const mock = mode === 'mock'
  return {
    plugins: [react(), tailwindcss(), mock && (await import('./vite.mock.ts')).mockServer()],
    resolve: {
      alias: {
        '@': path.resolve(import.meta.dirname, './src'),
      },
    },
    build: {
      outDir: mock ? 'dist-mock' : 'dist',
    },
    server: {
      host: '0.0.0.0', // Listen on all interfaces
      port: 3001, // Different port for local dev testing (outside k8s)
      strictPort: false, // Allow fallback to next available port
      proxy: mock
        ? undefined
        : {
            // Proxy API requests to the backend server
            '/api': {
              target: 'http://localhost:8080',
              changeOrigin: true,
            },
          },
    },
    preview: {
      port: 3001,
    },
  }
})
