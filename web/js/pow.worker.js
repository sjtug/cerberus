import { openContext, search } from './pow.search.js';

const HASHWX_COMPILED = 1;

addEventListener('message', (event) => {
  // NOTE errors are not bubbled up if you change this to async
  const hwx = new WebAssembly.Instance(event.data.wasmModule, {}).exports;
  const { ctx, make: setSeed } = openContext(hwx, HASHWX_COMPILED);
  const reg = hwx.hashwx_registers(ctx);
  const mem = hwx.hashwx_memory(ctx);
  // The hash comes back as a signed i64; limit <= 2^63 since difficulty >= 1.
  const limit = 1n << BigInt(64 - event.data.difficulty);
  let exec;

  search({
    // Each seed yields a new WebAssembly module implementing that hash function.
    make(seed) {
      setSeed(seed);
      const code = new Uint8Array(hwx.memory.buffer, hwx.hashwx_module(ctx), hwx.hashwx_module_size(ctx));
      exec = new WebAssembly.Instance(new WebAssembly.Module(code), { env: { memory: hwx.memory } }).exports.exec;
    },
    exec(nonce) {
      hwx.hashwx_exec_begin(ctx, BigInt(nonce));
      exec(reg, mem);
      const hash = hwx.hashwx_exec_final(ctx);
      return hash >= 0n && hash < limit ? hash : null;
    },
  }, event.data);
});
