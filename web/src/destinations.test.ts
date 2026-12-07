import assert from 'node:assert/strict';
import { test } from 'node:test';
import { destinationActions, destinationError, globMatch, openUrl, sendPath, sendRequest, type Destination } from './destinations.ts';

const library: Destination = { id: 'library', label: 'Library', kind: 'orca-ingest', actions: ['save', 'print'], primary_for_printers: ['Test Printer*'] };
const shelf: Destination = { id: 'shelf', label: 'Shelf', kind: 'orca-ingest', actions: ['save'], primary_for_printers: [] };

test('matches only * and ? globs, ignoring case', () => {
  assert.ok(globMatch('test printer*', 'Test Printer (0.4 nozzle)'));
  assert.ok(globMatch('P?S', 'p1s'));
  assert.ok(globMatch('A (0.4) [x]+', 'a (0.4) [x]+'));
  assert.ok(!globMatch('P?S', 'p11s'));
  assert.ok(!globMatch('A.B', 'AxB'));
  assert.ok(!globMatch('Test', 'Test Printer'));
});

test('puts the matching destination first, print before save', () => {
  const { primary, other } = destinationActions('Test Printer 1', [shelf, library]);
  assert.deepEqual(primary.map((a) => a.label), ['Print via Library', 'Save to Library']);
  assert.deepEqual(other.map((a) => a.label), ['Save to Shelf']);
  assert.deepEqual(destinationActions('Other', [library]).primary, []);
  assert.deepEqual(destinationActions('Other', []), { primary: [], other: [] });
});

test('builds the send request, omitting what is absent', () => {
  const id = '0123456789abcdef0123456789abcdef';
  const source = { app: 'library-app' };
  assert.deepEqual(sendRequest('save'), { action: 'save' });
  assert.deepEqual(sendRequest('print', id, null), { action: 'print', handoff_id: id });
  assert.deepEqual(sendRequest('print', id, { id, ref: { model_id: 1 }, source, return: { destination: 'library' } }),
    { action: 'print', handoff_id: id, ref: { model_id: 1 }, source });
  assert.equal(sendPath('j 1', 'library'), '/api/jobs/j%201/send-to/library');
});

test('opens only web links', () => {
  assert.equal(openUrl('http://library.example/ingest/1?then=print'), 'http://library.example/ingest/1?then=print');
  assert.equal(openUrl('javascript:alert(1)'), undefined);
  assert.equal(openUrl(undefined), undefined);
});

test('explains failures', () => {
  assert.equal(destinationError({ code: 'destination_rejected', upstream_code: 'collection_required' }, 'Library'),
    'Library rejected the file: it needs a collection to be configured for this destination.');
  assert.equal(destinationError({ code: 'destination_rejected', upstream_code: 'too_big' }, 'Library'), 'Library rejected the file: too_big.');
  assert.equal(destinationError({ code: 'destination_auth_failed' }, 'Library'), 'Library refused the server\'s credential.');
  assert.equal(destinationError({ code: 'destination_timeout' }, 'Library'), 'Library didn\'t answer in time.');
  assert.equal(destinationError({ code: 'something', message: 'Server text' }, 'Library'), 'Server text');
});
