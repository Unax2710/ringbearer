// Claude Desktop check (Windows runner): the -H windowsgui release build used as a stdio child of Node,
// as Electron's Claude Desktop does, then the RAM of each bridge.
// Usage: node bridge-smoke.js <ringbearer.exe built with -H windowsgui> <fake child = go test -c binary>
const { spawn, execFileSync } = require('child_process');
const fs = require('fs'), os = require('os'), path = require('path'), http = require('http');

const [rb, fake] = process.argv.slice(2).map(p => path.resolve(p));
const ADDR = '127.0.0.1:8803';
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'rb-'));
const cfg = path.join(tmp, 'relay.json');
fs.writeFileSync(cfg, JSON.stringify({ mcpServers: { fake: { command: fake, env: { RELAY_FAKE_CHILD: '1' } } } }));
const sleep = ms => new Promise(r => setTimeout(r, ms));
const fail = m => { console.error('FAIL:', m); process.exitCode = 1; throw new Error(m); };

function up() {
  return new Promise(r => http.get(`http://${ADDR}/admin/status`, res => { res.resume(); r(res.statusCode === 200); }).on('error', () => r(false)));
}

function bridge() {
  const p = spawn(rb, ['bridge', '-addr', ADDR, 'fake'], { stdio: ['pipe', 'pipe', 'pipe'], windowsHide: true });
  const b = { p, msgs: [], err: '' };
  let buf = '';
  p.stdout.on('data', d => {
    buf += d;
    for (let i; (i = buf.indexOf('\n')) >= 0; buf = buf.slice(i + 1)) {
      const line = buf.slice(0, i);
      try { b.msgs.push(JSON.parse(line)); } catch { fail('stdout line is not JSON: ' + line); }
    }
  });
  p.stderr.on('data', d => b.err += d);
  b.send = o => p.stdin.write(JSON.stringify(o) + '\n');
  b.wait = async n => {
    for (let t = 0; b.msgs.length < n; t += 50) {
      if (t > 15000) fail(`expected ${n} messages, got ${JSON.stringify(b.msgs)}; stderr: ${b.err}`);
      await sleep(50);
    }
  };
  b.init = async () => {
    b.send({ jsonrpc: '2.0', id: 0, method: 'initialize', params: { protocolVersion: '2025-06-18', capabilities: {}, clientInfo: { name: 'smoke', version: '1' } } });
    await b.wait(1);
    if (!b.msgs[0].result) fail('initialize: ' + JSON.stringify(b.msgs[0]));
    b.send({ jsonrpc: '2.0', method: 'notifications/initialized' });
  };
  return b;
}

// Working set is what the dashboard shows; private working set is Task Manager's "Memory"; private bytes is the commit charge.
function mem(pid) {
  const ps = `$p=Get-Process -Id ${pid}; $c=Get-CimInstance Win32_PerfFormattedData_PerfProc_Process -Filter "IDProcess=${pid}"; "$($p.WorkingSet64) $($c.WorkingSetPrivate) $($p.PrivateMemorySize64)"`;
  const [ws, wsp, priv] = execFileSync('powershell', ['-NoProfile', '-Command', ps], { encoding: 'utf8' }).trim().split(/\s+/).map(Number);
  const mb = n => (n / 1048576).toFixed(1) + ' MB';
  return `working set ${mb(ws)}, private working set ${mb(wsp)}, private bytes (commit) ${mb(priv)}`;
}

(async () => {
  const relay = spawn(rb, ['run', '-addr', ADDR, '-config', cfg, '-logs', path.join(tmp, 'logs')], { stdio: 'ignore', windowsHide: true });
  const others = [];
  try {
    for (let i = 0; !(await up()); i++) {
      if (i > 100) fail('relay not up');
      await sleep(100);
    }
    const a = bridge();
    others.push(a.p);
    await a.init();
    a.send({ jsonrpc: '2.0', id: 1, method: 'tools/list' });
    await a.wait(2);
    if (a.msgs[1].result.tools[0].name !== 'sleep') fail('tools/list: ' + JSON.stringify(a.msgs[1]));
    // A slow tools/call must not hold back a ping sent after it.
    a.send({ jsonrpc: '2.0', id: 2, method: 'tools/call', params: { name: 'sleep', arguments: { seconds: 1 } } });
    a.send({ jsonrpc: '2.0', id: 3, method: 'ping' });
    await a.wait(4);
    const ids = a.msgs.map(m => m.id).join(',');
    if (ids !== '0,1,3,2') fail('reply order ' + ids);
    console.log('stdio through the windowsgui exe: OK, reply ids in order', ids);

    const b = bridge();
    others.push(b.p);
    await b.init();
    await sleep(2000);
    console.log('bridge 1:', mem(a.p.pid));
    console.log('bridge 2:', mem(b.p.pid));
    console.log('relay:   ', mem(relay.pid));

    const t0 = Date.now();
    const exited = new Promise(r => a.p.on('exit', code => r(code)));
    a.p.stdin.end();
    const code = await Promise.race([exited, sleep(5000).then(() => 'timeout')]);
    if (code !== 0) fail('exit after stdin close: ' + code);
    console.log(`exit 0 ${Date.now() - t0} ms after stdin closed; stderr: ${JSON.stringify(a.err)}`);
  } finally {
    others.forEach(p => p.kill());
    relay.kill();
  }
})().catch(e => { console.error(e); process.exitCode = 1; });
