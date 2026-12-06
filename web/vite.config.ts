import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import { fileURLToPath } from "node:url";

// Both binaries serve the built files under /_console/ and the app's pages
// under their own prefix (/_gcp-local/, /_aws-local/); the build goes where
// pkg/console embeds it. `npm run dev` proxies each console's API to a
// running gcp-local (GCP_LOCAL_GATEWAY, default http://localhost:9000) or
// aws-local (AWS_LOCAL_ENDPOINT, default http://localhost:4566).
export default defineConfig({
  base: "/_console/",
  plugins: [react(), tailwindcss()],
  resolve: { alias: { "@": fileURLToPath(new URL("./src", import.meta.url)) } },
  build: { outDir: "../pkg/console/dist", emptyOutDir: true, chunkSizeWarningLimit: 1500 },
  server: {
    proxy: {
      "/_gcp-local/api": process.env.GCP_LOCAL_GATEWAY || "http://localhost:9000",
      "/_aws-local/api": process.env.AWS_LOCAL_ENDPOINT || "http://localhost:4566",
    },
  },
  test: { include: ["src/**/*.test.ts"] },
});
