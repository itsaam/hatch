import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const html = readFileSync(new URL('../public/app/index.html', import.meta.url), 'utf8');

function loadDashboard(api, fetch) {
  const timers = new Map();
  let nextTimer = 0;
  let now = 0;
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
  context.render = () => {};
  context.showToast = () => {};
  context.h = (tag, attrs, ...children) => ({ tag, attrs, children: children.flat() });
  return {
    ...vm.runInContext('({ state, loadSecrets, actionDeleteSecret, loadPreviews, actionStop, startPreviewsPolling, viewLogin })', context),
    nextPoll() {
      const [id, timer] = timers.entries().next().value;
      timers.delete(id);
      now += timer.delay;
      return timer.run();
    },
    timings: () => Array.from(timers.values(), timer => timer.delay),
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
