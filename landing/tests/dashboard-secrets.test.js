import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const html = readFileSync(new URL('../public/app/index.html', import.meta.url), 'utf8');

function loadDashboard(api, fetch) {
  const context = vm.createContext({
    window: { HATCH_API_BASE: 'https://api.example.test' },
    document: { addEventListener() {} },
    localStorage: { getItem: () => 'test-token', removeItem() {} },
    fetch,
  });
  // Load the actual dashboard functions without starting background polling.
  const script = html.split('<script>')[1].split('// boot')[0];
  vm.runInContext(script, context);
  if (api) context.api = api;
  context.render = () => {};
  context.showToast = () => {};
  return vm.runInContext('({ state, loadSecrets, actionDeleteSecret })', context);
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
