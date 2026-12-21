import fs from 'node:fs'
import path from 'node:path'
import { defineConfig, type Plugin } from 'vitest/config'
import react from '@vitejs/plugin-react'

/**
 * Vitest 默认关闭 CSS 处理（css: false），会一并拦截 `.css?raw` 原始文本导入。
 * 此插件仅对 `.css?raw` 还原 Vite 原生文本加载语义，避免测试期引入完整 PostCSS/Tailwind 编译。
 */
const rawCssPlugin: Plugin = {
  name: 'vitest-raw-css',
  enforce: 'pre',
  async resolveId(source, importer, options) {
    if (!source.endsWith('.css?raw')) return null
    const cleanSource = source.slice(0, -4)
    const resolved = await this.resolve(cleanSource, importer, { ...options, skipSelf: true })
    if (!resolved) return null
    return `\0vitest-raw-css:${resolved.id}.raw`
  },
  load(id) {
    if (!id.startsWith('\0vitest-raw-css:') || !id.endsWith('.raw')) return null
    const filePath = id.slice('\0vitest-raw-css:'.length, -'.raw'.length)
    const content = fs.readFileSync(filePath, 'utf8')
    return `export default ${JSON.stringify(content)}`
  },
}

export default defineConfig({
  plugins: [rawCssPlugin, react()],
  resolve: {
    alias: {
      '@': path.resolve(__dirname, 'src'),
    },
  },
  test: {
    environment: 'jsdom',
    globals: true,
    testTimeout: 15000,
    setupFiles: ['./tests/setup.ts'],
    include: ['tests/**/*.test.{ts,tsx}', 'src/**/*.test.{ts,tsx}'],
  },
})
