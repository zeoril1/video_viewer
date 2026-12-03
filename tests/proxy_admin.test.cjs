'use strict';
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const snapshot = {
  config: { enabled: true, static: ['198.51.100.1:8080'] },
  configured: 1, active_route: 'vpn', vpn_configured: true,
};
const response = (data, status = 200) => ({
  ok: status >= 200 && status < 300, status,
  json: async () => JSON.parse(JSON.stringify(data)),
  text: async () => typeof data === 'string' ? data : JSON.stringify(data),
});
const flush = () => new Promise(resolve => setImmediate(resolve));

function harness(fetch = async () => response(snapshot)) {
  const nodes = new Map(), timers = new Map(), documentEvents = {};
  let nextTimer = 0;
  function element(tagName = 'div') {
    const classes = new Set();
    return { tagName, children: [], dataset: {}, events: {}, innerHTML: '', textContent: '', value: '', checked: false,
      addEventListener(name, listener) { this.events[name] = listener; },
      appendChild(child) { this.children.push(child); return child; },
      replaceChildren(...children) { this.children = children; },
      querySelector() { return element(); },
      closest() { return this.wrapper || (this.wrapper = element()); },
      classList: { add(name) { classes.add(name); }, remove(name) { classes.delete(name); },
        toggle(name, active) { if (active) classes.add(name); else classes.delete(name); }, contains(name) { return classes.has(name); } },
    };
  }
  const node = id => { if (!nodes.has(id)) nodes.set(id, element()); return nodes.get(id); };
  const document = { hidden: false, getElementById: node, querySelector: node, createElement: element, createDocumentFragment: element,
    addEventListener(name, listener) { documentEvents[name] = listener; } };
  const calls = [];
  const context = vm.createContext({ document, URL, AbortController, console,
    fetch: (url, options = {}) => { calls.push({ url, options }); return fetch(url, options); },
    setTimeout(fn, delay) { const id = ++nextTimer; timers.set(id, { fn, delay }); return id; },
    clearTimeout(id) { timers.delete(id); },
  });
  vm.runInContext(fs.readFileSync(path.join(__dirname, '../web/admin.js'), 'utf8').replace(/init\(\);\s*$/, ''), context);
  const edit = (id, value) => { const el = node(id); if (id === 'proxies-enabled') el.checked = value; else el.value = value; el.events[id === 'proxies-enabled' ? 'change' : 'input'](); };
  const submit = () => node('proxies-form').events.submit({ preventDefault() {} });
  const fireTimer = async delay => {
    const match = [...timers].find(([, timer]) => timer.delay === delay);
    assert.ok(match, 'expected timer with delay ' + delay);
    timers.delete(match[0]); match[1].fn(); await flush();
  };
  return { context, node, nodes, calls, timers, edit, submit, fireTimer, document, documentEvents };
}

test('manual proxy status shows configured count even when disabled and keeps credentials only in editor', () => {
  const f = harness();
  const credentials = 'http://private-user:private-password@proxy.example:8080';
  const vless = 'vless://11111111-2222-3333-4444-555555555555@node.example:443?security=tls#Private';
  f.context.renderProxies({ config: { enabled: false, static: [credentials, vless] }, configured: 2, active_route: 'vpn',
    items: [{ address: credentials, name: 'private-user' }], last_error: credentials });
  assert.equal(f.node('proxies-count').textContent, '2');
  assert.equal(f.node('proxies-state').textContent, 'Выключен');
  assert.equal(f.node('proxies-route').textContent, 'VPN (основной)');
  assert.equal(f.node('proxies-static').value, credentials + '\n' + vless);
  assert.equal(f.nodes.has('proxies-body'), false);
  for (const [id, node] of f.nodes) {
    assert.doesNotMatch(node.textContent + node.innerHTML, /private-user|private-password|11111111-2222/);
    if (id !== 'proxies-static') assert.doesNotMatch(node.value, /private-user|private-password|11111111-2222/);
  }
  f.context.renderProxies({ ...snapshot, active_route: 'proxy' });
  assert.equal(f.node('proxies-route').textContent, 'Резервные прокси');
  f.context.renderProxies({ config: { enabled: false, static: [] }, configured: 0, active_route: 'unavailable' });
  assert.equal(f.node('proxies-count').textContent, '0');
  assert.equal(f.node('proxies-route').textContent, 'Маршрут не настроен');
});

test('non-admin initialization hides proxy controls without requesting their API', async () => {
  const f = harness(async () => response({ user: { role: 'user' } }));
  await f.context.init();
  assert.equal(f.node('tab-proxies').hidden, true);
  assert.equal(f.node('proxies-panel').hidden, true);
  assert.deepEqual(f.calls.map(call => call.url), ['/api/auth/me']);
});

test('manual proxy settings load on tab entry and reload only, without polling or visibility refresh', async () => {
  const f = harness();
  f.context.showTab('proxies'); await flush();
  assert.equal(f.calls.length, 1);
  assert.equal(f.node('proxies-panel').hidden, false);
  assert.equal(f.node('admin-films-layout').hidden, true);
  assert.equal(f.node('vpn-panel').hidden, true);
  assert.equal(f.node('refresh-all').hidden, true);
  assert.equal(f.node('reload-list').textContent, 'Обновить статус');
  assert.equal(f.timers.size, 0);
  f.document.hidden = true; f.documentEvents.visibilitychange();
  f.document.hidden = false; f.documentEvents.visibilitychange();
  await flush();
  assert.equal(f.calls.length, 1);
  f.node('reload-list').events.click(); await flush();
  assert.equal(f.calls.length, 2);
  assert.equal(f.timers.size, 0);
  assert.ok(f.calls.every(call => call.url === '/api/admin/proxies' && !call.options.method));
  f.context.showTab('vpn');
  assert.equal(f.node('vpn-panel').hidden, false);
  assert.equal(f.node('proxies-panel').hidden, true);
  f.context.showTab('missing');
  assert.equal(f.node('admin-films-layout').hidden, false);
  assert.equal(f.node('refresh-all').hidden, false);
});

test('status requests do not overlap and a hidden page cancels without automatically restarting', async () => {
  let finish;
  const f = harness(async () => new Promise(resolve => { finish = resolve; }));
  f.context.showTab('proxies');
  f.context.loadProxies(); f.context.loadProxies();
  assert.equal(f.calls.length, 1);
  const signal = f.calls[0].options.signal;
  f.document.hidden = true; f.documentEvents.visibilitychange();
  assert.equal(signal.aborted, true);
  finish(response(snapshot)); await flush();
  f.document.hidden = false; f.documentEvents.visibilitychange();
  assert.equal(f.calls.length, 1);
  assert.equal(f.timers.size, 0);
  const loading = f.context.loadProxies();
  assert.equal(f.calls.length, 2);
  finish(response(snapshot)); await loading;
});

test('a delayed reload preserves unsaved addresses and enabled state', async () => {
  let finish;
  const f = harness(async () => new Promise(resolve => { finish = resolve; }));
  f.context.renderProxies(snapshot);
  const loading = f.context.loadProxies();
  f.edit('proxies-static', 'socks5://my-user:my-password@proxy.example:1080');
  f.edit('proxies-enabled', false);
  finish(response({ ...snapshot, configured: 3 })); await loading;
  assert.equal(f.node('proxies-static').value, 'socks5://my-user:my-password@proxy.example:1080');
  assert.equal(f.node('proxies-enabled').checked, false);
  assert.equal(f.node('proxies-count').textContent, '3');
  assert.equal(f.node('proxies-dirty').hidden, false);
});

test('explicit save preserves HTTP SOCKS VLESS auth IPv6 and legacy addresses without other config fields', async () => {
  const addresses = [
    'http://user:p%40ss@proxy.example:8080', 'https://user:password@[2001:db8::2]:8443',
    'socks4://userid@proxy.example:1080', 'socks4a://userid@[2001:db8::3]:1080',
    'socks5://user:password@proxy.example:1080', 'socks5h://user:password@[2001:db8::4]:1080',
    'vless://11111111-2222-3333-4444-555555555555@node.example:443?encryption=none&security=tls&type=ws&path=%2Fvideo#Example%20node',
    'proxy.example:3128', '[2001:db8::5]:8080', 'http://proxy.example', 'socks5://proxy.example',
  ];
  const f = harness(async (url, options) => {
    const config = JSON.parse(options.body);
    return response({ config, configured: config.static.length, active_route: 'vpn', vpn_configured: true });
  });
  f.context.renderProxies(snapshot);
  f.edit('proxies-enabled', false);
  f.edit('proxies-static', '  ' + addresses.join('\r\n') + '\n\n' + addresses[0] + '  ');
  await f.submit();
  assert.equal(f.calls.length, 1, 'saving must not start an automatic GET or probe');
  const sent = f.calls[0];
  assert.equal(sent.url, '/api/admin/proxies');
  assert.equal(sent.options.method, 'PUT');
  assert.equal(sent.options.headers['Content-Type'], 'application/json');
  assert.deepEqual(JSON.parse(sent.options.body), { enabled: false, static: addresses });
  assert.equal(f.node('proxies-static').value, addresses.join('\n'));
  assert.equal(f.node('proxies-count').textContent, String(addresses.length));
  assert.equal(f.node('proxies-dirty').hidden, true);
  assert.equal(f.node('proxies-save').disabled, true);
  assert.match(f.node('proxies-status').textContent, /подключение к прокси не проверялось/);
  assert.equal(f.timers.size, 0);
});

test('empty successful save updates manual count without inventing a route or starting another request', async () => {
  const f = harness(async () => response(null, 204));
  f.context.renderProxies(snapshot);
  f.edit('proxies-static', '');
  await f.submit();
  assert.deepEqual(JSON.parse(f.calls[0].options.body), { enabled: true, static: [] });
  assert.equal(f.node('proxies-count').textContent, '0');
  assert.equal(f.node('proxies-route').textContent, '—');
  assert.equal(f.calls.length, 1);
});

test('a status request started before saving cannot overwrite the accepted manual configuration', async () => {
  let oldStatus;
  const accepted = { config: { enabled: false, static: ['socks4://userid@proxy.example:1080'] }, configured: 1, active_route: 'vpn' };
  const f = harness(async (url, options) => options.method === 'PUT' ? response(accepted)
    : new Promise(resolve => { oldStatus = resolve; }));
  f.context.renderProxies(snapshot);
  const loading = f.context.loadProxies();
  f.edit('proxies-enabled', false); f.edit('proxies-static', accepted.config.static[0]);
  await f.submit();
  assert.equal(f.calls[0].options.signal.aborted, true);
  oldStatus(response(snapshot)); await loading;
  assert.equal(f.node('proxies-enabled').checked, false);
  assert.equal(f.node('proxies-static').value, accepted.config.static[0]);
  assert.equal(f.calls.length, 2);
});

test('an active save blocks duplicate writes and GET, then preserves any newer form edit', async () => {
  let finish;
  const f = harness(async () => new Promise(resolve => { finish = resolve; }));
  f.context.renderProxies(snapshot);
  f.edit('proxies-static', 'http://first.example:8080');
  const saving = f.submit();
  assert.equal(f.node('proxies-static').disabled, true);
  assert.equal(f.node('proxies-enabled').disabled, true);
  await f.submit(); await f.context.loadProxies();
  assert.equal(f.calls.length, 1);
  f.edit('proxies-static', 'https://newer.example:8443');
  finish(response({ ...snapshot, config: { enabled: true, static: ['http://first.example:8080'] } })); await saving;
  assert.equal(f.node('proxies-static').value, 'https://newer.example:8443');
  assert.equal(f.node('proxies-dirty').hidden, false);
  assert.equal(f.node('proxies-save').disabled, false);
});

test('obviously invalid schemes and URL syntax are rejected without echoing private input', async () => {
  const f = harness();
  f.context.renderProxies(snapshot);
  for (const invalid of ['ftp://private-user:private-password@proxy.example:21', 'http://[broken-ipv6:8080', 'socks5://', 'http://proxy.example:99999']) {
    f.edit('proxies-static', invalid); await f.submit();
    assert.equal(f.calls.length, 0);
    assert.match(f.node('proxies-status').textContent, /Строка 1/);
    assert.doesNotMatch(f.node('proxies-status').textContent, /private-user|private-password|broken-ipv6/);
  }
});

test('server failures retain editor input but never show credentials from API error bodies or network errors', async () => {
  for (const status of [400, 503]) {
    const f = harness(async () => response({ message: 'Rejected http://private-user:private-password@proxy.example:8080' }, status));
    f.context.renderProxies(snapshot);
    f.edit('proxies-static', 'http://private-user:private-password@proxy.example:8080');
    await f.submit();
    assert.match(f.node('proxies-status').className, /error/);
    assert.doesNotMatch(f.node('proxies-status').textContent, /private-user|private-password|proxy\.example/);
    assert.equal(f.node('proxies-save').disabled, false);
    assert.equal(f.node('proxies-static').value, 'http://private-user:private-password@proxy.example:8080');
  }
  const f = harness(async () => { throw new Error('private-user:private-password@proxy.example'); });
  f.context.renderProxies(snapshot); await f.context.loadProxies();
  assert.doesNotMatch(f.node('proxies-status').textContent, /private-user|private-password|proxy\.example/);
});

test('authorization failures clearly deny access and disable subsequent proxy actions', async () => {
  for (const status of [401, 403]) {
    const f = harness(async () => response('private-user:private-password', status));
    f.context.renderProxies(snapshot);
    await f.context.loadProxies();
    assert.match(f.node('proxies-status').textContent, status === 401 ? /Сессия истекла/ : /Нет доступа/);
    assert.equal(f.node('proxies-static').disabled, true);
    assert.equal(f.node('proxies-enabled').disabled, true);
    assert.equal(f.node('proxies-save').disabled, true);
    await f.context.loadProxies(); await f.submit();
    assert.equal(f.calls.length, 1);
    assert.equal(f.timers.size, 0);
  }
});

test('request timeout aborts and releases controls while a stale completion is discarded', async () => {
  let finish;
  const f = harness(async () => new Promise(resolve => { finish = resolve; }));
  f.context.renderProxies(snapshot);
  f.edit('proxies-static', 'http://draft.example:8080');
  const loading = f.context.loadProxies();
  await f.fireTimer(20000);
  assert.equal(f.calls[0].options.signal.aborted, true);
  assert.equal(f.node('proxies-save').disabled, false);
  assert.match(f.node('proxies-status').textContent, /Превышено время/);
  finish(response({ ...snapshot, configured: 100 })); await loading;
  assert.equal(f.node('proxies-count').textContent, '1');
  assert.equal(f.node('proxies-static').value, 'http://draft.example:8080');
  assert.equal(f.timers.size, 0);
});

test('proxy HTML exposes a manual-only editor and no discovery health table or probe controls', () => {
  const html = fs.readFileSync(path.join(__dirname, '../web/admin.html'), 'utf8');
  const panel = html.slice(html.indexOf('<section id="proxies-panel"'), html.indexOf('<div id="admin-films-layout"'));
  assert.match(panel, /socks4:\/\/.*socks4a:\/\/.*socks5:\/\/.*socks5h:\/\//);
  assert.match(panel, /Подключение к прокси не проверяется/);
  assert.match(panel, /user:password@host:port/);
  assert.match(panel, /userid@host:port/);
  assert.match(panel, /id="proxies-status"[^>]+role="status"[^>]+aria-live="polite"/);
  assert.doesNotMatch(panel, /proxies-sources|proxies-max-latency|proxies-refresh|proxies-body|<table|доступных проверенных|Автопроверка/i);
  assert.match(html, /admin\.css\?v=10/);
  assert.match(html, /admin\.js\?v=10/);
});
