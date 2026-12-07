import { importFiles, newProject, switchPreset } from './actions';
import { accessNotice, mutation } from './api/access';
import { appUrl } from './app-url';
import { lease, leaseWritable } from './flow/project-lease';
import { project, startProjects } from './flow/project';
import { versionView } from './flow/version-view';
import { captureHandoff, openHandoff, stripHandoff, type HandoffDeps, type HandoffRecord } from './handoff';
import { jsonWrite, serviceRequest } from './persist/service';
import * as catalog from './profiles/catalog';
import { beginBusy } from './state/busy';
import { beginStep, documentGeneration, sameContents, snapshot, undo } from './state/history';
import { savePreferences } from './saved-preferences';
import { getState, resolvePreset, setState, subscribeStore, toast } from './state/store';
import { amfGeometry, assetFile, uniqueFiles } from './url-import';

const pending = captureHandoff(location.href, sessionStorage);

const route = (id: string) => appUrl(`/api/v1/handoffs/${id}`);
const get = async <T>(path: string) => await (await mutation(path, { cache: 'no-store' })).json() as T;
const writable = () => {
  const { value, context } = project.get();
  return !!context.loaded && !context.loadError && value !== 'failed' && value !== 'conflict'
    && versionView.get().value === 'latest' && leaseWritable();
};
const ready = () => getState().profileLibraryLoad.state === 'ready' && writable();

function select(type: 'machine' | 'process', name: string) {
  const row = catalog.listProfiles(getState(), type, { browseAll: type === 'machine' }).find((r) => r.name === name);
  if (row) switchPreset(type, 0, row.key);
  return !!row;
}

function selectPresets(printer?: string, processName?: string) {
  const generation = documentGeneration();
  const before = snapshot();
  const end = beginStep('Select presets');
  let found;
  try {
    found = { printer: !!printer && select('machine', printer), process: !!processName && select('process', processName) };
  } finally { end(); }
  const after = snapshot();
  const keys = ['printer', 'process', 'dirty', 'filamentEdits', 'objects'] as const;
  return {
    ...found,
    revert() {
      const now = snapshot();
      if (sameContents(before, after) || generation !== documentGeneration() || keys.some((k) => now[k] !== after[k])) return;
      undo();
      const state = getState();
      savePreferences({ 'orca.printer': state.printer, 'orca.vendor': resolvePreset(state, 'machine', state.printer).base?.vendor ?? '' });
      void import('./profiles/printer-setups').then((m) => m.saveSelectionStrip());
    },
  };
}

const deps: HandoffDeps = {
  storage: { getItem: (k) => sessionStorage.getItem(k), setItem: (k, v) => sessionStorage.setItem(k, v), removeItem: (k) => sessionStorage.removeItem(k) },
  enabled: async () => (await get<{ handoffs?: boolean }>(appUrl('/api/about'))).handoffs === true,
  read: (id) => get<HandoffRecord>(route(id)),
  async ready() {
    await startProjects();
    if (ready()) return;
    await new Promise<void>((resolve) => {
      const check = () => { if (!ready()) return; stops.forEach((stop) => stop()); resolve(); };
      const stops = [subscribeStore(check), project.subscribe(check), lease.subscribe(check), versionView.subscribe(check)];
    });
  },
  newProject: () => newProject(true),
  selectPresets,
  async download(files) {
    const signal = AbortSignal.timeout(180_000);
    const busy = beginBusy('Downloading model files…');
    try {
      const models: File[] = [];
      for (const { bytes, ...file } of uniqueFiles(files)) {
        models.push(await amfGeometry(await assetFile({ ...file, size: bytes }, signal, () => false)));
      }
      return models;
    } finally { busy.end(); }
  },
  importFiles: (files, options) => importFiles(files, { ...options, canImport: writable }),
  recordProject: (handoffId) => setState({ handoffId }),
  markOpened: async (id) => await (await serviceRequest(`${route(id)}/opened`, jsonWrite('POST', {})))!.json() as HandoffRecord,
  stripUrl: () => history.replaceState(history.state, '', stripHandoff(location.href)),
  notify({ source, notes }) {
    if (notes.length) toast('handoff_notes', { notes: notes.join('\n') });
    else toast('handoff_imported', { from: source.label ?? source.app });
  },
  failed(error) {
    const status = (error as { status?: number } | null)?.status;
    if (status === 401) return;
    if (status === 404 || status === 410) {
      accessNotice(null);
      toast(status === 404 ? 'handoff_not_found' : 'handoff_expired');
    } else toast('handoff_failed', { detail: error instanceof Error ? error.message : String(error) });
  },
};

let started = false;
export function startHandoff() {
  if (!pending || started) return;
  started = true;
  void openHandoff(pending, deps);
}
