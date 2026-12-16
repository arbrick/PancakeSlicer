import { ProfileLibraryNotice } from './ProfileLibraryNotice';
import { openSlideOutEditor } from '../navigation';
import { preloadable } from '../preloadable';
import { nativeSurfaceSummary } from '../preview/explain-record';
import { Suspense, useEffect, useLayoutEffect, useRef, useState, type KeyboardEvent, type ReactNode } from 'react';
import { railSlotsHeight, rememberRailLayout } from './rail-layout';
import { bootShape } from '../boot-shape';
import { HeldText } from './Skeleton';
import { railWidthNow } from '../sidebar';
import { SidebarSkeleton } from './SidebarSkeleton';
import { toggleSidebar } from '../sidebar';
import { SettingsSkeleton } from './SettingsSkeleton';
import { feedOf, unitsOf } from '../printers/feeds';
import { slotName, tileGroups } from './slot-tiles';
import { inkOn } from './SlotChip';
import { EMPTY_SLOT_COLOUR, slotColour } from '../profiles/filament-colour';
import { materialNote, mismatch, reportText, trayLibraryFilament, usePrinterSlots } from '../printers/slots';
import { isToolheadSlot, reportForSlot, slotNote, suggestFilament } from '../printers/toolheads';
import type { PresetType } from '../api/types';
import { effectiveMode, getState, printerPreset, setState, toast, useStore, type State } from '../state/store';
import { profileInfo, recordOf, selectionValues } from '../profiles/view';
import type { PrinterRecord } from '../profiles/records';
import { valueAt } from '../multinozzle/config';
import { printerShortName } from '../profiles/Pickers';
import { filamentSlots as capacity } from '../profiles/machines';
import { addFilament, FilamentMenu, PlateTypeField, removeSlot } from '../profiles/SetupRows';
import { PresetCombo, requestPreset } from './PresetCombo';
import { ChangesMark, PresetActions, PrinterChangesMark } from '../profiles/PresetBar';
import { MenuButton, type MenuEntry } from './Menu';
import { Caret } from './Caret';
import { flushSavedPreferences, preferenceText, savePreferences, usePreference } from '../saved-preferences';
import { printerCover } from '../profiles/metadata';
import './settings.css';
import { Glyph, type GlyphName } from './Glyph';
import { AutoInputs } from '../profiles/AutoInputs';
import { PrinterLive } from '../printers/PrinterLive';
import { slotFilaments, slotMixes } from '../profiles/slots';
import { useMachine } from '../flow/fsm';
import { project } from '../flow/project';
import { urlProject } from '../flow/routes';
import { noticeOf, projectSlots } from '../flow/project-slots';
import { ProjectNoticeRow } from './ProjectNotice';
import { RecordProblem } from '../profiles/RecordProblem';
const SettingsTab = preloadable(() => import('./SettingsTab').then(m => ({default: m.SettingsTab})));

function RailSection({title, summary, meta, actions, className = '', children}: {title: string; summary?: ReactNode; meta?: ReactNode; actions?: ReactNode; className?: string; children: ReactNode}) {
  const folded = (usePreference('orca.rail_folded') ? preferenceText('orca.rail_folded')! : '').split(',').includes(title);
  const [opening, setOpening] = useState(false);
  const fold = () => {
    const rest = (preferenceText('orca.rail_folded') ?? '').split(',').filter(t => t && t !== title);
    savePreferences({'orca.rail_folded': (folded ? rest : [...rest, title]).join(',')});
    void flushSavedPreferences().catch(() => {});
    if (folded) { setOpening(true); setTimeout(() => setOpening(false), 150); }
  };
  return <section className={`rail-section ${className}${folded ? ' folded' : ''}${opening ? ' opening' : ''}`} aria-label={title}>
    <header className="rail-head">
      <h2 className="rail-title"><button type="button" className="rail-fold" aria-expanded={!folded} onClick={fold}>
        <Caret dir={folded ? 'right' : 'down'}/><span className="rail-title-text">{title}</span>{folded && summary && <span className="rail-summary">{summary}</span>}
      </button></h2>
      {meta}{actions && <div className="rail-actions">{actions}</div>}
    </header>
    {!folded && children}
  </section>;
}
const presetName = (type: PresetType, id: string | undefined) => (id ? profileInfo(getState(), type, id).name : '');
const printerRecord = (s: State) => recordOf(s, 'machine', s.printer) as PrinterRecord | undefined;
const hasPrinter = (s: State) => { const r = printerRecord(s); return !!r && !r.archived; };
function PrinterSummary() {
  const info = useStore(s => profileInfo(s, 'machine', s.printer)), machine = useStore(s => selectionValues(s, 'machine'));
  return <>{info.name ? printerShortName(info.name, machine.values, info.vendor ?? '') : ''}</>;
}
function RailAction({glyph, label, disabled, onClick}: {glyph: GlyphName; label: string; disabled?: boolean; onClick(): void}) {
  return <button type="button" className="icon-btn rail-act" aria-label={label} disabled={disabled} onClick={onClick}><Glyph name={glyph}/></button>;
}
const edit = (type: PresetType, name?: string) => name && openSlideOutEditor(type, name);

function PrinterSection() {
  const machine = useStore(printerPreset), name = useStore(s => s.printer), ready = useStore(hasPrinter);
  const [failedCover, setFailedCover] = useState<string>();
  const cover = ready && machine ? printerCover(machine.vendor, machine.config, machine.model) : undefined;
  return <RailSection title="Printer" summary={<PrinterSummary/>} meta={ready && <PrinterChangesMark/>} actions={<>
    <RailAction glyph="settings" label="Edit printer" disabled={!ready} onClick={() => edit('machine', name)}/>
    {ready && <SlotMenu/>}
    <RailAction glyph="back" label="Hide sidebar (Ctrl+\\)" onClick={() => toggleSidebar(true)}/>
  </>}>
    <div className="rail-row rail-printer">
      <div className="rail-lead">{cover && failedCover !== cover ? <img className="rail-cover" src={cover} alt="" loading="lazy" width={40} height={40} onError={() => setFailedCover(cover)}/> : <span className="rail-cover" aria-hidden="true"/>}<PrinterLive/></div>
      <div className="rail-printer-controls"><PresetCombo type="machine"/>{ready && <PlateTypeField bare/>}<RecordProblem kind="machine" id={name}/></div>
    </div>
    {ready && <SlotRows/>}
  </RailSection>;
}
const noticeActions = { use: () => projectSlots.send({ type: 'USE' }), keep: () => projectSlots.send({ type: 'KEEP' }), dismiss: () => projectSlots.send({ type: 'DISMISS' }) };
function ProjectSlotsChoice() {
  const { value, context } = useMachine(projectSlots);
  const notice = noticeOf(value, context.offer, context.error);
  return notice ? <ProjectNoticeRow notice={notice} actions={noticeActions}/> : null;
}

function SlotRows() {
  const printer = useStore(printerRecord), slots = (printer?.slots ?? []).map((slot) => slot.filament);
  const mixes = useStore(slotMixes), physical = Math.max(1, slots.length), total = physical + Object.keys(mixes).length;
  const [chosen, choose] = useState(0), at = Math.min(chosen, total - 1), mix = at >= physical ? mixes[at] : undefined;
  const toolheads = useStore(s => s.printerConnections.status[s.printer]?.toolheads);
  const connected = useStore(s => s.printerConnections.connections.some(c => c.printer === s.printer && c.kind === 'bambu-lan')) || !!toolheads;
  const read = usePrinterSlots(connected ? printer?.id : undefined), reports = read.slots;
  const linking = useStore(s => { const st = s.printerConnections.status[s.printer]; return !st || st.link === 'connecting'; });
  const listed = useStore(s => s.printerConnections.enabled !== null);
  const boot = bootShape(printer?.id), bootSlots = boot?.slots.length === slots.length ? boot.slots : undefined;
  const awaiting = (listed ? connected : !!boot?.connected) && (linking || (!reports && !read.error));
  const PENDING = '\u0000';
  const types = useStore(s => slotFilaments(s).map((f, i) => { const v = selectionValues(s, 'filament', i); return f && v.state === 'ready' ? String(valueAt(v.values.filament_type, 0) ?? '') : PENDING; }).join('\n')).split('\n').map((t) => t === PENDING ? undefined : t);
  const names = useStore(s => slots.map((f) => f ? profileInfo(s, 'filament', f).name : '').join('\n')).split('\n');
  const colours = useStore(s => Array.from({ length: total }, (_, i) => slotColour(s, i)).join('\n')).split('\n');
  const reportOf = (i: number) => reports?.online ? reportForSlot(reports.slots, printer?.slots ?? [], i) : undefined;
  const inTray = useStore(s => slots.map((f, i) => {
    const r = reportOf(i);
    if (!printer || !r) return '';
    if (!isToolheadSlot(r.slot)) return f ? '' : trayLibraryFilament(s, printer.id, r) ?? '';
    if (f && !mismatch(r.tray.type, types[i] ?? '')) return '';
    const found = r.tray.type ? suggestFilament(toolheads?.[i], s.records.filaments) : undefined;
    return found && found !== f ? found : '';
  }).join('\n')).split('\n');
  const live = awaiting || !!reports?.online;
  const unknown = !listed || awaiting || (!!reports?.online && types.some((t, i) => !!slots[i] && t === undefined));
  const group = useRef<HTMLDivElement>(null), [kept, setKept] = useState<number | null>(null);
  useLayoutEffect(() => {
    const aside = group.current?.closest('aside');
    setKept(unknown && aside && printer ? railSlotsHeight(printer.id, aside.getBoundingClientRect().width, slots.length) : null);
  }, [unknown, printer?.id, slots.length]); // eslint-disable-line react-hooks/exhaustive-deps
  const groups = tileGroups(printer, physical, total), order = groups.flatMap((g) => g.slots), lanes = groups.some((g) => g.label);
  const name = slotName(printer, physical, at), feed = feedOf(printer?.model);
  const machine = useStore(printerPreset), max = capacity(machine), addable = !feed && max > 1 && slots.length < max;
  const removable = !!mix || (!feed && slots.length > 1);
  const loadedColour = (i: number) => { const r = reportOf(i); return r?.tray.type && /^#[\da-f]{6}/i.test(r.tray.colour) ? r.tray.colour.slice(0, 7).toUpperCase() : undefined; };
  const noteOf = (i: number) => {
    const r = reportOf(i), now = slots[i] ? materialNote(r?.tray.type ?? '', names[i], types[i]) : null, held = bootSlots?.[i]?.note;
    return slotNote(r, now ?? (slots[i] && types[i] === undefined && held ? materialNote(held.tray, names[i] || held.name, held.type) : null));
  };
  const tile = (i: number) => {
    const r = reportOf(i), isMix = i >= physical, picked = isMix || !!slots[i], loaded = loadedColour(i);
    const colour = picked && colours[i] !== EMPTY_SLOT_COLOUR ? colours[i] : undefined, off = !!loaded && (!picked || (!isMix && loaded !== colour?.toUpperCase()));
    const type = isMix ? 'Mix' : picked ? (types[i] === undefined ? '\u00a0' : types[i] || '\u2014') : r?.tray.type || 'Empty';
    const warn = (!isMix && !picked && !!r?.tray.type) || (!!slots[i] && !!r?.tray.type && mismatch(r.tray.type, types[i] ?? ''));
    const left = r && r.remaining != null && r.remaining >= 0 ? `${Math.min(100, r.remaining)}%` : '';
    return <button key={i} type="button" className="rail-tile" data-slot={i} aria-pressed={i === at} aria-label={`${slotName(printer, physical, i)}: ${isMix ? 'mix' : picked ? names[i] || type : 'empty'}${left ? `, ${left}` : ''}`}
      tabIndex={i === at ? 0 : -1} onClick={() => choose(i)}>
      <span className={`rail-tile-swatch${colour ? '' : ' is-empty'}`} style={colour ? { backgroundColor: colour } : undefined} data-ink={colour ? inkOn(colour) : undefined}>
        <span className="rail-tile-n">{i + 1}</span>{off && <span className="rail-tile-loaded" style={{ backgroundColor: loaded }}/>}
      </span>
      <span className={`rail-tile-type${warn ? ' is-warn' : !picked && !r?.tray.type ? ' is-off' : ''}`}>{type}</span>
      {live && <span className={`rail-tile-left${r?.remaining === 0 ? ' is-warn' : ''}`}>{left || '\u00a0'}</span>}
    </button>;
  };
  const move = (e: KeyboardEvent<HTMLDivElement>) => {
    const step = e.key === 'ArrowRight' || e.key === 'ArrowDown' ? 1 : e.key === 'ArrowLeft' || e.key === 'ArrowUp' ? -1 : 0;
    if (!step) return;
    e.preventDefault();
    e.stopPropagation();
    const next = order[(order.indexOf(at) + step + order.length) % order.length];
    choose(next);
    group.current?.querySelector<HTMLElement>(`.rail-tile[data-slot="${next}"]`)?.focus();
  };
  const r = reportOf(at), note = mix ? null : noteOf(at), loaded = loadedColour(at), held = awaiting && !mix && (bootSlots ? bootSlots[at]?.report : true);
  const report = mix ? '' : r ? reportText(r).replace(/^Printer: /, '').replace(/^empty\b/, 'Empty') : 'Empty';
  return <div ref={group} className="rail-slots" role="group" aria-label="Slots" style={kept ? { minHeight: kept } : undefined} data-kept={kept ? '' : undefined}><ProjectSlotsChoice/>
    <div className="rail-tiles" data-live={live ? '' : undefined} onKeyDown={move}>
      {groups.map((g, k) => <div key={k} className="rail-tile-group">
        {lanes && <span className="rail-tile-lane">{g.label || '\u00a0'}</span>}
        <div className="rail-tile-row">{g.slots.map(tile)}{addable && k === groups.length - 1 && <button type="button" className="rail-tile rail-tile-add" aria-label="Add slot" onClick={addFilament}><Glyph name="plus"/></button>}</div>
      </div>)}
    </div>
    <div className="rail-slot-edit">
      <div className="rail-edit-row">
        <span className="rail-slot-name" title={name}>{name}</span>
        {mix ? <>
          <span className="color-trigger" data-ink={inkOn(colours[at])} style={{ backgroundColor: colours[at], cursor: 'default' }} aria-hidden="true">{at + 1}</span>
          <span className="rail-mix-parts">Slots {mix.components.join(' + ')}</span>
        </> : <PresetCombo type="filament" slot={at}/>}
        <span className="rail-tail">
          {mix ? <RailAction glyph="edit" label="Edit mixed filaments" onClick={() => setState({ appDialog: 'mixed' })}/>
            : <><ChangesMark type="filament" slot={at} compact/><RailAction glyph="settings" label={`Edit ${name} filament`} disabled={!slots[at]} onClick={() => edit('filament', slots[at])}/></>}
          {removable && <RailAction glyph="trash" label={`Remove ${name}`} onClick={() => removeSlot(at)}/>}
        </span>
      </div>
      {live && <div className="rail-edit-row rail-slot-printer">
        <span className="rail-slot-name">Printer</span>
        <span className="rail-slot-loaded">{loaded && <span className="rail-tile-loaded" style={{ backgroundColor: loaded }}/>}</span>
        <span className="rail-slot-report">
          {held && !r ? <><span className="skel-line" style={{ display: 'inline-block', width: '60%' }}>{'\u00a0'}</span>{note && <HeldText className="rail-slot-mismatch" text={note}/>}</>
            : <><span className="rail-slot-text" title={report}>{report}</span>{note && <span className="rail-slot-mismatch" role="note" title={note}>{note}</span>}</>}
        </span>
        <button type="button" className="btn rail-slot-use" style={inTray[at] && !mix ? undefined : { visibility: 'hidden' }} tabIndex={inTray[at] && !mix ? undefined : -1}
          onClick={() => inTray[at] && void requestPreset('filament', at, inTray[at])}>Use</button>
      </div>}
    </div>
  </div>;
}
function SlotMenu() {
  const machine = useStore(printerPreset), record = useStore(printerRecord), slots = record?.slots.length ?? 0, feed = feedOf(record?.model);
  const connected = useStore(s => s.printerConnections.connections.some(c => c.printer === s.printer && c.kind === 'bambu-lan'));
  const max = capacity(machine), units = feed && record ? unitsOf(feed, record) : [];
  const attach = (next: { nozzle: number }[]) => record && feed && void import('../printers/device-slots').then(({ setUnits }) => setUnits(record.id, next, feed.unit)).catch((e: Error) => toast('sidebar_failed', { detail: e.message }));
  const nozzleFor = () => feed?.external === 'perNozzle' ? [...Array((feed.nozzles ?? ['']).length).keys()].sort((a, b) => units.filter(u => u.nozzle === a).length - units.filter(u => u.nozzle === b).length)[0] : 0;
  const items: MenuEntry[] = !feed ? [
    ...(max > 1 && slots < max ? [{label: 'Add slot', action: addFilament}] : []),
    ...(slots > 1 ? [{label: `Remove slot ${slots}`, action: () => removeSlot(slots - 1)}] : []),
  ] : connected ? [] : [
    ...(units.length < feed.maxUnits ? [{label: `Attach ${feed.unit} (${feed.slots} slots)`, action: () => attach([...units, {nozzle: nozzleFor()}])}] : []),
    ...(units.length > 0 ? [{label: units.length > 1 ? `Detach ${feed.unit} ${units.length}` : `Detach ${feed.unit}`, action: () => attach(units.slice(0, -1))}] : []),
  ];
  return <FilamentMenu extra={items}/>;
}
const DETAIL = [['simple', 'Simple'], ['advanced', 'Advanced'], ['develop', 'Expert']] as const;
type Detail = (typeof DETAIL)[number][0];
function ViewChoices() {
  const mode = useStore(effectiveMode), detail: Detail = mode === 'developer' ? 'develop' : mode;
  const setDetail = (id: Detail) => { savePreferences({'orca.settings_detail': id, 'orca.developer_mode': '0'}); setState({uiMode: id, developerMode: false}); };
  const items: MenuEntry[] = DETAIL.map(([id, text]) => ({label: text, role: 'menuitemradio', checked: id === detail, action: () => setDetail(id)}));
  const label = DETAIL.find(([id]) => id === detail)?.[1] ?? 'Simple';
  return <>
    <span className="rail-menus"><MenuButton className="rail-menu" label={`Settings detail: ${label}`} items={items}>{label}<Caret/></MenuButton></span>
    <MenuButton className="icon-btn rail-act rail-menus-folded" label="View options" items={[{label: 'Detail', header: true}, ...items]}><Glyph name="view"/></MenuButton>
  </>;
}
function SliceSummary() {
  const summary = useStore(s => s.tab !== 'preview' && s.job.state === 'done' && !s.job.stale && s.job.status?.record ? nativeSurfaceSummary(s.job.status.record) : null);
  return summary ? <div className="engine-line" role="status">{summary}</div> : null;
}
export function Sidebar() {
  const ready = useStore(hasPrinter), process = useStore(s => s.process), processName = useStore(s => presetName('process', s.process));
  const loading = useStore(s => !s.api || s.profileLibraryLoad.state === 'loading');
  const opening = useMachine(project, (p) => p.value === 'blank' || p.value === 'opening') && !!urlProject();
  const aside = useRef<HTMLElement>(null);
  useEffect(() => {
    const el = aside.current;
    if (!el) return;
    let timer = 0;
    const save = () => { clearTimeout(timer); timer = window.setTimeout(() => { if (el.querySelectorAll(':scope > section.rail-section').length > 1) rememberRailLayout(el, railWidthNow()); }, 500); };
    const sizes = new ResizeObserver(save);
    const watch = () => { sizes.disconnect(); sizes.observe(el); el.querySelectorAll(':scope > section.rail-section').forEach((section) => sizes.observe(section)); save(); };
    const sections = new MutationObserver(watch);
    sections.observe(el, { childList: true }); watch();
    return () => { clearTimeout(timer); sizes.disconnect(); sections.disconnect(); };
  }, [ready, loading, opening]);
  if ((!ready && loading) || opening) return <SidebarSkeleton/>;
  return <aside ref={aside} className="sidebar scroll-fade">
    <ProfileLibraryNotice/>
    <PrinterSection/>
    {ready && <>
      <RailSection title="Print settings" summary={processName} className="process-section" meta={<ChangesMark type="process"/>} actions={<><ViewChoices/><RailAction glyph="settings" label="Edit print settings" disabled={!process} onClick={() => edit('process', process)}/><PresetActions type="process"/></>}>
        <div className="rail-row rail-row-wide"><PresetCombo type="process"/></div>
        <AutoInputs/>
        <div className="process-panel"><Suspense fallback={<SettingsSkeleton/>}><SettingsTab type="process" compact hidePreset/></Suspense></div>
      </RailSection>
      <SliceSummary/>
    </>}
  </aside>;
}
