export interface Toolhead { type?: string; vendor?: string; sub_type?: string; color?: string; empty?: boolean; unloaded?: boolean }

export const isToolheadSlot = (slot: string | undefined) => /^tool\d+$/.test(slot ?? '');

export function reportForSlot<R extends { slot: string }>(reports: R[], slots: { tray?: string }[], i: number): R | undefined {
  if (i < 0 || i >= slots.length) return undefined;
  const id = slots[i].tray || `tool${i}`;
  return reports.find((r) => r.slot === id);
}

const bambuProduct = (name: string) => name ? (/^bambu\b/i.test(name) ? name : `Bambu ${name}`) : '';

export const reportedProduct = (r: { slot?: string; tray: { name: string } }) => isToolheadSlot(r.slot) ? r.tray.name : bambuProduct(r.tray.name);

export function reportLine(r: { slot?: string; tray: { type: string; colour: string; name: string }; remaining: number | null } | undefined, colourName: (hex: string) => string): string {
  if (!r || !r.tray.type) return 'Printer: empty';
  const name = reportedProduct(r) || `unknown filament (${r.tray.type})`;
  const colour = /^#[0-9a-f]{6}/i.test(r.tray.colour) ? colourName(r.tray.colour.slice(0, 7)) : '';
  return `Printer: ${[name, colour, r.remaining != null && r.remaining >= 0 ? `${Math.min(100, r.remaining)}%` : ''].filter(Boolean).join(', ')}`;
}

export const slotNote = (r: { unloaded?: boolean } | undefined, material: string | null) =>
  r?.unloaded ? "Filament isn't loaded to the toolhead." : material;

export function suggestFilament(toolhead: Toolhead | undefined, filaments: { id: string; name: string; product: string; archived?: unknown }[]): string | undefined {
  const type = toolhead?.type?.trim();
  if (!type || toolhead?.empty) return undefined;
  const vendor = toolhead?.vendor?.trim();
  for (const wanted of [...(vendor ? [`${vendor} ${type}`] : []), `Generic ${type}`]) {
    const key = wanted.toLowerCase();
    const found = filaments.filter((f) => !f.archived && (f.name.toLowerCase() === key || f.product.toLowerCase() === key));
    if (found.length) return found.length === 1 ? found[0].id : undefined;
  }
  return undefined;
}
