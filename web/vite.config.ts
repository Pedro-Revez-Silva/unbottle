import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

const api = process.env.UNBOTTLE_API ?? "http://127.0.0.1:7420";

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      "/api": { target: api, changeOrigin: true },
      "/media": { target: api, changeOrigin: true },
    },
  },
  worker: { format: "es" },
});
