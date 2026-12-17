import { defineConfig, loadEnv } from 'vite'
import react from '@vitejs/plugin-react'

// https://vite.dev/config/
export default defineConfig(({ mode }) => {
  const envDir = '../..'
  const env = loadEnv(mode, envDir, '')
  const webappPort = Number.parseInt(env.CONSOLE_WEBAPP_PORT || '', 10) || 5173
  const consoleApiPort = env.CONSOLE_API_PORT || '8090'
  const consoleApiUrl = env.CONSOLE_API_URL || ''

  return {
    envDir,
    plugins: [react()],
    define: {
      'import.meta.env.VITE_CONSOLE_API_URL': JSON.stringify(consoleApiUrl),
      'import.meta.env.VITE_CONSOLE_API_PORT': JSON.stringify(consoleApiPort),
    },
    server: {
      port: webappPort,
      proxy: {
        // The dev proxy only grants access from a loopback browser on this Vite port.
        '/console/api/v1/api-products': {
          target: `http://127.0.0.1:${consoleApiPort}`,
          configure(proxy) {
            proxy.on('proxyReq', (out, req) => {
              out.removeHeader('X-Console-Proxy')
              const token = process.env.CONSOLE_PRODUCT_PROXY_TOKEN
              const origin = process.env.CONSOLE_PRODUCT_ORIGIN
              const peer = req.socket.remoteAddress || ''
              if (token && ['127.0.0.1', '::1', '::ffff:127.0.0.1'].includes(peer)
                && origin === `http://${req.headers.host}`
                && [`http://localhost:${webappPort}`, `http://127.0.0.1:${webappPort}`].includes(origin)) {
                out.setHeader('X-Console-Proxy', token)
              }
            })
          },
        },
        '/console/api': {
          target: `http://127.0.0.1:${consoleApiPort}`,
          changeOrigin: true,
        },
      },
      allowedHosts: [
        'console.eigenflux.ai'
      ]
    },
  }
})
