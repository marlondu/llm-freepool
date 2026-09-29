import { fileURLToPath, URL } from 'node:url'
import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

// base 必须与网关的控制台挂载点一致。产物里引用的资源路径是绝对路径
// `/admin/assets/index-<hash>.js`，而 internal/web 的 handler 正是剥掉 `/admin`
// 前缀后从 embed 的文件系统里取的——这个配合是实测过的，见
// docs/requirements-20260929.md §2.3。
export default defineConfig({
  plugins: [vue()],
  base: '/admin/',
  build: {
    // 输出到 Go 包目录内，不是 web/dist。原因：go:embed 只能嵌入**自己包目录**下的
    // 文件，够不到 ../../web/dist。另一种做法是构建后把 dist 复制过去，但那是
    // 一个**静默的陈旧产物**陷阱——忘了复制时二进制嵌的是上一版，而构建不报错。
    // 让构建直接落到 embed 源头上，这个失败模式就不存在了。
    outDir: '../internal/web/dist',
    assetsDir: 'assets',
    // 与网关支持的浏览器下限对齐，而不是 Vite 的默认 esnext。
    target: 'es2020',
    // 产物清单写进 dist/，部署时能对照二进制里到底嵌了哪一版。
    manifest: true,
    // 哈希文件名 + 不清空 dist 之外的任何东西。空 distDir 由下面的 emptyOutDir 保证。
    emptyOutDir: true,
  },
  resolve: {
    alias: { '@': fileURLToPath(new URL('./src', import.meta.url)) },
  },
  server: {
    // 本地调试用：Vite 自己起服务并把 API 代理到网关。
    // 控制台在 127.0.0.1:8787，跑网关时用这个把 /admin/api 转发过去，
    // 免得为改前端反复重编二进制。
    proxy: {
      '/admin/api': { target: 'http://127.0.0.1:8787', changeOrigin: false },
    },
  },
})
