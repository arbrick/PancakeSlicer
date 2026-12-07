export type ImportChoice = 'import' | 'settings' | 'new';
export interface HandoffSource { app: string; label?: string; url?: string }
export interface HandoffMeta {
  version: 1;
  source: HandoffSource;
  ref?: Record<string, string | number | boolean>;
  import?: { mode?: 'ask' | 'objects' | 'settings'; printer?: string; process?: string; new_project?: boolean };
  return?: { destination: string };
}
export interface HandoffRecord {
  id: string;
  state: 'pending' | 'opened';
  files: { name: string; key: string; sha256: string; bytes: number }[];
  meta: HandoffMeta;
}
export type OpenedHandoff = { id: string } & Pick<HandoffMeta, 'ref' | 'source' | 'return'>;

const ID = /^[0-9a-f]{32}$/;
const PENDING = 'orca.handoff.pending';
const imported = (id: string) => `orca.handoff.imported.${id}`;
const context = (id: string) => `orca.handoff.context.${id}`;

const hashQuery = (url: URL) => url.hash.startsWith('#/?') ? new URLSearchParams(url.hash.slice(3)) : null;

export function parseHandoff(href: string): string | null {
  const url = new URL(href);
  const id = url.searchParams.get('handoff') ?? hashQuery(url)?.get('handoff');
  return id && ID.test(id) ? id : null;
}

export function stripHandoff(href: string): string {
  const url = new URL(href);
  url.searchParams.delete('handoff');
  const query = hashQuery(url);
  if (query?.has('handoff')) {
    query.delete('handoff');
    url.hash = query.size ? `/?${query}` : '/';
  }
  return url.pathname + url.search + url.hash;
}

export function captureHandoff(href: string, storage: Pick<Storage, 'getItem' | 'setItem'>): string | null {
  const id = parseHandoff(href);
  if (id) { storage.setItem(PENDING, id); return id; }
  const pending = storage.getItem(PENDING);
  return pending && ID.test(pending) ? pending : null;
}

export const webUrl = (url: string | undefined) => url && /^https?:\/\//.test(url) ? url : undefined;

export function importOptions(options: HandoffMeta['import']): { choice?: ImportChoice; allowNew: boolean } {
  const allowNew = options?.new_project === true;
  if (options?.mode === 'objects') return { choice: allowNew ? 'new' : 'import', allowNew };
  if (options?.mode === 'settings') return { choice: 'settings', allowNew };
  return { allowNew };
}

export function openedHandoff(id: string, storage: Pick<Storage, 'getItem'> = sessionStorage): OpenedHandoff | null {
  const value = storage.getItem(context(id));
  return value ? JSON.parse(value) as OpenedHandoff : null;
}

export interface HandoffDeps {
  storage: Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>;
  enabled(): Promise<boolean>;
  read(id: string): Promise<HandoffRecord>;
  ready(): Promise<void>;
  newProject(): Promise<boolean>;
  selectPresets(printer?: string, process?: string): { printer: boolean; process: boolean; revert(): void };
  download(files: HandoffRecord['files']): Promise<File[]>;
  importFiles(files: File[], options: { sourceUrl?: string; choice?: ImportChoice; allowNew: boolean }): Promise<number>;
  recordProject(id: string): void;
  markOpened(id: string): Promise<HandoffRecord>;
  stripUrl(): void;
  notify(result: { source: HandoffSource; notes: string[] }): void;
  failed(error: unknown): void;
}

const unauthorized = (error: unknown) => (error as { status?: number } | null)?.status === 401;

async function confirmOpened(id: string, deps: HandoffDeps): Promise<void> {
  const record = await deps.markOpened(id);
  keep(id, record, deps.storage);
  deps.storage.setItem(imported(id), '1');
  deps.storage.removeItem(PENDING);
}

function keep(id: string, { meta: { ref, source, return: back } }: HandoffRecord, storage: HandoffDeps['storage']) {
  storage.setItem(context(id), JSON.stringify({ id, ref, source, return: back } satisfies OpenedHandoff));
}

export async function openHandoff(id: string, deps: HandoffDeps): Promise<void> {
  const { storage } = deps;
  const settle = () => storage.removeItem(PENDING);
  try {
    const marker = storage.getItem(imported(id));
    if (marker) {
      deps.stripUrl();
      if (marker === '1') { settle(); return; }
      try { await confirmOpened(id, deps); }
      catch (error) {
        if (unauthorized(error)) deps.failed(error);
        else settle();
      }
      return;
    }
    if (!await deps.enabled()) { settle(); return; }
    const record = await deps.read(id);
    const { meta } = record;
    await deps.ready();
    const files = await deps.download(record.files);
    const options = importOptions(meta.import);
    if (options.allowNew && options.choice && files.some((f) => /\.3mf$/i.test(f.name)) && !await deps.newProject()) { settle(); return; }
    const notes: string[] = [];
    if (record.state === 'opened') notes.push('This link was opened before, so its files were imported again.');
    const { printer, process } = meta.import ?? {};
    const presets = deps.selectPresets(printer, process);
    if (printer && !presets.printer) notes.push(`Your library has no printer named ${printer}; kept your current printer.`);
    if (process && !presets.process) notes.push(`There's no process preset named ${process} for this printer; kept your current one.`);
    let count = 0;
    try { count = await deps.importFiles(files, { sourceUrl: webUrl(meta.source.url), ...options }); }
    finally { if (!count) presets.revert(); }
    if (!count) { settle(); return; }
    storage.setItem(imported(id), 'unopened');
    deps.stripUrl();
    deps.recordProject(id);
    keep(id, record, storage);
    try { await confirmOpened(id, deps); }
    catch (error) {
      if (unauthorized(error)) { deps.failed(error); return; }
      settle();
      notes.push('The files were imported, but the link couldn\'t be marked as opened.');
    }
    deps.notify({ source: meta.source, notes });
  } catch (error) {
    if (!unauthorized(error)) settle();
    deps.failed(error);
  }
}
