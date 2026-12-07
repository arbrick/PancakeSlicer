import { useSyncExternalStore } from 'react';
import { canExport } from './actions';
import { accessNotice, mutation, type ApiError } from './api/access';
import { appUrl } from './app-url';
import { destinationError, openUrl, sendPath, sendRequest, type Destination, type DestinationAction } from './destinations';
import { openedHandoff } from './handoff';
import { profileInfo } from './profiles/view';
import { getState, toast, useStore } from './state/store';

let destinations: Destination[] = [];
let sending = false;
let loaded: Promise<void> | null = null;
const listeners = new Set<() => void>();
const changed = () => listeners.forEach((listener) => listener());

function subscribe(listener: () => void) {
  listeners.add(listener);
  loaded ??= mutation(appUrl('/api/destinations'), { cache: 'no-store' }, false, undefined, undefined, true)
    .then(async (response) => { destinations = ((await response.json()) as { destinations?: Destination[] }).destinations ?? []; changed(); })
    .catch(() => { loaded = null; });
  return () => { listeners.delete(listener); };
}

export const useDestinations = () => useSyncExternalStore(subscribe, () => destinations);
export const useDestinationSending = () => useSyncExternalStore(subscribe, () => sending);
export const usePrinterName = () => useStore((s) => profileInfo(s, 'machine', s.printer).name || s.printer);

export async function sendToDestination({ id, name, action }: DestinationAction) {
  const state = getState();
  const jobId = state.job.id;
  if (sending || !jobId || !canExport(state)) return;
  // Opened before the first await so popup blockers allow it.
  const tab = window.open('about:blank', '_blank');
  if (tab) {
    tab.opener = null;
    tab.document.title = tab.document.body.textContent = `Sending to ${name}…`;
  }
  sending = true;
  changed();
  toast('destination_sending', { name });
  try {
    const body = sendRequest(action, state.handoffId, state.handoffId ? openedHandoff(state.handoffId) : null);
    const response = await mutation(appUrl(sendPath(jobId, id)),
      { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }, false, undefined, undefined, true);
    const url = openUrl(((await response.json()) as { open_url?: unknown }).open_url);
    if (!url) throw new Error(`${name} didn't return a web link to open.`);
    if (tab && !tab.closed) {
      tab.location.replace(url);
      toast('destination_sent', { name });
    } else toast('destination_sent', { name }, { action: { label: 'Open', run: () => { window.open(url, '_blank', 'noopener'); } }, ms: 20_000 });
  } catch (error) {
    tab?.close();
    const { status, code } = error as ApiError;
    if (status === 401 || code === 'scope_required') accessNotice({ status: 401, message: (error as Error).message });
    else toast('destination_failed', { detail: destinationError(error as ApiError, name) });
  } finally {
    sending = false;
    changed();
  }
}
