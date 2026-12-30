import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import { tanstackRouter } from "@tanstack/router-plugin/vite";

export default defineConfig(({ mode }) => {
  const target = mode === "server" ? "server" : "local";
  return {
    resolve: { alias: { "@": new URL("./src", import.meta.url).pathname } },
    plugins: [
      tanstackRouter({
        target: "react",
        routesDirectory: "./src/routes",
        generatedRouteTree: "./src/route-tree.gen.ts",
        routeFileIgnorePattern: "(\\.test\\.tsx?|\\.css)$",
        autoCodeSplitting: mode !== "test",
        quoteStyle: "double",
        semicolons: true,
        disableLogging: mode === "test",
      }),
      react(),
      tailwindcss(),
    ],
    define:
      mode === "test"
        ? {}
        : {
            __TOKENHUB_EDITION__: JSON.stringify(target),
          },
    build: {
      outDir: target === "server" ? "serverdist/dist" : "localdist/dist",
      emptyOutDir: true,
    },
    server: {
      host: "127.0.0.1",
      port: 5173,
      strictPort: true,
      proxy: {
        "/api": {
          target: "http://127.0.0.1:5602",
          changeOrigin: true,
          headers: { Origin: "http://127.0.0.1:5602" },
        },
      },
    },
  };
});
