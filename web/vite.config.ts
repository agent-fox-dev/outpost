import { fileURLToPath } from 'node:url';
import tailwindcss from '@tailwindcss/vite';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vitest/config';

/** `@/` names the UI's own source, as the design system's components import it. */
export const webAlias = { '@': fileURLToPath(new URL('./src', import.meta.url)) };

// The UI is served by `outpost serve` under /ui/, from internal/web/dist,
// which the Go build embeds; the tests run in Node.
export default defineConfig({
  base: '/ui/',
  plugins: [react(), tailwindcss()],
  resolve: { alias: webAlias },
  build: {
    outDir: fileURLToPath(new URL('../internal/web/dist', import.meta.url)),
    emptyOutDir: true,
  },
  test: { include: ['src/**/*.test.ts', 'scripts/**/*.test.ts'], environment: 'node' },
});
