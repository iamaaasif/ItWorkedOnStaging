import react from '@vitejs/plugin-react'
import { defineConfig } from 'vite'

export default defineConfig({
  plugins: [react()],
  build: { emptyOutDir: true, assetsInlineLimit: 0 },
  // `make dev` runs the Go server on 8080 next to this one.
  server: { proxy: { '/api': { target: 'http://127.0.0.1:8080', ws: true } } },
})
