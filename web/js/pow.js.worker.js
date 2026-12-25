// Pure JS PoW worker (fallback when WebAssembly is unavailable)
import * as hwx from 'hashwx-dist/hashwx.mjs';
import { openContext, search, serve } from './pow.search.js';

const HASHWX_INTERPRETED = 0;

serve(async (job) => {
  const { ctx, make } = openContext(hwx, HASHWX_INTERPRETED);
  // Test the two hash words so a BigInt is built only for a solution.
  const { difficulty } = job;
  const hiLimit = 2 ** Math.max(32 - difficulty, 0);
  const loLimit = 2 ** Math.min(64 - difficulty, 32);

  await search({
    make,
    // wasm2js splits the i64 nonce into (low, high) and returns the high word via getTempRet0.
    exec(nonce) {
      const lo = hwx.hashwx_exec(ctx, nonce >>> 0, Math.floor(nonce / 2 ** 32)) >>> 0;
      const hi = hwx.getTempRet0() >>> 0;
      return hi < hiLimit && lo < loLimit ? (BigInt(hi) << 32n) | BigInt(lo) : null;
    },
  }, job);
});
