import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import path from "path";

export default defineConfig(({ mode }) => ({
  plugins: [react()],
  resolve: {
    alias: {
      "@": path.resolve(__dirname, "./src"),
    },
  },
  build: {
    outDir: "dist",
    sourcemap: false,
  },
  // Vite preview inherits server.proxy by default. Browser fixtures must
  // never send unmocked API requests to a developer's running instance.
  preview: mode === "playwright" ? { proxy: {} } : undefined,
  server: {
    port: 5173,
    proxy: {
      "/v1": "http://localhost:8080",
      "/auth": "http://localhost:8080",
      "/health": "http://localhost:8080",
      "/mcp": "http://localhost:8080",
    },
  },
}));
