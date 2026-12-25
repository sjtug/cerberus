import { fileURLToPath } from 'node:url'
import { defineConfig } from 'vite'
import tailwindcss from '@tailwindcss/vite'
import { ViteImageOptimizer } from 'vite-plugin-image-optimizer'

export default defineConfig({
    plugins: [
        tailwindcss(),
        ViteImageOptimizer({
            test: /\.png$/i,
            png: {
                quality: 20,
                palette: true,
            },
        }),
    ],
    resolve: {
        alias: {
            'hashwx-dist': fileURLToPath(new URL('../internal/hashwx/dist', import.meta.url)),
        },
    },
    base: "",
    build: {
        manifest: true,
        // The JS fallback must also run in browsers older than Vite's default target, which CSS keeps.
        target: 'es2020',
        cssTarget: ['chrome111', 'edge111', 'firefox114', 'safari16.4'],
        rolldownOptions: {
            input: [
                "./js/main.mjs",
                "./js/assets.mjs",
                "./global.css",
            ]
        }
    },
})