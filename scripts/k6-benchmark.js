import http from 'k6/http';
import { check, sleep } from 'k6';

/**
 * 栖盘（Disk）跨版本同场景压测脚本（支持压测 Java 网关/核心版、线上 Go 版、本地 C++ gin_cpp 版）
 * 运行示例：
 *   k6 run -e BASE_URL=http://127.0.0.1:8000 scripts/k6-benchmark.js
 */
export const options = {
  stages: [
    { duration: '15s', target: 20 },  // 预热
    { duration: '45s', target: 100 }, // 稳态高并发
    { duration: '15s', target: 0 },   // 冷却
  ],
  thresholds: {
    http_req_failed: ['rate<0.01'],
    http_req_duration: ['p(95)<200', 'p(99)<500'],
  },
};

const BASE_URL = __ENV.BASE_URL || 'http://127.0.0.1:8000';

export function setup() {
  const username = `bench_${Date.now()}`;
  const password = 'BenchPassword123!';

  const regRes = http.post(
    `${BASE_URL}/register`,
    JSON.stringify({ username, password }),
    { headers: { 'Content-Type': 'application/json' } }
  );
  check(regRes, { 'register succeeded': (r) => r.status === 200 });

  const body = regRes.json();
  return { token: body.access_token };
}

export default function (data) {
  const headers = {
    Authorization: `Bearer ${data.token}`,
    'Content-Type': 'application/json',
  };

  // 1. 查询配额（轻量读接口，压测网关 JWT 验签 + DB/缓存读取吞吐）
  const quotaRes = http.get(`${BASE_URL}/api/quota`, { headers });
  check(quotaRes, { 'quota 200': (r) => r.status === 200 });

  // 2. 查询根目录子目录列表
  const rootRes = http.get(`${BASE_URL}/api/folders/root/children`, { headers });
  check(rootRes, { 'root children 200': (r) => r.status === 200 });

  sleep(0.05);
}
