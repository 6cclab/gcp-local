import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

// The console is served by the gateway under /_local-stack/, and the build
// goes where pkg/console embeds it. `npm run dev` proxies the API to a
// running local-stack (LOCAL_STACK_GATEWAY, default http://localhost:9000).
export default defineConfig({
  base: "/_local-stack/",
  plugins: [react()],
  build: { outDir: "../pkg/console/dist", emptyOutDir: true, chunkSizeWarningLimit: 1500 },
  server: {
    proxy: { "/_local-stack/api": process.env.LOCAL_STACK_GATEWAY || "http://localhost:9000" },
  },
  test: { include: ["src/**/*.test.ts"] },
});
