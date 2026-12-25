import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { defineConfig } from 'vite'
import tailwindcss from '@tailwindcss/vite'
import { imagetools } from 'vite-imagetools'

const hashwxDist = fileURLToPath(new URL('../internal/hashwx/dist', import.meta.url))

// Inline workers hide their modules from the parent build, so they are matched by id.
// pow.worker.js has no HashWX module either: it receives the compiled hashwx.wasm.
const usesHashwx = (chunk) =>
    chunk.moduleIds.some((id) => id.startsWith(hashwxDist) || /\/pow(\.js)?\.worker\.js(\?|$)/.test(id))

const packageNotice = (root) => {
    const { name, version, license } = JSON.parse(readFileSync(join(root, 'package.json'), 'utf8'))
    const licenseFile = readdirSync(root).find((f) => /^licen[cs]e/i.test(f))
    const copyright = licenseFile && readFileSync(join(root, licenseFile), 'utf8').match(/^.*copyright.*$/im)?.[0].trim()
    return `${name} ${version}${copyright ? `, ${copyright}` : ''}, is released under the ${license} License.`
}

const thirdPartyNotices = (chunk) => {
    const roots = new Set(chunk.moduleIds.map((id) => /^(.*\/node_modules\/(?:@[^/]+\/)?[^/]+)\//.exec(id)?.[1]).filter(Boolean))
    return [...roots].sort().map(packageNotice)
}

// LibreJS blocks nontrivial scripts it cannot recognize as free. A @licstart block may
// name several licenses but only recognizes Expat by its full text, so MIT-only chunks
// use the magnet form instead.
const licenseBanner = (chunk) => {
    const cerberus = 'Cerberus <https://github.com/sjtug/cerberus> is released under the Expat (MIT) License.'
    const notices = thirdPartyNotices(chunk)
    if (!usesHashwx(chunk)) {
        return ['// @license magnet:?xt=urn:btih:d3d9a9a6595521f9666a5e94cc830dab83b65699&dn=expat.txt Expat',
            ...[cerberus, ...notices].map((line) => `// ${line}`)].join('\n')
    }
    return [
        '/* @licstart The following is the entire license notice for the JavaScript code in this file.',
        '',
        cerberus,
        ...(notices.length ? ['', 'This file includes:', ...notices.map((line) => `- ${line}`)] : []),
        '',
        'This file also uses HashWX <https://github.com/tevador/hashwx>,',
        'Copyright (C) 2020-2026 tevador <tevador@gmail.com>.',
        'HashWX is free software: you can redistribute it and/or modify it under the terms of the',
        'GNU Lesser General Public License as published by the Free Software Foundation, either',
        'version 3 of the License, or (at your option) any later version.',
        'See <https://www.gnu.org/licenses/lgpl-3.0.html>.',
        '',
        '@licend The above is the entire license notice for the JavaScript code in this file.',
    ].join('\n * ').replace(/ \n/g, '\n') + '\n */'
}

// Added after minification so it cannot be stripped.
const licenseOutput = {
    postBanner: licenseBanner,
    postFooter: (chunk) => (usesHashwx(chunk) ? '' : '// @license-end'),
}

// Lossless alpha, the default, would more than double the size of the mascots.
const alphaQuality = (config) =>
    config.alphaQuality && ((_state, image) => image.webp({ alphaQuality: Number(config.alphaQuality) }))

export default defineConfig({
    plugins: [
        tailwindcss(),
        imagetools({
            // Mascots are shown at up to 256 CSS pixels.
            defaultDirectives: new URLSearchParams({ w: '512', format: 'webp', quality: '65', effort: 'max', alphaQuality: '60' }),
            extendTransforms: (builtins) => [...builtins, alphaQuality],
        }),
    ],
    resolve: {
        alias: {
            'hashwx-dist': hashwxDist,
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
            ],
            output: licenseOutput,
        }
    },
    worker: {
        rolldownOptions: {
            output: licenseOutput,
        },
    },
})