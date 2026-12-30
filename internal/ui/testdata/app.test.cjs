'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, '../../../web/app.js'), 'utf8');

function element() {
  return {
    dataset: {}, innerHTML: '', textContent: '', hidden: false, value: '',
    classList: {toggle() {}},
    addEventListener() {}, setAttribute() {}, removeAttribute() {},
    querySelector() { return null; }, querySelectorAll() { return []; },
    contains() { return false; }, focus() {},
  };
}

function response(data, refresh = {source: 'repository', refreshed_at: '2026-12-25T00:00:00Z', stale: false}) {
  return {ok: true, headers: {get: () => 'application/json'}, json: async () => ({data, refresh})};
}

function startApp({statusData, timeoutStatus = false, deferSummary = false, summaryFails = false}) {
  const elements = new Map();
  const children = new Map();
  const calls = [];
  const timers = new Map();
  let nextTimer = 0;
  let finishSummary;
  let summaryAborted = false;
  const document = {
    documentElement: {dataset: {}},
    querySelector(selector) {
      if (selector === '#action-dialog' || selector === '#action-form') return null;
      if (!elements.has(selector)) elements.set(selector, element());
      const result = elements.get(selector);
      if (selector === '#content') {
        result.querySelector = child => {
          if (!children.has(child)) children.set(child, element());
          return children.get(child);
        };
      }
      return result;
    },
    querySelectorAll() { return []; },
    addEventListener() {},
  };
  const fetch = async (url, options) => {
    calls.push(url);
    const endpoint = url.split('?')[0];
    if (endpoint === '/api/v1/session') return response({display_name: 'Viewer', role: 'Viewer'});
    if (endpoint === '/api/v1/repository/check') return response({status: 'unknown'});
    if (endpoint === '/api/v1/status') {
      if (timeoutStatus) {
        return new Promise((resolve, reject) => {
          options.signal.addEventListener('abort', () => {
            const error = new Error('aborted');
            error.name = 'AbortError';
            reject(error);
          });
        });
      }
      return response(statusData);
    }
    if (endpoint === '/api/v1/targets') return response([{target: 'volume:db'}]);
    if (endpoint === '/api/v1/repository') {
      if (summaryFails) return {ok:false, headers:{get:()=>'application/json'}, json:async()=>({error:{message:'unavailable'}})};
      if (deferSummary) return new Promise(resolve => {
        options.signal.addEventListener('abort', () => { summaryAborted = true; });
        finishSummary = () => resolve(response({size_bytes: 1500}));
      });
      return response({size_bytes: 1500});
    }
    throw new Error(`unexpected request ${url}`);
  };
  const context = vm.createContext({
    document, fetch, AbortController, URL, Date, Promise,
    localStorage: {getItem: () => null, setItem() {}},
    window: {location: {href: 'https://ui.example/'}},
    setTimeout(callback) { const id = ++nextTimer; timers.set(id, callback); return id; },
    clearTimeout(id) { timers.delete(id); },
  });
  vm.runInContext(source, context, {filename: 'app.js'});
  return {calls, timers, context, content: elements.get('#content'), children, finishSummary: () => finishSummary(), summaryAborted: () => summaryAborted};
}

const flush = () => new Promise(resolve => setImmediate(resolve));

test('dashboard shows metadata and short ID before repository size finishes', async () => {
  const app = startApp({statusData: {
    targets: 1, target_details: [{target: 'volume:db'}],
    repository_id: '0123456789abcdef', repository_size_bytes: null, stale: 0,
  }, deferSummary: true});
  await flush();
  assert.match(app.content.innerHTML, /volume:db/);
  assert.match(app.content.innerHTML, /ID 01234567…/);
  assert.doesNotMatch(app.content.innerHTML, /0123456789abcdef/);
  assert.match(app.content.innerHTML, /Calculating/);
  assert.deepEqual(app.calls.sort(), ['/api/v1/repository', '/api/v1/repository/check', '/api/v1/session', '/api/v1/status?metadata=1'].sort());
  assert.equal(app.timers.size, 1);
  app.finishSummary();
  await flush();
  assert.equal(app.children.get('#repository-size').textContent, '1.5 KB');
  assert.equal(app.timers.size, 0);
  const repositoryMarkup = vm.runInContext('repositoryView(null, {data:{}}, {data:{repository_id:"0123456789abcdef"}})', app.context);
  assert.match(repositoryMarkup, /01234567…/);
  assert.doesNotMatch(repositoryMarkup, /0123456789abcdef/);
});

test('snapshot IDs are shortened uniquely without changing selection', async () => {
  const app = startApp({statusData: {targets: 0, target_details: [], repository_size_bytes: 0}});
  await flush();
  const first = '01234567aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa';
  const second = '01234567bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb';
  const markup = vm.runInContext(`selectedSnapshot = ${JSON.stringify(first)}; volumeSnapshots = ${JSON.stringify([{id:first,time:'2026-12-25T00:00:00Z'},{id:second,time:'2026-12-24T00:00:00Z'}])}; snapshotTimeline(volumeSnapshots)`, app.context);
  assert.match(markup, /01234567a…/);
  assert.match(markup, /01234567b…/);
  assert.ok(markup.includes(`data-snapshot="${first}"`));
  assert.ok(markup.includes(`data-snapshot="${second}"`));
  assert.doesNotMatch(markup, new RegExp(`>${first}<`));
  assert.equal(vm.runInContext("initialActionRequest('restore').snapshot", app.context), first);
});

test('short restore input keeps the full selected ID unless edited', async () => {
  const app = startApp({statusData: {targets: 0, target_details: [], repository_size_bytes: 0}});
  await flush();
  const snapshot = 'abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789';
  app.context.FormData = class {
    has(name) { return name === 'snapshot'; }
    get() { return 'abcdef01…'; }
  };
  vm.runInContext(`volumeSnapshots = [{id:${JSON.stringify(snapshot)}}]; pendingAction = {action:'restore', request:{snapshot:${JSON.stringify(snapshot)}}};`, app.context);
  assert.equal(vm.runInContext('actionFormRequest().snapshot', app.context), snapshot);
  app.context.FormData = class {
    has(name) { return name === 'snapshot'; }
    get() { return 'fedcba98'; }
  };
  assert.equal(vm.runInContext('actionFormRequest().snapshot', app.context), 'fedcba98');
});

test('action details shorten displayed hashes but retain copyable full details', async () => {
  const app = startApp({statusData: {targets: 0, target_details: [], repository_size_bytes: 0}});
  await flush();
  const snapshot = 'abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789';
  const runID = 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb';
  const details = {snapshot, run_id:runID, output: `snapshot=${snapshot} --snapshot ${snapshot}`, size: 1234567890};
  const markup = vm.runInContext(`actionDetailsMarkup(${JSON.stringify(details)})`, app.context);
  assert.match(markup, /abcdef01…/);
  assert.doesNotMatch(markup, new RegExp(snapshot));
  assert.match(markup, /bbbbbbbb…/);
  assert.doesNotMatch(markup, new RegExp(runID));
  assert.match(markup, /1234567890/);
  assert.match(markup, /Copy full details/);
  assert.match(vm.runInContext('actionDetailsText', app.context), new RegExp(snapshot));
  assert.match(vm.runInContext('actionDetailsText', app.context), new RegExp(runID));
});

test('a size error leaves metadata visible without polling', async () => {
  const app = startApp({statusData: {targets: 1, target_details: [{target: 'volume:db'}], repository_size_bytes: null}, summaryFails: true});
  await flush();
  await flush();
  assert.match(app.content.innerHTML, /volume:db/);
  assert.match(app.children.get('#repository-size-state').textContent, /Size unavailable/);
  assert.equal(app.calls.filter(url => url === '/api/v1/repository').length, 1);
  assert.equal(app.timers.size, 0);
});

test('dashboard supports older status responses without target details', async () => {
  const app = startApp({statusData: {targets: 1, stale: 0, repository_size_bytes: 100}});
  await flush();
  assert.match(app.content.innerHTML, /volume:db/);
  assert.ok(app.calls.includes('/api/v1/targets?metadata=1'));
  assert.ok(!app.calls.includes('/api/v1/repository'));
  assert.equal(app.timers.size, 0);
});

test('a stalled metadata request ends with a visible timeout error', async () => {
  const app = startApp({statusData: {}, timeoutStatus: true});
  await flush();
  assert.equal(app.timers.size, 1);
  for (const timeout of [...app.timers.values()]) timeout();
  await flush();
  assert.match(app.content.innerHTML, /\/api\/v1\/status timed out/i);
  assert.equal(app.timers.size, 0);
});

test('late repository size does not update a different view', async () => {
  const app = startApp({statusData: {targets: 1, target_details: [{target: 'volume:db'}], repository_size_bytes: null}, deferSummary: true});
  await flush();
  await vm.runInContext("view('targets')", app.context);
  assert.equal(app.summaryAborted(), true);
  app.finishSummary();
  await flush();
  assert.equal(app.children.has('#repository-size'), false);
});
