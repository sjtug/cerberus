import PowWorker from './pow.worker.js?worker&inline';
import wasmUrl from "hashwx-dist/hashwx.wasm?url";

const STOP_TIMEOUT_MS = 1000;

export default async function process(
  data,
  difficulty,
  signal = null,
  progressCallback = null,
  fallbackCallback = null,
  threads = (navigator.hardwareConcurrency || 1),
) {
  const workers = [];
  // Workers close themselves: Safari's terminate() does not interrupt a running WebAssembly loop.
  const stopWorkers = () => workers.splice(0).forEach((worker) => {
    worker.onmessage = null;
    worker.onerror = null;
    worker.postMessage('stop');
    setTimeout(() => worker.terminate(), STOP_TIMEOUT_MS);
  });
  const runWorkers = (WorkerClass, message) => Promise.race(
    Array(threads).fill(0).map((i, idx) => new Promise((resolve, reject) => {
      const worker = new WorkerClass();
      worker.onmessage = ({ data }) => (typeof data === "number" ? progressCallback : resolve)?.(data);
      worker.onerror = reject;
      worker.postMessage({
        ...message,
        data,
        difficulty,
        nonce: idx,
        threads,
      });
      signal?.addEventListener("abort", () => reject(new Error("PoW aborted")), { once: true });
      workers.push(worker);
    }))
  );

  if (typeof BigInt === "undefined") {
    throw new Error("BigInt is unavailable; please update your browser");
  }

  try {
    if (typeof WebAssembly !== "undefined") {
      try {
        // Compiled once here and shared; workers only instantiate it.
        const wasmModule = await WebAssembly.compile(await (await fetch(wasmUrl)).arrayBuffer());
        return await runWorkers(PowWorker, { wasmModule });
      } catch (error) {
        stopWorkers();
        if (signal?.aborted) {
          throw error;
        }
        fallbackCallback?.(error);
      }
    } else {
      fallbackCallback?.(new Error("WebAssembly is unavailable"));
    }

    // Loaded on demand: the wasm2js build is several times larger than hashwx.wasm.
    const { default: PowJsWorker } = await import('./pow.js.worker.js?worker&inline');
    return await runWorkers(PowJsWorker, {});
  } finally {
    stopWorkers();
  }
}
