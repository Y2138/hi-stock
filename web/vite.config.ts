// web/ 独立 Vite 工程：正式产物输出 backend/public/app/（gitignored，由 Go 后端托管）
import { fileURLToPath } from "node:url";
import path from "node:path";
import { defineConfig } from "vite";
import vue from "@vitejs/plugin-vue";
import tailwindcss from "@tailwindcss/vite";

const here = path.dirname(fileURLToPath(import.meta.url));

export default defineConfig({
  root: here,
  // Tailwind 只在管理页局部引入（不启用 preflight），避免全局重置影响行情等旧页面。
  plugins: [vue(), tailwindcss()],
  base: "/",
  build: {
    // 默认构建到独立目录：验收构建不会覆盖线上静态目录。
    // 正式发布时用 WEB_BUILD_TARGET=prod 才写 backend/public/app。
    outDir: process.env.WEB_BUILD_TARGET === "prod"
      ? path.resolve(here, "..", "backend", "public", "app")
      : path.resolve(here, "dist"),
    emptyOutDir: true,
  },
  server: {
    port: 5173,
    proxy: {
      "/api": {
        target: "http://127.0.0.1:8899",
        changeOrigin: false,
      },
    },
  },
});
