import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const html = readFileSync(new URL('../public/app/index.html', import.meta.url), 'utf8');

function loadDashboard(api, fetch) {
  const timers = new Map();
  let nextTimer = 0;
  let now = 0;
  let renders = 0;
  const context = vm.createContext({
    window: { HATCH_API_BASE: 'https://api.example.test' },
    document: { addEventListener() {} },
    localStorage: { getItem: () => 'test-token', removeItem() {} },
    Date: class extends Date { static now() { return now; } },
    setTimeout(run, delay) {
      timers.set(++nextTimer, { run, delay });
      return nextTimer;
    },
    clearTimeout(id) { timers.delete(id); },
    fetch,
  });
  // Load the actual dashboard functions without starting background polling.
  const script = html.split('<script>')[1].split('// boot')[0];
  vm.runInContext(script, context);
  if (api) context.api = api;
  context.render = () => { renders++; };
  context.showToast = () => {};
  context.h = (tag, attrs, ...children) => {
    const nodes = children.flat().filter(node => node != null && node !== false);
    if (nodes.some(node => !['object', 'string'].includes(typeof node))) {
      throw new TypeError('Expected a node or text child');
    }
    return { tag, attrs, children: nodes };
  };
  return {
    ...vm.runInContext('({ state, loadSecrets, actionDeleteSecret, loadPreviews, actionStop, startPreviewsPolling, viewLogin, viewPreviews })', context),
    nextPoll() {
      const [id, timer] = timers.entries().next().value;
      timers.delete(id);
      now += timer.delay;
      return timer.run();
    },
    timings: () => Array.from(timers.values(), timer => timer.delay),
    renders: () => renders,
  };
}

test('only the newest request can populate a repository secret list', async () => {
  const pending = [];
  const app = loadDashboard(() => new Promise(resolve => pending.push(resolve)));

  app.state.secretsRepo = 'owner/first';
  const first = app.loadSecrets();
  app.state.secretsRepo = 'owner/second';
  const second = app.loadSecrets();
  app.state.secretsRepo = 'owner/first';
  const newest = app.loadSecrets();

  pending[2]({ secrets: ['CURRENT'] });
  await newest;
  pending[1]({ secrets: ['WRONG_REPO'] });
  pending[0]({ secrets: ['STALE'] });
  await Promise.all([first, second]);

  assert.deepEqual(Array.from(app.state.secrets), ['CURRENT']);
});

test('secret deletion is bound to the repository shown by its confirmation', async () => {
  const requests = [];
  const app = loadDashboard(async (url, options) => {
    requests.push([url, options?.method]);
  });

  app.state.secretsRepo = 'owner/first';
  app.actionDeleteSecret('TOKEN');
  assert.match(app.state.modal.message, /owner\/first/);
  app.state.secretsRepo = 'owner/second';
  await app.state.modal.onConfirm();

  assert.deepEqual(requests, [['/api/secrets?repo=owner%2Ffirst&name=TOKEN', 'DELETE']]);
});

test('a late unauthorized response cannot clear a newer session', async () => {
  let respond;
  const app = loadDashboard(null, () => new Promise(resolve => { respond = resolve; }));
  app.state.secretsRepo = 'owner/first';
  const pending = app.loadSecrets();
  app.state.token = 'new-test-token';
  respond({ status: 401 });
  await pending;
  assert.equal(app.state.token, 'new-test-token');
});

const preview = { repo_full_name: 'owner/repo', pr_number: 37, status: 'closed', commit_sha: 'abc' };
const previewID = 'owner/repo#37';

test('queued removal stays pending and disappears automatically after confirmation from the list', async () => {
  let previews = [preview];
  const requests = [];
  const app = loadDashboard(async (path, opts) => {
    requests.push(opts?.method || 'GET');
    return opts?.method === 'DELETE' ? { queued: true } : previews;
  });
  app.state.token = 'test-token';
  app.state.previews = previews;

  app.actionStop(preview);
  await app.state.modal.onConfirm();
  assert.deepEqual(requests, ['DELETE']);
  assert.ok(app.state.previewRemovals.has(previewID));
  assert.deepEqual(app.timings(), [5000]);

  await app.nextPoll();
  assert.ok(app.state.previewRemovals.has(previewID));
  assert.equal(app.state.previews.length, 1);

  previews = [];
  await app.nextPoll();
  assert.equal(app.state.previewRemovals.has(previewID), false);
  assert.equal(app.state.previews.length, 0);
});

test('one removal failure does not roll back another removal', async () => {
  const other = { ...preview, pr_number: 38 };
  const app = loadDashboard(async (path) => {
    if (path.endsWith('/38')) throw new Error('cleanup unavailable');
    return { queued: true };
  });
  app.state.token = 'test-token';
  app.state.previews = [preview, other];

  app.actionStop(preview);
  await app.state.modal.onConfirm();
  app.actionStop(other);
  await app.state.modal.onConfirm();

  assert.deepEqual(Array.from(app.state.previewRemovals.keys()), [previewID]);
});

test('list requests coalesce and recover after rate limiting without clearing the session', async () => {
  const pending = [];
  const app = loadDashboard(null, () => new Promise(resolve => pending.push(resolve)));
  app.state.token = 'test-token';
  app.state.previews = [preview];

  const request = app.loadPreviews();
  assert.equal(app.loadPreviews(), request);
  assert.equal(pending.length, 1);
  pending[0]({ status: 429 });
  await request;
  assert.equal(app.state.token, 'test-token');
  assert.match(app.state.previewsErr, /Too many requests/);
  assert.equal(app.state.previews.length, 1);
  assert.equal(app.loadPreviews(), undefined);

  app.startPreviewsPolling();
  assert.deepEqual(app.timings(), [60000]);
  const poll = app.nextPoll();
  assert.equal(pending.length, 2);
  assert.deepEqual(app.timings(), []);
  pending[1]({ ok: true, headers: { get: () => 'application/json' }, json: async () => [preview] });
  await poll;
  assert.equal(app.state.previewsErr, null);
  assert.deepEqual(app.timings(), [15000]);
});

function loginForm(app) {
  const find = (node) => {
    if (!node?.children || node.tag === 'form') return node?.tag === 'form' ? node : null;
    return node.children.map(find).find(Boolean);
  };
  const form = find(app.viewLogin());
  form.children.find(node => node.tag === 'input').value = 'test-token';
  return form;
}

test('successful sign-in reuses its authenticated previews response', async () => {
  const requests = [];
  const app = loadDashboard(null, async (...request) => {
    requests.push(request);
    return { ok: true, json: async () => [preview] };
  });
  await loginForm(app).attrs.onSubmit({ preventDefault() {} });

  assert.equal(requests.length, 1);
  assert.deepEqual(Array.from(app.state.previews), [preview]);
  assert.equal(app.state.token, 'test-token');
});

test('sign-in explains a rate limit without reporting an invalid admin token', async () => {
  const app = loadDashboard(null, async () => ({ status: 429 }));
  const form = loginForm(app);
  await form.attrs.onSubmit({ preventDefault() {} });

  assert.match(form.children.find(node => node.tag === 'p').textContent, /Too many requests/);
  assert.equal(app.state.token, '');
});

test('the first list requested after delete reconciles a superseded removal', async () => {
  let respond;
  let queued = false;
  const app = loadDashboard((path, opts) => {
    if (opts?.method === 'DELETE') return Promise.resolve({ queued: true });
    if (!respond) return new Promise(resolve => { respond = resolve; });
    return Promise.resolve([{ ...preview, removal_pending: queued }]);
  });
  app.state.token = 'test-token';
  app.state.previews = [{ ...preview, removal_pending: false }];

  const oldList = app.loadPreviews();
  app.actionStop(preview);
  await app.state.modal.onConfirm();
  respond([{ ...preview, removal_pending: false }]);
  await oldList;
  assert.ok(app.state.previewRemovals.has(previewID));

  queued = true;
  await app.nextPoll();
  assert.equal(app.state.previewRemovals.has(previewID), false);
  assert.match(JSON.stringify(app.viewPreviews()), /Removing…/);

  queued = false;
  await app.nextPoll();
  assert.doesNotMatch(JSON.stringify(app.viewPreviews()), /Removing…/);
});

test('quiet rate limits stay visible alongside the cached previews', async () => {
  const app = loadDashboard(null, async () => ({ status: 429 }));
  app.state.token = 'test-token';
  app.state.previews = [preview];

  await app.loadPreviews({ quiet: true });
  const view = JSON.stringify(app.viewPreviews());
  assert.match(view, /Too many requests/);
  assert.match(view, /owner\/repo/);
  assert.equal(app.state.token, 'test-token');
});

test('a rate limit renders the error state when there are no cached previews', async () => {
  const app = loadDashboard(null, async () => ({ status: 429 }));
  app.state.token = 'test-token';
  app.state.previews = [];

  await app.loadPreviews({ quiet: true });

  assert.match(JSON.stringify(app.viewPreviews()), /Too many requests/);
});

test('manual refresh joining a poll receives error feedback', async () => {
  let respond;
  const app = loadDashboard(null, () => new Promise(resolve => { respond = resolve; }));
  app.state.token = 'test-token';
  app.state.previews = [preview];

  const poll = app.loadPreviews({ quiet: true });
  assert.equal(app.loadPreviews(), poll);
  respond({ status: 503, ok: false, json: async () => ({}) });
  await poll;

  assert.equal(app.state.previewsErr, 'HTTP 503');
  assert.equal(app.state.previews.length, 1);
});

test('a change limited to updated_at still redraws the table', async () => {
  const app = loadDashboard(async () => [{ ...preview, updated_at: '2026-12-04T13:50:00Z' }]);
  app.state.token = 'test-token';
  app.state.previews = [{ ...preview, updated_at: '2026-12-04T13:40:00Z' }];

  await app.loadPreviews({ quiet: true });
  assert.equal(app.renders(), 1);
});
