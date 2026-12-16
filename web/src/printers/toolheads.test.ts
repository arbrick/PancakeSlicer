import assert from 'node:assert/strict';
import { test } from 'node:test';
import { reportForSlot, reportLine, slotNote, suggestFilament } from './toolheads.ts';

const report = (slot: string, type: string, name: string, colour = '') => ({ slot, tray: { type, colour, name }, remaining: null });
const reports = [report('tool0', 'PLA', 'Polymaker PolyLite PLA'), report('tool1', 'PETG', 'Generic PETG'), report('ams0.0', 'ABS', 'ABS Basic')];
const colourName = (hex: string) => hex === '#F8F81C' ? 'Yellow' : hex;

test('a toolN report belongs to slot N when the slot has no tray', () => {
  const slots = [{}, { tray: '' }, { tray: 'ams0.0' }, {}];
  assert.equal(reportForSlot(reports, slots, 0)?.slot, 'tool0');
  assert.equal(reportForSlot(reports, slots, 1)?.slot, 'tool1');
  assert.equal(reportForSlot(reports, slots, 2)?.slot, 'ams0.0');
  assert.equal(reportForSlot(reports, slots, 3), undefined);
  assert.equal(reportForSlot(reports, slots, 4), undefined);
});

test('a slot with a tray id never takes a toolhead report', () => {
  assert.equal(reportForSlot(reports, [{ tray: 'ams1.2' }], 0), undefined);
});

test('report text prefixes only Bambu tray names', () => {
  assert.equal(reportLine(report('tool0', 'PLA', 'Polymaker PolyLite PLA'), colourName), 'Printer: Polymaker PolyLite PLA');
  assert.equal(reportLine(report('tool1', 'PETG', 'Generic PETG', '#F8F81C'), colourName), 'Printer: Generic PETG, Yellow');
  assert.equal(reportLine(report('ams0.0', 'ABS', 'ABS Basic'), colourName), 'Printer: Bambu ABS Basic');
  assert.equal(reportLine(report('ams0.0', 'PLA', 'Bambu PLA Basic'), colourName), 'Printer: Bambu PLA Basic');
  assert.equal(reportLine({ ...report('ams0.0', 'PLA', 'PLA Basic'), remaining: 40 }, colourName), 'Printer: Bambu PLA Basic, 40%');
  assert.equal(reportLine(report('tool2', '', ''), colourName), 'Printer: empty');
  assert.equal(reportLine(report('tool2', 'PLA', ''), colourName), 'Printer: unknown filament (PLA)');
  assert.equal(reportLine(undefined, colourName), 'Printer: empty');
});

test('the not-loaded note takes precedence over a material note', () => {
  assert.equal(slotNote({ unloaded: true }, 'mismatch'), "Filament isn't loaded to the toolhead.");
  assert.equal(slotNote({ unloaded: true }, null), "Filament isn't loaded to the toolhead.");
  assert.equal(slotNote({}, 'mismatch'), 'mismatch');
  assert.equal(slotNote(undefined, null), null);
});

const filament = (id: string, name: string, product = '', archived?: object) => ({ id, name, product, archived });
const petg = { type: 'PETG', vendor: 'Acme' };

test('no match suggests nothing', () => {
  assert.equal(suggestFilament(petg, [filament('a', 'Acme PLA'), filament('b', 'Acme PETG Pro')]), undefined);
  assert.equal(suggestFilament(undefined, [filament('a', 'Generic PETG')]), undefined);
  assert.equal(suggestFilament({ empty: true }, [filament('a', 'Generic PETG')]), undefined);
});

test('one match by name or product, ignoring case and archived filaments', () => {
  assert.equal(suggestFilament(petg, [filament('a', 'acme petg'), filament('b', 'Generic PETG')]), 'a');
  assert.equal(suggestFilament(petg, [filament('a', 'My spool', 'ACME PETG')]), 'a');
  assert.equal(suggestFilament(petg, [filament('a', 'Acme PETG', '', {}), filament('b', 'Acme PETG')]), 'b');
});

test('ambiguous matches suggest nothing, without falling back', () => {
  assert.equal(suggestFilament(petg, [filament('a', 'Acme PETG'), filament('b', 'x', 'Acme PETG'), filament('c', 'Generic PETG')]), undefined);
  assert.equal(suggestFilament(petg, [filament('a', 'Generic PETG'), filament('b', 'Generic PETG')]), undefined);
});

test('falls back to the generic filament of the type', () => {
  assert.equal(suggestFilament(petg, [filament('a', 'Generic PETG'), filament('b', 'Generic PLA')]), 'a');
  assert.equal(suggestFilament({ type: 'PETG' }, [filament('a', 'x', 'Generic PETG')]), 'a');
});
