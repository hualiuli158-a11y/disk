import test from 'node:test';
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { createStreamingSha256, hashBlobStreaming, hashSliceProof } from '../src/services/sha256Core.ts';

/**
 * NIST FIPS 180-4 / CAVP 官方 SHA-256 标准测试向量与流式分块边界测试（同时覆盖 hash-wasm 与 CSP fallback 实现）。
 */
const NIST_VECTORS: Array<{ name: string; input: Uint8Array; expected: string }> = [
  {
    name: 'NIST Vector 1: empty string',
    input: new TextEncoder().encode(''),
    expected: 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
  },
  {
    name: 'NIST Vector 2: "abc"',
    input: new TextEncoder().encode('abc'),
    expected: 'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad',
  },
  {
    name: 'NIST Vector 3: 448-bit two-block message',
    input: new TextEncoder().encode('abcdbcdecdefdefgefghfghighijhijkijkljklmklmnlmnomnopnopq'),
    expected: '248d6a61d20638b8e5c026930c3e6039a33ce45964ff2167f6ecedd419db06c1',
  },
  {
    name: 'NIST Vector 4: 896-bit multi-block message',
    input: new TextEncoder().encode('abcdefghbcdefghicdefghijdefghijkefghijklfghijklmghijklmnhijklmnoijklmnopjklmnopqklmnopqrlmnopqrsmnopqrstnopqrstu'),
    expected: 'cf5b16a778af8380036ce59e7b0492370b249b11e8f07a51afac45037afee9d1',
  },
  {
    name: 'NIST Vector 5: one million "a" characters',
    input: new Uint8Array(1_000_000).fill(0x61),
    expected: 'cdc76e5c9914fb9281a1c7e284d73e67f1809a48a497200e046d39ccc7112cd0',
  },
];

for (const forceFallback of [false, true]) {
  const engineLabel = forceFallback ? 'CSP-Fallback-JS' : 'hash-wasm';

  test(`${engineLabel}: passes all official NIST FIPS 180-4 SHA-256 test vectors`, async () => {
    for (const vec of NIST_VECTORS) {
      const singleShot = await createStreamingSha256(forceFallback);
      singleShot.update(vec.input);
      assert.equal(singleShot.digestHex(), vec.expected, vec.name);

      // 同时验证任意奇数小分片 (7 字节步长) 跨 64B 块边界增量 update 的等价性
      if (vec.input.length <= 2048) {
        const chunked = await createStreamingSha256(forceFallback);
        for (let i = 0; i < vec.input.length; i += 7) {
          chunked.update(vec.input.subarray(i, Math.min(vec.input.length, i + 7)));
        }
        assert.equal(chunked.digestHex(), vec.expected, `${vec.name} (7-byte incremental chunks)`);
      }
    }
  });

  test(`${engineLabel}: streams >4 MiB multi-chunk Blob and computes PoP slice proof accurately`, async () => {
    const raw = crypto.randomBytes(4 * 1024 * 1024 + 3579);
    const blob = new Blob([raw]);
    const expectedFull = crypto.createHash('sha256').update(raw).digest('hex');
    const actualFull = await hashBlobStreaming(blob, undefined, forceFallback);
    assert.equal(actualFull, expectedFull);

    const nonce = '9f8e7d6c5b4a39281706f5e4d3c2b1a0';
    const offset = 65537;
    const length = 3333;
    const expectedProof = crypto.createHash('sha256')
      .update(Buffer.from(nonce, 'utf8'))
      .update(raw.subarray(offset, offset + length))
      .digest('hex');
    const actualProof = await hashSliceProof(blob, offset, length, nonce, undefined, forceFallback);
    assert.equal(actualProof, expectedProof);
  });
}
