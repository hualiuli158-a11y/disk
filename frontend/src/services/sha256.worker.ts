import { hashBlobStreaming, hashSliceProof } from './sha256Core';

export type WorkerRequest =
  | { id: number; type: 'full'; blob: Blob }
  | { id: number; type: 'slice'; blob: Blob; offset: number; length: number; nonce: string }
  | { id: number; type: 'abort' };

export type WorkerResponse =
  | { id: number; ok: true; hex: string }
  | { id: number; ok: false; aborted?: boolean; message: string };

const abortedIds = new Set<number>();

self.addEventListener('message', (event: MessageEvent<WorkerRequest>) => {
  const msg = event.data;
  if (!msg) return;
  if (msg.type === 'abort') {
    abortedIds.add(msg.id);
    return;
  }

  const isCancelled = () => abortedIds.has(msg.id);
  const job = msg.type === 'full'
    ? hashBlobStreaming(msg.blob, isCancelled)
    : hashSliceProof(msg.blob, msg.offset, msg.length, msg.nonce, isCancelled);

  void job.then(hex => {
    abortedIds.delete(msg.id);
    const res: WorkerResponse = { id: msg.id, ok: true, hex };
    self.postMessage(res);
  }).catch(cause => {
    const aborted = abortedIds.delete(msg.id) || (cause instanceof DOMException && cause.name === 'AbortError');
    const res: WorkerResponse = {
      id: msg.id,
      ok: false,
      aborted,
      message: cause instanceof Error ? cause.message : 'SHA-256 worker failed',
    };
    self.postMessage(res);
  });
});
