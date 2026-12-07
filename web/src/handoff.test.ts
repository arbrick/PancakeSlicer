import assert from 'node:assert/strict';
import { test } from 'node:test';
import { captureHandoff, importOptions, openedHandoff, openHandoff, parseHandoff, stripHandoff, webUrl, type HandoffDeps, type HandoffRecord } from './handoff.ts';

const id = '0123456789abcdef0123456789abcdef';

function memory() {
  const values = new Map<string, string>();
  return {
    values,
    getItem: (k: string) => values.get(k) ?? null,
    setItem: (k: string, v: string) => { values.set(k, v); },
    removeItem: (k: string) => { values.delete(k); },
  };
}

function setup(record: Partial<HandoffRecord> = {}, overrides: Partial<HandoffDeps> = {}) {
  const calls: unknown[][] = [];
  const log = <T>(name: string, result: T) => (...args: unknown[]) => { calls.push([name, ...args]); return result; };
  const full: HandoffRecord = {
    id, state: 'pending', files: [{ name: 'a.3mf', key: 'sha256-a', sha256: 'a', bytes: 1 }],
    meta: { version: 1, source: { app: 'library-app', url: 'https://library.example/m/1' }, ref: { model_id: 1 }, return: { destination: 'library' } },
    ...record,
  };
  const storage = memory();
  const deps: HandoffDeps = {
    storage,
    enabled: async () => true,
    read: async () => full,
    ready: async () => {},
    newProject: log('newProject', Promise.resolve(true)),
    selectPresets: log('selectPresets', { printer: true, process: true, revert: log('revert', undefined) }),
    download: async (files) => files.map((f) => new File(['x'], f.name)),
    importFiles: log('importFiles', Promise.resolve(1)),
    recordProject: log('recordProject', undefined),
    markOpened: log('markOpened', Promise.resolve(full)),
    stripUrl: log('stripUrl', undefined),
    notify: log('notify', undefined),
    failed: log('failed', undefined),
    ...overrides,
  };
  return { deps, calls, storage, names: () => calls.map((c) => c[0]), call: (name: string) => calls.find((c) => c[0] === name)! };
}

test('parses and strips the handoff parameter', () => {
  assert.equal(parseHandoff(`http://h/?handoff=${id}`), id);
  assert.equal(parseHandoff(`file:///app/index.html#/?handoff=${id}`), id);
  assert.equal(parseHandoff('http://h/?handoff=../x'), null);
  assert.equal(parseHandoff('http://h/'), null);
  assert.equal(stripHandoff(`http://h/base/?a=1&handoff=${id}`), '/base/?a=1');
  assert.equal(stripHandoff(`http://h/#/?handoff=${id}`), '/#/');
});

test('keeps the id across a sign-in reload', () => {
  const storage = memory();
  assert.equal(captureHandoff('http://h/', storage), null);
  assert.equal(captureHandoff(`http://h/?handoff=${id}`, storage), id);
  assert.equal(captureHandoff('http://h/', storage), id);
});

test('maps import meta', () => {
  assert.deepEqual(importOptions(undefined), { allowNew: false });
  assert.deepEqual(importOptions({ mode: 'ask', new_project: true }), { allowNew: true });
  assert.deepEqual(importOptions({ mode: 'objects' }), { choice: 'import', allowNew: false });
  assert.deepEqual(importOptions({ mode: 'objects', new_project: true }), { choice: 'new', allowNew: true });
  assert.deepEqual(importOptions({ mode: 'settings' }), { choice: 'settings', allowNew: false });
});

test('accepts only web source links', () => {
  assert.equal(webUrl('https://a.example/x'), 'https://a.example/x');
  assert.equal(webUrl('javascript:alert(1)'), undefined);
  assert.equal(webUrl(undefined), undefined);
});

test('imports once, marks opened and keeps the send context', async () => {
  const t = setup();
  await openHandoff(id, t.deps);
  assert.deepEqual(t.names(), ['selectPresets', 'importFiles', 'stripUrl', 'recordProject', 'markOpened', 'notify']);
  assert.equal((t.call('importFiles')[2] as { sourceUrl: string }).sourceUrl, 'https://library.example/m/1');
  assert.deepEqual(openedHandoff(id, t.storage)?.ref, { model_id: 1 });
  assert.deepEqual(openedHandoff(id, t.storage)?.return, { destination: 'library' });
  t.calls.length = 0;
  await openHandoff(id, t.deps);
  assert.deepEqual(t.names(), ['stripUrl']);
});

test('creates the new project first and never blocks on unknown presets', async () => {
  const t = setup({ state: 'opened', meta: { version: 1, source: { app: 'catalog-app' }, import: { mode: 'objects', new_project: true, printer: 'P', process: 'Q' } } },
    { selectPresets: () => ({ printer: false, process: false, revert: () => {} }) });
  await openHandoff(id, t.deps);
  assert.equal(t.names()[0], 'newProject');
  assert.equal((t.call('importFiles')[2] as { choice: string }).choice, 'new');
  assert.equal((t.call('notify')[1] as { notes: string[] }).notes.length, 3);
});

test('does nothing when handoffs are disabled', async () => {
  const t = setup({}, { enabled: async () => false });
  await openHandoff(id, t.deps);
  assert.deepEqual(t.calls, []);
});

test('a cancelled import is not marked', async () => {
  const t = setup({}, { importFiles: async () => 0 });
  await openHandoff(id, t.deps);
  assert.deepEqual(t.names(), ['selectPresets', 'revert']);
  assert.equal(t.storage.values.size, 0);
});

test('restores presets when the import fails', async () => {
  const t = setup({}, { importFiles: async () => { throw new Error('broken'); } });
  await openHandoff(id, t.deps);
  assert.deepEqual(t.names(), ['selectPresets', 'revert', 'failed']);
});

test('retries opened after a sign-in without importing again', async () => {
  const t = setup({}, { markOpened: async () => { throw Object.assign(new Error('no'), { status: 401 }); } });
  assert.equal(captureHandoff(`http://h/?handoff=${id}`, t.storage), id);
  await openHandoff(id, t.deps);
  assert.equal(captureHandoff('http://h/', t.storage), id);
  t.calls.length = 0;
  t.deps.markOpened = setup().deps.markOpened;
  await openHandoff(id, t.deps);
  assert.deepEqual(t.names(), ['stripUrl']);
  assert.equal(captureHandoff('http://h/', t.storage), null);
});

test('keeps the pending id only for a sign-in failure', async () => {
  for (const [status, size] of [[401, 1], [410, 0]]) {
    const t = setup({}, { read: async () => { throw Object.assign(new Error('no'), { status }); } });
    captureHandoff(`http://h/?handoff=${id}`, t.storage);
    await openHandoff(id, t.deps);
    assert.deepEqual(t.names(), ['failed']);
    assert.equal(t.storage.values.size, size);
  }
});
