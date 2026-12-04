import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

// The console is served by the gateway under /_gcp-local/, and the build
// goes where pkg/console embeds it. `npm run dev` proxies the API to a
// running gcp-local (GCP_LOCAL_GATEWAY, default http://localhost:9000).
export default defineConfig({
  base: "/_gcp-local/",
  plugins: [react()],
  build: { outDir: "../pkg/console/dist", emptyOutDir: true, chunkSizeWarningLimit: 1500 },
  server: {
    proxy: { "/_gcp-local/api": process.env.GCP_LOCAL_GATEWAY || "http://localhost:9000" },
  },
  test: { include: ["src/**/*.test.ts"] },
});
