/** 构建前从临时开发服务导出双语静态搜索索引，不构建完整站点。 */
import { spawn } from 'node:child_process';
import { mkdir, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';
import path from 'node:path';

const root = fileURLToPath(new URL('../', import.meta.url));
const require = createRequire(import.meta.url);
const basePath = process.env.BASE_PATH ?? '';
const port = Number(process.env.PORT) || 3010;
const apiUrl = `http://127.0.0.1:${port}${basePath}/api/search`;

async function waitForReady(child, launch) {
  const deadline = Date.now() + 60_000;
  let lastError;
  while (Date.now() < deadline) {
    if (launch.error) throw new Error('Search server could not start', { cause: launch.error });
    if (launch.exited) {
      throw new Error(`Search server exited before export: code=${child.exitCode}, signal=${child.signalCode}`);
    }
    let response;
    try {
      response = await fetch(apiUrl, { signal: AbortSignal.timeout(Math.max(1, Math.min(20_000, deadline - Date.now()))) });
    } catch (error) {
      lastError = error;
      await new Promise((resolve) => setTimeout(resolve, 1000));
      continue;
    }
    // HTTP 错误表示服务已响应，直接报告正文，不能伪装成启动超时。
    if (!response.ok) {
      const body = (await response.text()).slice(0, 4096);
      throw new Error(`GET ${apiUrl} returned ${response.status}: ${body}`);
    }
    return response;
  }
  throw new Error(`Search server did not become ready: ${apiUrl}`, { cause: lastError });
}

async function stop(child, launch) {
  if (!child.pid || launch.exited) return;
  if (process.platform === 'win32') {
    // 直接执行系统工具，关闭本次 Next 进程树，不依赖 shell 或全局 pnpm。
    await new Promise((resolve) => {
      const killer = spawn('taskkill.exe', ['/pid', String(child.pid), '/T', '/F'], { windowsHide: true, stdio: 'inherit' });
      killer.once('error', resolve);
      killer.once('exit', resolve);
    });
  } else {
    try { process.kill(-child.pid, 'SIGTERM'); } catch (_) { return; }
    const force = setTimeout(() => {
      try { process.kill(-child.pid, 'SIGKILL'); } catch (_) {}
    }, 3000);
    await new Promise((resolve) => {
      if (launch.exited) resolve();
      else child.once('exit', resolve);
    });
    clearTimeout(force);
  }
}

async function main() {
  const launch = { exited: false, error: undefined };
  const child = spawn(process.execPath, [require.resolve('next/dist/bin/next'), 'dev', '--hostname', '127.0.0.1', '--port', String(port)], {
    cwd: root,
    env: process.env,
    stdio: 'inherit', // CI 保留完整启动、编译及接口错误输出。
    windowsHide: true,
    detached: process.platform !== 'win32',
  });
  child.once('error', (error) => { launch.error = error; });
  child.once('exit', () => { launch.exited = true; });
  try {
    const response = await waitForReady(child, launch);
    const data = await response.json();
    if (data.type !== 'i18n' || !data.data?.en || !data.data?.zh) {
      throw new Error('Expected independent English and Chinese search indexes');
    }
    const outDir = path.join(root, 'public');
    await mkdir(outDir, { recursive: true });
    const outFile = path.join(outDir, 'search-index.json');
    await writeFile(outFile, JSON.stringify(data), 'utf8');
    console.log('Written', outFile);
  } finally {
    await stop(child, launch);
  }
}

main().catch((error) => {
  console.error(error);
  process.exitCode = 1;
});
