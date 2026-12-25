import { blake3Hash } from './blake3.js';

// Must match noncesPerSeedLog2 in directives/common.go.
const NONCES_PER_SEED = 1 << 16;
// Must match core.SolutionBits.
const MAX_SOLUTION = 2 ** 48;
const REPORT_INTERVAL_MS = 100;

const { port1, port2 } = new MessageChannel();
// Lets a pending 'stop' message in; unlike setTimeout, not clamped to 4ms.
const yieldToEvents = () => new Promise((resolve) => {
  port1.onmessage = resolve;
  port2.postMessage(null);
});

/**
 * Run `start` on the job posted by pow.mjs until it finishes or 'stop' is posted.
 * @param {(job: object) => Promise<void>} start
 */
export function serve(start) {
  addEventListener('message', ({ data }) => {
    if (data === 'stop') {
      close();
      return;
    }
    // Rejections do not reach the parent's onerror; exceptions do.
    start(data).catch((error) => setTimeout(() => { throw error; }));
  });
}

// seed = blake3(salt || u64le(batch)); batch stays below 2^32.
function seedFor(salt, batch) {
  const input = new Uint8Array(salt.length + 8);
  input.set(salt);
  new DataView(input.buffer).setUint32(salt.length, batch, true);
  return blake3Hash(input);
}

/**
 * Allocate a HashWX context on the exports of hashwx.wasm or its wasm2js build.
 * @returns {{ctx: number, make: (seed: Uint8Array) => void}}
 */
export function openContext(hwx, type) {
  hwx._initialize();
  const ctx = hwx.hashwx_alloc(type);
  if (ctx <= 0) {
    throw new Error("Failed to allocate HashWX context");
  }
  const seedPtr = hwx.hashwx_seed(ctx);
  return {
    ctx,
    make(seed) {
      new Uint8Array(hwx.memory.buffer, seedPtr, seed.length).set(seed);
      hwx.hashwx_make(ctx, seedPtr);
    },
  };
}

/**
 * Search for a solution whose HashWX output has `difficulty` leading zero bits.
 * Each thread takes every `threads`-th seed, starting from its own index.
 * @param {{make: (seed: Uint8Array) => void, exec: (nonce: number) => bigint | null}} backend
 *   `exec` returns the hash only if it meets the difficulty.
 */
export async function search(backend, { data, nonce: threadId, threads }) {
  const salt = blake3Hash(new TextEncoder().encode(data));
  let pending = 0;
  let lastReport = performance.now();

  for (let batch = threadId; batch < MAX_SOLUTION / NONCES_PER_SEED; batch += threads) {
    backend.make(seedFor(salt, batch));
    const base = batch * NONCES_PER_SEED;
    for (let i = 0; i < NONCES_PER_SEED; i++) {
      const hash = backend.exec(base + i);
      pending++;
      if (hash !== null) {
        postMessage(pending);
        postMessage({ hash: hash.toString(16).padStart(16, '0'), nonce: base + i });
        return;
      }
      if ((pending & 255) === 0) {
        const now = performance.now();
        if (now - lastReport >= REPORT_INTERVAL_MS) {
          postMessage(pending);
          pending = 0;
          await yieldToEvents();
          lastReport = performance.now();
        }
      }
    }
  }
}
