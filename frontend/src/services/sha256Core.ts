import { createSHA256 } from 'hash-wasm';

/**
 * 基于 hash-wasm (WebAssembly) 的流式 2 MiB 分块哈希核心，
 * 供后台 Web Worker 线程与 Node 标准测试向量单测复用；
 * 同时内置严格 CSP（未开启 wasm-unsafe-eval）环境下的自动回退，确保任何安全策略下均可用。
 */
export const STREAM_CHUNK_BYTES = 2 * 1024 * 1024; // 2 MiB

const K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

export interface StreamingHasher {
  update(chunk: Uint8Array): void;
  digestHex(): string;
}

class FallbackJsSha256 implements StreamingHasher {
  private h0 = 0x6a09e667;
  private h1 = 0xbb67ae85;
  private h2 = 0x3c6ef372;
  private h3 = 0xa54ff53a;
  private h4 = 0x510e527f;
  private h5 = 0x9b05688c;
  private h6 = 0x1f83d9ab;
  private h7 = 0x5be0cd19;
  private readonly block = new Uint8Array(64);
  private readonly w = new Uint32Array(64);
  private blockLen = 0;
  private totalBytes = 0;

  update(chunk: Uint8Array): void {
    let offset = 0;
    let remaining = chunk.length;
    this.totalBytes += remaining;
    if (this.blockLen > 0) {
      const fill = Math.min(64 - this.blockLen, remaining);
      this.block.set(chunk.subarray(0, fill), this.blockLen);
      this.blockLen += fill;
      offset += fill;
      remaining -= fill;
      if (this.blockLen === 64) {
        this.compress(this.block, 0);
        this.blockLen = 0;
      }
    }
    while (remaining >= 64) {
      this.compress(chunk, offset);
      offset += 64;
      remaining -= 64;
    }
    if (remaining > 0) {
      this.block.set(chunk.subarray(offset, offset + remaining), 0);
      this.blockLen = remaining;
    }
  }

  digestHex(): string {
    this.block[this.blockLen] = 0x80;
    this.blockLen += 1;
    if (this.blockLen > 56) {
      this.block.fill(0, this.blockLen, 64);
      this.compress(this.block, 0);
      this.blockLen = 0;
    }
    this.block.fill(0, this.blockLen, 56);
    const view = new DataView(this.block.buffer);
    view.setUint32(56, Math.floor(this.totalBytes / 0x20000000), false);
    view.setUint32(60, (this.totalBytes << 3) >>> 0, false);
    this.compress(this.block, 0);

    const out = new Uint8Array(32);
    const outView = new DataView(out.buffer);
    outView.setUint32(0, this.h0 >>> 0, false);
    outView.setUint32(4, this.h1 >>> 0, false);
    outView.setUint32(8, this.h2 >>> 0, false);
    outView.setUint32(12, this.h3 >>> 0, false);
    outView.setUint32(16, this.h4 >>> 0, false);
    outView.setUint32(20, this.h5 >>> 0, false);
    outView.setUint32(24, this.h6 >>> 0, false);
    outView.setUint32(28, this.h7 >>> 0, false);
    let hex = '';
    for (let i = 0; i < out.length; i += 1) hex += out[i].toString(16).padStart(2, '0');
    return hex;
  }

  private compress(source: Uint8Array, offset: number): void {
    const w = this.w;
    for (let i = 0; i < 16; i += 1) {
      const j = offset + i * 4;
      w[i] = ((source[j] << 24) | (source[j + 1] << 16) | (source[j + 2] << 8) | source[j + 3]) >>> 0;
    }
    for (let i = 16; i < 64; i += 1) {
      const x = w[i - 15];
      const s0 = (((x >>> 7) | (x << 25)) ^ ((x >>> 18) | (x << 14)) ^ (x >>> 3)) >>> 0;
      const y = w[i - 2];
      const s1 = (((y >>> 17) | (y << 15)) ^ ((y >>> 19) | (y << 13)) ^ (y >>> 10)) >>> 0;
      w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
    }
    let a = this.h0, b = this.h1, c = this.h2, d = this.h3;
    let e = this.h4, f = this.h5, g = this.h6, h = this.h7;
    for (let i = 0; i < 64; i += 1) {
      const S1 = (((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7))) >>> 0;
      const ch = ((e & f) ^ ((~e) & g)) >>> 0;
      const temp1 = (h + S1 + ch + K[i] + w[i]) >>> 0;
      const S0 = (((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10))) >>> 0;
      const maj = ((a & b) ^ (a & c) ^ (b & c)) >>> 0;
      const temp2 = (S0 + maj) >>> 0;
      h = g; g = f; f = e; e = (d + temp1) >>> 0;
      d = c; c = b; b = a; a = (temp1 + temp2) >>> 0;
    }
    this.h0 = (this.h0 + a) >>> 0; this.h1 = (this.h1 + b) >>> 0;
    this.h2 = (this.h2 + c) >>> 0; this.h3 = (this.h3 + d) >>> 0;
    this.h4 = (this.h4 + e) >>> 0; this.h5 = (this.h5 + f) >>> 0;
    this.h6 = (this.h6 + g) >>> 0; this.h7 = (this.h7 + h) >>> 0;
  }
}

export async function createStreamingSha256(forceFallback = false): Promise<StreamingHasher> {
  if (!forceFallback) {
    try {
      const wasmHasher = await createSHA256();
      wasmHasher.init();
      return {
        update: (chunk: Uint8Array) => { wasmHasher.update(chunk); },
        digestHex: () => wasmHasher.digest('hex'),
      };
    } catch {
      // Fall back cleanly if strict CSP disallows wasm-unsafe-eval.
    }
  }
  return new FallbackJsSha256();
}

export async function hashBlobStreaming(
  blob: Blob,
  isCancelled?: () => boolean,
  forceFallback = false,
): Promise<string> {
  if (isCancelled?.()) throw new DOMException('Upload cancelled', 'AbortError');
  const hasher = await createStreamingSha256(forceFallback);
  for (let offset = 0; offset < blob.size; offset += STREAM_CHUNK_BYTES) {
    if (isCancelled?.()) throw new DOMException('Upload cancelled', 'AbortError');
    const slice = blob.slice(offset, Math.min(blob.size, offset + STREAM_CHUNK_BYTES));
    const buf = await slice.arrayBuffer();
    hasher.update(new Uint8Array(buf));
  }
  if (isCancelled?.()) throw new DOMException('Upload cancelled', 'AbortError');
  return hasher.digestHex();
}

export async function hashSliceProof(
  blob: Blob,
  offset: number,
  length: number,
  nonce: string,
  isCancelled?: () => boolean,
  forceFallback = false,
): Promise<string> {
  if (isCancelled?.()) throw new DOMException('Upload cancelled', 'AbortError');
  const nonceBytes = new TextEncoder().encode(nonce);
  const sliceBuf = length > 0 ? await blob.slice(offset, offset + length).arrayBuffer() : new ArrayBuffer(0);
  if (isCancelled?.()) throw new DOMException('Upload cancelled', 'AbortError');
  const hasher = await createStreamingSha256(forceFallback);
  hasher.update(nonceBytes);
  hasher.update(new Uint8Array(sliceBuf));
  return hasher.digestHex();
}
