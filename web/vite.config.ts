import vue from '@vitejs/plugin-vue'
import { defineConfig, type Plugin } from 'vite'

const api = process.env.BENTO_URL ?? 'http://localhost:8080'

// The mock answers over real HTTP from the dev server, so no line of it can end
// up in the bundle and the app runs the same code it runs in production.
function mockApi(): Plugin {
  return {
    name: 'bento-mock-api',
    apply: 'serve',
    async configureServer(server) {
      const { mockMiddleware } = await import('./mock/server.ts')
      server.middlewares.use(mockMiddleware())
    },
  }
}

export default defineConfig(({ mode }) => ({
  plugins: [vue(), ...(mode === 'mock' ? [mockApi()] : [])],
  build: {
    outDir: '../internal/web/dist',
    // Clears old hashed assets. public/.gitkeep is copied back, so Go's embed always finds a file.
    emptyOutDir: true,
    // The page's content policy allows no data: fonts or scripts.
    assetsInlineLimit: 0,
  },
  server: {
    port: 5173,
    proxy: mode === 'mock' ? undefined : { '/api': api, '/auth': api },
  },
}))
