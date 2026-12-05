import { defineConfig } from 'vite'
import preact from '@preact/preset-vite'

const gmuxdPort = process.env.VITE_DEV_PROXY_PORT || '8790'

// Vite 6's default build target ('modules').
const BROWSER_TARGET = ['es2020', 'edge88', 'firefox78', 'chrome87', 'safari14']

export default defineConfig({
  plugins: [preact()],
  define: {
    // Baked into the bundle as a literal at build time. Read by
    // home.tsx to render the footer and to compare against the daemon's
    // /v1/health version: a mismatch surfaces the "reload to update"
    // prompt. Release builds MUST pass VERSION (see .goreleaser.yml's
    // before-hook); without it both backend and frontend default to
    // 'dev', which is fine for local dev but would silently break the
    // version-mismatch UX on releases.
    __GMUX_VERSION__: JSON.stringify(process.env.VERSION || 'dev'),
  },
  build: {
    // Vite 7+ raised its default browser floor (chrome111, firefox114,
    // safari16.4), and the CSS minifier follows it: it dropped the
    // -webkit-appearance prefixes and the 100vh fallback and rewrote
    // top/right/bottom/left as inset. Keep Vite 6's old default
    // ('modules') so the supported browsers do not change silently.
    target: BROWSER_TARGET,
    cssTarget: BROWSER_TARGET,
  },
  server: {
    allowedHosts: true,
    proxy: {
      '/v1': {
        target: `http://127.0.0.1:${gmuxdPort}`,
      },
      '/ws': {
        target: `http://127.0.0.1:${gmuxdPort}`,
        ws: true,
      },
    },
  },
})
