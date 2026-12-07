import { webUrl, type OpenedHandoff } from './handoff.ts';

export type SendAction = 'save' | 'print';
export interface Destination {
  id: string;
  label: string;
  kind: string;
  actions: SendAction[];
  primary_for_printers: string[];
}
export interface DestinationAction { id: string; name: string; action: SendAction; label: string }
export interface SendFailure { status?: number; code?: string; upstream_code?: string; message?: string }

export function globMatch(pattern: string, value: string): boolean {
  const source = [...pattern].map((c) => c === '*' ? '.*' : c === '?' ? '.' : c.replace(/[\\^$.|+()[\]{}]/, '\\$&')).join('');
  return new RegExp(`^${source}$`, 'ius').test(value);
}

const actionsOf = ({ id, label: name, actions }: Destination): DestinationAction[] =>
  (['print', 'save'] as const).filter((a) => actions.includes(a))
    .map((action) => ({ id, name, action, label: action === 'print' ? `Print via ${name}` : `Save to ${name}` }));

export function destinationActions(printerName: string, destinations: Destination[]) {
  const match = destinations.find((d) => d.primary_for_printers.some((p) => globMatch(p, printerName)));
  return { primary: match ? actionsOf(match) : [], other: destinations.filter((d) => d !== match).flatMap(actionsOf) };
}

export function sendPath(jobId: string, destination: string): string {
  return `/api/jobs/${encodeURIComponent(jobId)}/send-to/${encodeURIComponent(destination)}`;
}

export function sendRequest(action: SendAction, handoffId?: string, opened?: OpenedHandoff | null) {
  return {
    action,
    ...(handoffId ? { handoff_id: handoffId } : {}),
    ...(handoffId && opened?.ref ? { ref: opened.ref } : {}),
    ...(handoffId && opened?.source ? { source: opened.source } : {}),
  };
}

export const openUrl = (value: unknown) => typeof value === 'string' ? webUrl(value) : undefined;

const UPSTREAM: Record<string, string> = {
  collection_required: 'it needs a collection to be configured for this destination',
  collection_permission_denied: 'its account may not add to that collection',
  api_key_permission_denied: 'its API key is not allowed to do this',
  not_authenticated: 'it received no credential',
  invalid_api_key: 'its API key is invalid or expired',
  insufficient_scope: 'its API key lacks the needed permission',
  orca_source_ref_invalid: 'it no longer accepts the original item this was opened from',
};

const MESSAGES: Record<string, (name: string) => string> = {
  destination_request_invalid: () => 'The server couldn\'t build a valid send for this slice.',
  destination_not_configured: (name) => `${name} is no longer configured on the server. Reload the page.`,
  destination_output_unsupported: (name) => `${name} can't take this kind of output.`,
  destination_unreachable: (name) => `The server couldn't reach ${name}.`,
  destination_auth_failed: (name) => `${name} refused the server's credential`,
  destination_rejected: (name) => `${name} rejected the file`,
  destination_timeout: (name) => `${name} didn't answer in time.`,
  job_output_expired: () => 'The sliced file was cleaned up. Slice again.',
  job_doesnt_have_finished: () => 'This slice hasn\'t finished. Slice again.',
  couldnt_find_slice_job: () => 'The server no longer has this slice. Slice again.',
};

export function destinationError(failure: SendFailure, name: string): string {
  const text = failure.code ? MESSAGES[failure.code]?.(name) : undefined;
  if (!text) return failure.message || `Couldn't send to ${name}.`;
  if (failure.code !== 'destination_auth_failed' && failure.code !== 'destination_rejected') return text;
  const upstream = failure.upstream_code;
  return upstream ? `${text}: ${UPSTREAM[upstream] ?? upstream}.` : `${text}.`;
}
