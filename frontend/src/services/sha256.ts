import { hashBlobStreaming, hashSliceProof } from './sha256Core';
import type { WorkerRequest, WorkerResponse } from './sha256.worker';

/**
 * 前端 SHA-256 调度门面：
 * 浏览器环境默认在独立 Web Worker 后台线程中运行 hash-wasm 流式哈希（零拷贝传递 File/Blob 句柄，完全不阻塞 UI 主线程）；
 * 无 Worker 环境（如 Node 单测或受限环境）自动降级到当前线程流式执行。
 */
interface PendingJob {
  resolve: (hex: string) => void;
  reject: (reason: unknown) => void;
  cleanup: () => void;
}

let sharedWorker: Worker | null | undefined;
let nextJobId = 1;
const pendingJobs = new Map<number, PendingJob>();

function getOrCreateWorker(): Worker | null {
  if (sharedWorker !== undefined) return sharedWorker;
  if (typeof Worker === 'undefined') {
    sharedWorker = null;
    return null;
  }
  try {
    const worker = new Worker(new URL('./sha256.worker.ts', import.meta.url), { type: 'module' });
    worker.addEventListener('message', (event: MessageEvent<WorkerResponse>) => {
      const res = event.data;
      const job = pendingJobs.get(res.id);
      if (!job) return;
      pendingJobs.delete(res.id);
      job.cleanup();
      if (res.ok) {
        job.resolve(res.hex);
      } else if (res.aborted) {
        job.reject(new DOMException('Upload cancelled', 'AbortError'));
      } else {
        job.reject(new Error(res.message));
      }
    });
    worker.addEventListener('error', () => {
      sharedWorker = null;
      for (const [id, job] of pendingJobs.entries()) {
        pendingJobs.delete(id);
        job.cleanup();
        job.reject(new Error('SHA-256 Web Worker crashed'));
      }
    });
    sharedWorker = worker;
    return worker;
  } catch {
    sharedWorker = null;
    return null;
  }
}

function runInWorker(
  buildPayload: (id: number) => WorkerRequest,
  fallback: () => Promise<string>,
  signal?: AbortSignal,
): Promise<string> {
  if (signal?.aborted) {
    return Promise.reject(new DOMException('Upload cancelled', 'AbortError'));
  }
  const worker = getOrCreateWorker();
  if (!worker) {
    return fallback();
  }

  return new Promise<string>((resolve, reject) => {
    const id = nextJobId++;
    const onAbort = () => {
      pendingJobs.delete(id);
      const abortMsg: WorkerRequest = { id, type: 'abort' };
      worker.postMessage(abortMsg);
      reject(new DOMException('Upload cancelled', 'AbortError'));
    };
    const cleanup = () => {
      signal?.removeEventListener('abort', onAbort);
    };
    signal?.addEventListener('abort', onAbort, { once: true });
    pendingJobs.set(id, { resolve, reject, cleanup });
    worker.postMessage(buildPayload(id));
  });
}

export function computeBlobSha256(blob: Blob, signal?: AbortSignal): Promise<string> {
  return runInWorker(
    id => ({ id, type: 'full', blob }),
    () => hashBlobStreaming(blob, () => !!signal?.aborted),
    signal,
  );
}

export function computeSliceProofSha256(
  blob: Blob,
  offset: number,
  length: number,
  nonce: string,
  signal?: AbortSignal,
): Promise<string> {
  return runInWorker(
    id => ({ id, type: 'slice', blob, offset, length, nonce }),
    () => hashSliceProof(blob, offset, length, nonce, () => !!signal?.aborted),
    signal,
  );
}
