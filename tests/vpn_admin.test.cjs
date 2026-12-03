'use strict';
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

function harness(fetch) {
  const nodes = new Map(), timers = new Map(), calls = [];
  let nextTimer = 0;
  function element() {
    const classes = new Set();
    let value = '';
    return { children: [], dataset: {}, events: {}, innerHTML: '', textContent: '', files: [],
      get value() { return value; },
      set value(next) { value = next; if (next === '') this.files = []; },
      addEventListener(name, fn) { this.events[name] = fn; },
      appendChild(child) { this.children.push(child); },
      replaceChildren(...children) { this.children = children; },
      querySelector() { return element(); },
      closest() { if (!this.wrapper) this.wrapper = element(); return this.wrapper; },
      classList: { add(name) { classes.add(name); }, remove(name) { classes.delete(name); },
        toggle(name, on) { if (on) classes.add(name); else classes.delete(name); },
        contains(name) { return classes.has(name); } },
    };
  }
  const node = id => { if (!nodes.has(id)) nodes.set(id, element()); return nodes.get(id); };
  class FormData {
    constructor() { this.entries = new Map(); }
    append(key, value) { this.entries.set(key, value); }
    get(key) { return this.entries.get(key); }
  }
  const context = vm.createContext({ fetch: (url, options = {}) => { calls.push({ url, options }); return fetch(url, options); },
    FormData, AbortController, console,
    setTimeout(fn, delay) { const id = ++nextTimer; timers.set(id, { fn, delay }); return id; },
    clearTimeout(id) { timers.delete(id); },
    document: { getElementById: node, querySelector: node, createElement: element, createDocumentFragment: element } });
  const source = fs.readFileSync(path.join(__dirname, '../web/admin.js'), 'utf8');
  vm.runInContext(source.replace(/init\(\);\s*$/, ''), context);
  const select = file => { node('vpn-config').files = file ? [file] : []; node('vpn-config').events.change(); };
  const submit = () => node('vpn-form').events.submit({ preventDefault() {} });
  node('vpn-check-results').hidden = true;
  return { context, node, select, submit, calls, timers,
    check: () => node('vpn-check').events.click(), cancel: () => node('vpn-check-cancel').events.click() };
}
const ready = { configured: true, name: 'new.conf', updated_at: '2026-11-24T09:00:00Z', status: 'ready' };

test('VPN tab hides film-only controls and reloads VPN instead of the catalogue', async () => {
  const calls = [];
  const f = harness(async url => { calls.push(url); return { ok: true, json: async () => ready }; });
  f.context.showTab('vpn');
  assert.equal(f.node('vpn-panel').hidden, false);
  assert.equal(f.node('admin-films-layout').hidden, true);
  assert.equal(f.node('users-panel').hidden, true);
  assert.equal(f.node('admin-film-note').hidden, true);
  assert.equal(f.node('refresh-all').hidden, true);
  assert.equal(f.node('tab-vpn').classList.contains('active'), true);
  f.node('reload-list').events.click();
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(calls, ['/api/admin/vpn']);
  f.context.showTab('missing');
  assert.equal(f.node('vpn-panel').hidden, true);
  assert.equal(f.node('admin-films-layout').hidden, false);
  assert.equal(f.node('refresh-all').hidden, false);
});

test('non-admin authentication hides the VPN tab without loading VPN settings', async () => {
  const calls = [];
  const f = harness(async url => { calls.push(url); return { ok: true, json: async () => ({ user: { role: 'user' } }) }; });
  await f.context.init();
  assert.equal(f.node('tab-vpn').hidden, true);
  assert.equal(f.node('vpn-panel').hidden, true);
  assert.equal(f.node('admin-deny').hidden, false);
  assert.deepEqual(calls, ['/api/auth/me']);
});

test('VPN status renders the filename as text and offers replacement', async () => {
  const f = harness(async () => ({ ok: true, json: async () => ({ ...ready, name: '<img src=x onerror=alert(1)>.conf' }) }));
  await f.context.loadVPN();
  assert.equal(f.node('vpn-name').textContent, '<img src=x onerror=alert(1)>.conf');
  assert.equal(f.node('vpn-name').innerHTML, '');
  assert.equal(f.node('vpn-state').textContent, 'Конфиг применён');
  assert.equal(f.node('vpn-submit').textContent, 'Заменить конфиг');
  assert.equal(f.node('vpn-submit').disabled, true);
});

test('invalid or empty WireGuard selections do not send an upload', async () => {
  const f = harness(async () => { throw new Error('must not fetch'); });
  for (const file of [null, { name: 'wrong.ovpn', size: 20 }, { name: 'empty.conf', size: 0 }, { name: 'large.conf', size: 65537 }]) {
    f.select(file);
    await f.submit();
    assert.match(f.node('vpn-status').className, /error/);
  }
});

test('upload sends the selected file as multipart and renders the applied result', async () => {
  let sent;
  const f = harness(async (url, options) => { sent = { url, options }; return { ok: true, status: 200, json: async () => ready }; });
  const file = { name: 'new.CONF', size: 65536 };
  f.select(file);
  await f.submit();
  assert.equal(sent.url, '/api/admin/vpn');
  assert.equal(sent.options.method, 'PUT');
  assert.equal(sent.options.body.get('config'), file);
  assert.equal(sent.options.headers, undefined, 'browser must supply the multipart boundary');
  assert.equal(f.node('vpn-name').textContent, 'new.conf');
  assert.equal(f.node('vpn-config').files.length, 0);
  assert.equal(f.node('vpn-submit').disabled, true);
  assert.match(f.node('vpn-status').className, /success/);
});

test('failed replacement retains the current filename and makes retry available', async () => {
  const f = harness(async () => ({ ok: false, status: 400, text: async () => JSON.stringify({ message: 'Некорректный конфиг WireGuard.' }) }));
  f.context.renderVPN({ ...ready, name: 'old.conf' });
  f.select({ name: 'new.conf', size: 400 });
  await f.submit();
  assert.equal(f.node('vpn-name').textContent, 'old.conf');
  assert.match(f.node('vpn-status').textContent, /Некорректный конфиг WireGuard/);
  assert.equal(f.node('vpn-submit').disabled, false);
  assert.equal(f.node('vpn-config').disabled, false);
});

test('a stale status response cannot overwrite a newly replaced config', async () => {
  let finishStatus;
  const f = harness(async (url, options) => options.method === 'PUT'
    ? { ok: true, status: 200, json: async () => ready }
    : new Promise(resolve => { finishStatus = resolve; }));
  const loading = f.context.loadVPN();
  f.select({ name: 'new.conf', size: 400 });
  await f.submit();
  finishStatus({ ok: true, json: async () => ({ configured: false, status: 'unconfigured' }) });
  await loading;
  assert.equal(f.node('vpn-name').textContent, 'new.conf');
  assert.equal(f.node('vpn-state').textContent, 'Конфиг применён');
});

test('an active replacement blocks duplicate uploads and status reloads', async () => {
  const calls = [];
  let finishUpload;
  const f = harness(async (url, options) => { calls.push({ url, options }); return new Promise(resolve => { finishUpload = resolve; }); });
  f.select({ name: 'new.conf', size: 400 });
  const saving = f.submit();
  assert.equal(f.node('vpn-submit').disabled, true);
  assert.equal(f.node('vpn-config').disabled, true);
  assert.equal(f.node('vpn-check').disabled, true);
  await f.submit();
  await f.check();
  await f.context.loadVPN();
  assert.equal(calls.length, 1);
  finishUpload({ ok: true, status: 200, json: async () => ready });
  await saving;
  assert.equal(f.node('vpn-config').disabled, false);
});

const diagnostic = {
  checked_at: '2026-12-03T09:00:00Z', config_updated_at: ready.updated_at, ok: true, message: 'Постер доступен через VPN.',
  steps: ['dns', 'tcp', 'tls', 'http'].map((id, index) => ({ id, status: 'ok', message: 'Этап завершён.', duration_ms: index * 10 + 0.6 })),
  wireguard: { available: true, last_handshake_at: '2026-12-03T08:59:59Z', rx_bytes: 2048, tx_bytes: 1024 },
};
const response = (data, status = 200) => ({ ok: status >= 200 && status < 300, status,
  json: async () => data, text: async () => typeof data === 'string' ? data : JSON.stringify(data) });

test('VPN diagnostics run only manually, POST without a target/body and show ordered stages and WireGuard facts', async () => {
  const f = harness(async url => response(url.endsWith('/check') ? diagnostic : ready));
  await f.context.loadVPN();
  assert.equal(f.node('vpn-check').disabled, false);
  assert.deepEqual(f.calls.map(call => call.url), ['/api/admin/vpn']);
  await f.check();
  assert.equal(f.calls[1].url, '/api/admin/vpn/check');
  assert.equal(f.calls[1].options.method, 'POST');
  assert.equal(f.calls[1].options.body, undefined);
  assert.equal(f.node('vpn-check-results').hidden, false);
  assert.deepEqual(f.node('vpn-check-steps').children.map(item => item.children[0].textContent),
    ['Адрес сервера постеров (DNS)', 'Соединение с сервером (TCP)', 'Защищённое соединение (TLS)', 'Загрузка постера (HTTP)']);
  assert.equal(f.node('vpn-check-steps').children[0].children[1].textContent, 'Успешно · 1 мс');
  assert.match(f.node('vpn-check-time').textContent, /03\.12\.2026/);
  assert.match(f.node('vpn-check-handshake').textContent, /03\.12\.2026/);
  assert.equal(f.node('vpn-check-rx').textContent, '2 КиБ');
  assert.equal(f.node('vpn-check-tx').textContent, '1 КиБ');
  assert.match(f.node('vpn-check-status').className, /success/);
  assert.equal(f.node('vpn-check').disabled, false);
  assert.equal(f.node('vpn-check-cancel').hidden, true);
  assert.equal(f.timers.size, 0);
});

test('an active VPN diagnostic blocks duplicate checks and config upload until completed', async () => {
  let finish;
  const f = harness(async () => new Promise(resolve => { finish = resolve; }));
  f.context.renderVPN(ready);
  f.select({ name: 'new.conf', size: 400 });
  const checking = f.check();
  assert.equal(f.node('vpn-check').disabled, true);
  assert.equal(f.node('vpn-check-cancel').hidden, false);
  assert.equal(f.node('vpn-submit').disabled, true);
  assert.equal(f.node('vpn-config').disabled, true);
  await f.check(); await f.submit();
  assert.equal(f.calls.length, 1);
  finish(response(diagnostic)); await checking;
  assert.equal(f.node('vpn-submit').disabled, false);
  assert.equal(f.node('vpn-config').disabled, false);
});

test('unconfigured VPN and non-admin sessions cannot run diagnostics', async () => {
  const f = harness(async () => response({ user: { role: 'user' } }));
  f.context.renderVPN({ configured: false, status: 'unconfigured' });
  assert.equal(f.node('vpn-check').disabled, true);
  await f.check();
  assert.equal(f.calls.length, 0);
  f.context.renderVPN(ready);
  await f.context.init();
  assert.equal(f.node('vpn-check').disabled, true);
  await f.check();
  assert.deepEqual(f.calls.map(call => call.url), ['/api/auth/me']);
});

test('failed VPN stages emphasize the first failure, render skipped steps safely and do not infer config damage', async () => {
  const hostile = '<img src=x onerror=alert(1)>';
  const result = { ...diagnostic, ok: false, message: hostile,
    steps: [{ id: 'dns', status: 'ok', message: 'Адрес найден.', duration_ms: 5 },
      { id: 'tcp', status: 'error', message: hostile, duration_ms: 5000 },
      { id: 'tls', status: 'skipped', message: 'Нет соединения.' }, { id: 'http', status: 'skipped', message: 'Нет соединения.' }],
    wireguard: { available: true, rx_bytes: 0, tx_bytes: 1024 } };
  const f = harness(async () => response(result));
  f.context.renderVPN(ready); await f.check();
  const steps = f.node('vpn-check-steps').children;
  assert.match(f.node('vpn-check-status').textContent, /Ошибка на этапе «Соединение с сервером \(TCP\)»/);
  assert.match(f.node('vpn-check-status').className, /error/);
  assert.equal(f.node('vpn-check-status').innerHTML, '');
  assert.equal(steps[1].children[2].textContent, hostile);
  assert.equal(steps[1].children[2].innerHTML, '');
  assert.equal(steps[2].children[1].textContent, 'Пропущено');
  assert.equal(f.node('vpn-check-handshake').textContent, '—');
  assert.match(f.node('vpn-check-wireguard-status').textContent, /ещё не зафиксировано/);
  assert.equal(f.node('vpn-check-rx').textContent, '0 Б');
  assert.equal(f.node('vpn-state').textContent, 'Конфиг применён');
});

test('busy VPN diagnostic errors allow retry, while authorization failures stop further actions', async () => {
  for (const status of [409, 429, 401, 403]) {
    const f = harness(async () => response({ message: 'Проверка уже выполняется.' }, status));
    f.context.renderVPN(ready);
    f.select({ name: 'new.conf', size: 400 });
    await f.check();
    assert.match(f.node('vpn-check-status').className, /error/);
    if (status === 401 || status === 403) {
      assert.match(f.node('vpn-check-status').textContent, status === 401 ? /Сессия истекла/ : /Нет доступа/);
      assert.equal(f.node('vpn-check').disabled, true);
      assert.equal(f.node('vpn-submit').disabled, true);
      await f.check(); await f.submit(); await f.context.loadVPN();
      assert.equal(f.calls.length, 1);
    } else {
      assert.equal(f.node('vpn-check-status').textContent, 'Проверка уже выполняется.');
      assert.equal(f.node('vpn-check').disabled, false);
      assert.equal(f.node('vpn-submit').disabled, false);
    }
  }
});

test('VPN diagnostic errors ignore raw error pages and connection details', async () => {
  for (const reply of [response('<html>private-access-details</html>', 502), response({ ok: true, steps: null, config_updated_at: ready.updated_at })]) {
    const f = harness(async () => reply);
    f.context.renderVPN(ready); await f.check();
    assert.match(f.node('vpn-check-status').className, /error/);
    assert.doesNotMatch(f.node('vpn-check-status').textContent, /private-access-details|invalid-result/);
    assert.equal(f.node('vpn-check-results').hidden, true);
    assert.equal(f.node('vpn-check').disabled, false);
  }
  const f = harness(async () => { throw new Error('private-proxy:secret@example.org'); });
  f.context.renderVPN(ready); await f.check();
  assert.doesNotMatch(f.node('vpn-check-status').textContent, /private-proxy|secret/);
});

test('cancelling VPN diagnostics aborts the request and stale completion cannot overwrite a later check', async () => {
  const pending = [];
  const f = harness(async () => new Promise(resolve => pending.push(resolve)));
  f.context.renderVPN(ready);
  const old = f.check(), signal = f.calls[0].options.signal;
  f.cancel();
  assert.equal(signal.aborted, true);
  assert.match(f.node('vpn-check-status').textContent, /отменена/);
  assert.equal(f.node('vpn-check').disabled, false);
  assert.equal(f.timers.size, 0);
  const current = f.check();
  pending[0](response({ ...diagnostic, message: 'Устаревший результат.' })); await old;
  assert.match(f.node('vpn-check-status').textContent, /Проверяем VPN/);
  assert.equal(f.node('vpn-check').disabled, true);
  pending[1](response(diagnostic)); await current;
  assert.equal(f.node('vpn-check-status').textContent, diagnostic.message);
});

test('VPN diagnostics stop after 35 seconds and discard a delayed result', async () => {
  let finish;
  const f = harness(async () => new Promise(resolve => { finish = resolve; }));
  f.context.renderVPN(ready);
  const checking = f.check();
  const timer = [...f.timers.values()].find(timer => timer.delay === 35000);
  assert.ok(timer);
  timer.fn();
  assert.equal(f.calls[0].options.signal.aborted, true);
  assert.match(f.node('vpn-check-status').textContent, /35 секунд/);
  assert.equal(f.node('vpn-check').disabled, false);
  finish(response(diagnostic)); await checking;
  assert.match(f.node('vpn-check-status').textContent, /35 секунд/);
  assert.equal(f.node('vpn-check-results').hidden, true);
});

test('a changed config invalidates an active VPN diagnostic, including sub-millisecond revisions', async () => {
  let finish;
  const f = harness(async () => new Promise(resolve => { finish = resolve; }));
  const initial = { ...ready, updated_at: '2026-12-03T09:00:00.123456789Z' };
  f.context.renderVPN(initial);
  const checking = f.check();
  f.context.renderVPN({ ...initial, name: 'replacement.conf', updated_at: '2026-12-03T09:00:00.123456790Z' });
  assert.equal(f.calls[0].options.signal.aborted, true);
  assert.match(f.node('vpn-check-status').textContent, /Конфиг VPN изменился/);
  finish(response({ ...diagnostic, config_updated_at: initial.updated_at })); await checking;
  assert.equal(f.node('vpn-check-results').hidden, true);
  assert.equal(f.node('vpn-name').textContent, 'replacement.conf');
});

test('a VPN diagnostic for a different server config is discarded and old results clear on upload', async () => {
  const f = harness(async (url, options) => response(options.method === 'PUT' ? ready
    : { ...diagnostic, config_updated_at: '2026-12-03T10:00:00Z' }));
  f.context.renderVPN(ready); await f.check();
  assert.match(f.node('vpn-check-status').textContent, /Обновите статус/);
  assert.equal(f.node('vpn-check-results').hidden, true);
  f.context.renderVPNCheck(diagnostic);
  f.select({ name: 'new.conf', size: 400 }); await f.submit();
  assert.equal(f.node('vpn-check-results').hidden, true);
  assert.match(f.node('vpn-check-status').textContent, /запустите проверку/);
});

test('VPN diagnostics tolerate missing optional WireGuard statistics', async () => {
  const f = harness(async () => response({ ...diagnostic, wireguard: { available: false } }));
  f.context.renderVPN(ready); await f.check();
  assert.match(f.node('vpn-check-wireguard-status').textContent, /недоступна/);
  assert.equal(f.node('vpn-check-rx').textContent, '—');
  assert.equal(f.node('vpn-check-tx').textContent, '—');
});

test('VPN diagnostics explain applied config versus connectivity and offer accessible manual controls', () => {
  const html = fs.readFileSync(path.join(__dirname, '../web/admin.html'), 'utf8');
  assert.match(html, /Это ещё не подтверждает доступность постеров/);
  assert.match(html, /image\.tmdb\.org только через VPN/);
  assert.match(html, /id="vpn-check"[^>]+type="button"[^>]*disabled/);
  assert.match(html, /id="vpn-check-status"[^>]+role="status"[^>]+aria-live="polite"/);
  assert.match(html, /id="vpn-check-cancel"[^>]+hidden/);
});
