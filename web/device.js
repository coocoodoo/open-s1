'use strict';
// Device page: 3D view, print progress, spools; Files page: gallery and print dialog.

const $ = id => document.getElementById(id);
const jobView = new ModelView($('viewer'));
let dialogView = null;          // made when the dialog first opens
let shownKey = null;            // preview in the main view
let shownFile = null;
let live = { layer: -1, frac: 1 };
let following = true;           // false while the user looks at another layer
let lastState = null;

const previewURL = (key, ext) => `/opens1/preview/file/${key}.${ext}`;
const shortName = path => String(path || '').split('/').pop().replace(/\.(gcode|gco|g)$/i, '');

function shortTime(sec) {
  const h = Math.floor(sec / 3600), m = Math.floor((sec % 3600) / 60);
  return h ? `${h} h ${String(m).padStart(2, '0')} min` : `${m} min`;
}

function redrawViews() {
  jobView.draw();
  if (dialogView) dialogView.draw();
}

// ---------------------------------------------------------------------------
// Running print
// ---------------------------------------------------------------------------

function showImage(img, src) {
  if (img.dataset.src === src) return;
  img.dataset.src = src;
  img.hidden = !src;
  if (src) img.src = src; else img.removeAttribute('src');
}

// The slicer's own picture stands in until the 3D preview exists.
const slicerPictures = new Map();
async function slicerPicture(path) {
  if (!slicerPictures.has(path)) {
    slicerPictures.set(path, apiGet('/server/files/metadata?filename=' + encodeURIComponent(path))
      .then(r => (r.result && r.result.thumbnail_b64 ? 'data:image/png;base64,' + r.result.thumbnail_b64 : '')).catch(() => ''));
  }
  return slicerPictures.get(path);
}

function renderJob(data) {
  lastState = data;
  const job = data.job;
  if (!job) return;
  const busy = job.active, finished = !busy && job.file && ['complete', 'cancelled', 'error'].includes(job.state);
  const hasJob = busy || finished;

  $('jobCard').classList.toggle('idle', !hasJob);
  const badge = $('printState');
  badge.textContent = job.stage;
  badge.className = 'badge' + (job.paused ? ' warn-badge' : busy ? ' on' : job.state === 'error' || job.state === 'cancelled' ? ' bad' : '');
  $('printFilename').textContent = hasJob ? shortName(job.file) : 'No print running';
  const pct = hasJob ? Math.floor((job.progress || 0) * 100) : 0;
  $('jobMeta').hidden = $('jobBar').hidden = !!job.task; // leveling and the like have no percentage or layers
  $('progressFill').style.width = pct + '%';
  $('progressPct').textContent = pct + '%';
  $('printTime').textContent = fmtTime(job.elapsed);
  $('printLayer').textContent = job.layers ? `Layer ${job.layer} / ${job.layers}` : `Layer ${job.layer}`;
  const ends = new Date(Date.now() + job.remaining * 1000);
  $('jobRemain').textContent = busy && job.remaining >= 0
    ? `${shortTime(job.remaining)} left, ends ${String(ends.getHours()).padStart(2, '0')}:${String(ends.getMinutes()).padStart(2, '0')}` : '';
  $('jobMaterial').innerHTML = hasJob ? (job.colors || []).map(c => `<i class="swatch" style="background:rgb(${c.map(Number).join(',')})"></i>`).join('') + esc(job.material || '') : '';
  $('btnPause').hidden = !busy || job.paused || job.state === 'preparing';
  $('btnResume').hidden = !job.paused;
  $('btnCancel').hidden = !busy || !job.can_stop;
  $('btnSkip').hidden = !busy || job.state === 'preparing';
  $('btnFiles').hidden = busy;

  $('pauseWhy').hidden = !job.why;
  $('pauseWhy').textContent = job.why || '';
  $('pauseRow').hidden = !busy || !!job.task || !job.layers;
  $('pauseLayer').max = job.layers || '';
  pausesNow = job.pause_at || [];
  const chips = pauseChips(pausesNow, 'removePause');
  if ($('pauseList').innerHTML !== chips) $('pauseList').innerHTML = chips;

  document.title = busy ? (job.task ? '' : pct + '% ') + shortName(job.file) : 'Open S1 · Kobra S1';
  renderResume(data);
  renderQueueBox(data);
  renderExtras(data.settings);
  renderCalibration(data);
  fillTestSources(data);
  showJobModel(job, hasJob && !job.task);
  const gm = (data.status && data.status.gcode_move) || {}, p = gm.gcode_position;
  jobView.setHead(busy && job.state === 'printing' && job.layer > 0 && p ? [p[0], p[1], p[2]] : null);
}

// Layers to pause before: of the running print, and of the one in the dialog.
let pausesNow = [], dialogPauses = [];
const pauseChips = (list, fn) => list.map(n => `<button class="pause-chip" onclick="${fn}(${Number(n)})" title="Take it off the list">${Number(n)} &times;</button>`).join('');

async function setPauses(layers) {
  const r = await apiPost('/opens1/pause_at', { layers });
  toast(r.error ? r.error.message : r.layers.length ? `The print pauses before layer ${r.layers.join(', ')}` : 'The print does not pause');
  pollState();
}
function addPause() {
  const n = Number($('pauseLayer').value);
  if (!n) { toast('Enter the number of a layer'); return; }
  $('pauseLayer').value = '';
  setPauses([...pausesNow, n]);
}
const removePause = n => setPauses(pausesNow.filter(x => x !== n));

function addDialogPause() {
  const n = Number($('dialogLayer').value);
  if (n < 2) { toast('Move the slider to the layer first'); return; }
  if (!dialogPauses.includes(n)) dialogPauses = [...dialogPauses, n].sort((a, b) => a - b);
  showDialogPauses();
}
function removeDialogPause(n) { dialogPauses = dialogPauses.filter(x => x !== n); showDialogPauses(); }
function showDialogPauses() {
  $('dialogPauses').hidden = !dialogPauses.length;
  $('dialogPauses').innerHTML = '<span>Pause before layer</span>' + pauseChips(dialogPauses, 'removeDialogPause');
}

async function showJobModel(job, hasJob) {
  const msg = $('viewerMsg'), poster = $('viewerPoster'), thumb = $('jobThumb'), printer = $('idlePrinter');
  printer.hidden = hasJob;
  $('viewer').hidden = !hasJob;
  const art = ledOn ? 'printer_lit.svg' : 'printer.svg'; // follows the real chamber light
  if (!printer.src.endsWith('/' + art)) printer.src = art;
  if (!hasJob) {
    shownKey = shownFile = null;
    jobView.setModel(null);
    showImage(poster, ''); showImage(thumb, '');
    msg.textContent = job.task ? `${job.file}: ${job.stage}` : 'Start a print to see it here in 3D';
    msg.classList.toggle('stage-big', !!job.task);
    msg.hidden = false; $('layerBar').hidden = true;
    return;
  }
  if (!job.preview) {
    if (shownFile !== job.file) {
      shownFile = job.file; shownKey = null;
      jobView.setModel(null);
      $('layerBar').hidden = true;
      const pic = await slicerPicture(job.file);
      if (shownFile !== job.file || shownKey) return;
      showImage(poster, pic); showImage(thumb, pic);
      msg.textContent = 'The 3D view is prepared when the printer is not printing';
      msg.hidden = false;
    }
    return;
  }
  jobView.setColors(job.colors);
  if (shownKey !== job.preview) {
    const key = shownKey = job.preview;
    shownFile = job.file; following = true;
    const tint = (job.colors || []).map(c => c.map(v => Number(v).toString(16).padStart(2, '0')).join('')).join('-');
    const pic = previewURL(key, 'png') + (tint ? '?colors=' + tint : ''); // in the colour of the loaded spool
    showImage(poster, pic); showImage(thumb, pic);
    msg.hidden = true;
    if (!jobView.ok) return; // no WebGL: the picture stays
    try {
      const model = await ModelView.fetch(key);
      if (shownKey !== key) return;
      jobView.setModel(model);
      poster.hidden = true;
      $('layerSlider').max = model.layers;
      $('layerBar').hidden = false;
      renderLegend(model);
    } catch (e) {
      shownKey = null; // try again on the next update
      return;
    }
  }
  const m = jobView.model;
  if (!m) return;
  if (!job.active) live = { layer: -1, frac: 1 };
  else {
    const l = Math.min(Math.max(0, job.layer - 1), m.layers - 1), span = m.offset[l + 1] - m.offset[l];
    const frac = job.layer < 1 ? 0 : span > 0 ? (job.file_pos - m.offset[l]) / span : 1;
    live = { layer: l, frac: Math.min(1, Math.max(0, frac)) };
  }
  if (following) followLive();
}

function followLive() {
  following = true;
  const m = jobView.model;
  if (!m) return;
  jobView.setLayer(live.layer, live.frac);
  const n = live.layer < 0 ? m.layers : live.layer + 1;
  $('layerSlider').value = n;
  $('layerOut').textContent = `${n} / ${m.layers}`;
  $('layerLive').classList.add('on');
}

function scrubLayer(v) {
  following = false;
  const m = jobView.model;
  if (!m) return;
  jobView.setLayer(Number(v) - 1, 1);
  $('layerOut').textContent = `${v} / ${m.layers}`;
  $('layerLive').classList.remove('on');
}

function toggleLineTypes() {
  jobView.byType = !jobView.byType;
  $('viewColorBtn').textContent = jobView.byType ? 'Filament colour' : 'Line types';
  $('typeLegend').hidden = !jobView.byType;
  jobView.draw();
}

function renderLegend(model) {
  $('typeLegend').innerHTML = [...model.used].sort((a, b) => a - b).filter(t => LINE_TYPES[t]).map(t => {
    const [name, c] = LINE_TYPES[t];
    return `<span><i style="background:rgb(${c.map(v => Math.round(v * 255)).join(',')})"></i>${name}</span>`;
  }).join('');
}

function showView(which) {
  const cam = which === 'camera';
  document.querySelectorAll('.view-chip').forEach(b => b.classList.toggle('active', b.dataset.view === which));
  $('modelBox').hidden = $('modelTools').hidden = cam;
  $('camBox').hidden = $('cameraTools').hidden = !cam;
  if (cam !== camStreaming) toggleCam(); // the camera only runs while it is on screen
  jobView.draw();
}

async function jobAction(url, label) {
  toast(label);
  const r = await apiPost(url);
  if (r.error) toast(r.error.message);
  pollState();
}

// ---------------------------------------------------------------------------
// First layer height
// ---------------------------------------------------------------------------

let savedTrim = 0;
const signed = v => (v < 0 ? '' : '+') + Number(v || 0).toFixed(2) + ' mm';

function renderTrim(t) {
  savedTrim = t.saved || 0;
  $('zTrimVal').textContent = signed(savedTrim);
  $('zKeep').disabled = !t.unsaved;
  $('zKeep').textContent = t.unsaved ? `Keep ${signed(t.unsaved)} for all prints` : 'Keep for all prints';
}

async function saveZTrim() {
  const r = await apiPost('/opens1/zoffset', { save: true });
  if (!r.error) renderTrim(r);
  toast(r.error ? r.error.message : `Every print now starts with ${signed(r.saved)}`);
}

async function setZTrim(delta) {
  const r = await apiPost('/opens1/zoffset', { trim: Math.round((savedTrim + delta) * 1000) / 1000 });
  if (!r.error) renderTrim(r);
}

// ---------------------------------------------------------------------------
// Spools
// ---------------------------------------------------------------------------

function spoolSVG(rgb, loaded) {
  const fill = rgb ? `rgb(${rgb.map(Number).join(',')})` : 'var(--surface-alt)';
  return `<svg class="spool${loaded ? ' loaded' : ''}" viewBox="0 0 84 100" aria-hidden="true">
    <ellipse class="back" cx="25" cy="50" rx="13" ry="46"/>
    <path d="M25 10h32v80H25z" fill="${fill}"/><ellipse cx="25" cy="50" rx="11" ry="40" fill="${fill}"/>
    <ellipse class="front" cx="58" cy="50" rx="13" ry="46"/><ellipse class="hole" cx="58" cy="50" rx="4.500" ry="12"/></svg>`;
}

let spoolHTML = '';
function renderSpools(hub, status) {
  const cur = String(status.current_filament || '');
  const html = (hub.slots || []).map(s => {
    const i = Number(s.index), empty = !s.status || s.status === 'empty';
    const loaded = !Number(status.ext_spool) && cur === `${hub.id || 0}-${i}`, at = (hub.id || 0) * 4 + i;
    const rgb = !empty && s.color && s.color.length >= 3 ? s.color.slice(0, 3) : null;
    return `<div class="ace-slot"><button class="ace-slot-card${loaded ? ' current' : ''}" onclick="aceSlotSwitch(${i})" title="Load slot ${at + 1}">
      <span class="ace-slot-mat">${esc(empty ? 'Empty' : kindName(s.type) || 'Unknown')}</span>${spoolSVG(rgb, loaded)}
      <span class="ace-slot-top">${at + 1}</span><span class="ace-slot-st">${loaded ? 'In the nozzle' : esc(s.status || 'standby')}</span>${!empty && spoolsLeft[at] !== undefined ? `<span class="ace-slot-left">${Math.round(spoolsLeft[at])} g left</span>` : ''}</button>
      <button class="btn btn-sm btn-plain" onclick="openSlot(${i})"${empty ? ' disabled' : ''} aria-label="Change what is in slot ${at + 1}">Change</button></div>`;
  }).join('');
  aceHub = hub;
  if (html !== spoolHTML) { spoolHTML = html; $('aceSlotsBar').innerHTML = html; }
}

// ---------------------------------------------------------------------------
// What is in a slot: material and colour
// ---------------------------------------------------------------------------

// Which of several ACEs is shown. The slots of the second one are 5 to 8.
let aceShown = null;
const aceBase = () => (aceHub.id || 0) * 4;
function shownHub(hubs) {
  hubs.forEach((h, i) => { h.id = Number(h.id ?? i); });
  const hub = hubs.find(h => h.id === aceShown) || hubs[0], html = hubs.map(h =>
    `<button class="seg-btn${h.id === hub.id ? ' active' : ''}" onclick="showAce(${h.id})">ACE ${h.id + 1}</button>`).join('');
  aceHub = hub;
  $('aceTabs').hidden = hubs.length < 2;
  if ($('aceTabs').dataset.html !== html) { $('aceTabs').dataset.html = html; $('aceTabs').innerHTML = html; }
  document.querySelectorAll('.feed-btn').forEach((b, i) => { b.textContent = `Feed ${aceBase() + i + 1}`; });
  return hub;
}
function showAce(id) { aceShown = id; pollState(); }

let aceHub = {}, slotKinds = null, slotNow = 0, spoolsLeft = {};
const sameKind = s => String(s || '').trim().replace(/[\s-]+/g, ' ').toUpperCase();
const allKinds = () => (slotKinds ? slotKinds.groups : []).flatMap(g => g.kinds);
const kindName = t => (allKinds().find(k => sameKind(k.name) === sameKind(t)) || { name: t }).name; // the ACE writes "PLA SILK"
const hexOf = c => '#' + c.slice(0, 3).map(v => Number(v).toString(16).padStart(2, '0')).join('');

async function loadKinds() {
  if (slotKinds) return true;
  const r = await apiGet('/opens1/ace/kinds').catch(() => null);
  if (r && r.groups) { slotKinds = r; spoolHTML = ''; }
  return !!slotKinds;
}

async function openSlot(i) {
  const s = (aceHub.slots || []).find(x => Number(x.index) === i);
  if (!s) return;
  if (!await loadKinds()) { toast('The printer does not answer. Try again'); return; }
  slotNow = i;
  $('slotTitle').textContent = `What is in slot ${aceBase() + i + 1}`;
  const now = kindName(s.type), known = allKinds().some(k => k.name === now);
  $('slotKind').innerHTML = (known ? '' : `<option value="${esc(now || '')}">${esc(now || 'Choose one')}</option>`)
    + slotKinds.groups.map(g => `<optgroup label="${esc(g.name)}">${g.kinds.map(k => `<option>${esc(k.name)}</option>`).join('')}</optgroup>`).join('');
  $('slotKind').value = now || '';
  $('slotColors').innerHTML = slotKinds.colors.map(c =>
    `<button class="swatch" style="background:${hexOf(c.rgb)}" data-hex="${hexOf(c.rgb)}" title="${esc(c.name)}" aria-label="${esc(c.name)}" onclick="pickSlotColor('${hexOf(c.rgb)}')"></button>`).join('');
  $('slotTag').hidden = Number(s.rfid) !== 2;
  $('slotLeft').value = spoolsLeft[aceBase() + i] === undefined ? '' : Math.round(spoolsLeft[aceBase() + i]);
  pickSlotColor(hexOf(s.color && s.color.length >= 3 ? s.color : [255, 255, 255]));
  slotLook();
  if (!$('slotDialog').open) $('slotDialog').showModal();
}

function pickSlotColor(hex) {
  $('slotColor').value = hex;
  document.querySelectorAll('#slotColors .swatch').forEach(b => b.classList.toggle('active', b.dataset.hex === hex.toLowerCase()));
}

function slotLook() {
  const k = allKinds().find(x => x.name === $('slotKind').value);
  $('slotOrca').textContent = k ? `When you press the sync button in OrcaSlicer, it takes ${k.preset}.` : '';
}

async function saveExtLeft() {
  const v = $('extLeft').value.trim();
  const l = await apiPost('/opens1/ace/spools', { slot: 'ext', left: v === '' ? null : Number(v) });
  if (l.error) { toast(l.error.message); return; }
  spoolsLeft = l.left;
  toast(v === '' ? 'Not known any more' : `${v} g are left on the holder`);
}

async function saveSlot(tag) {
  const h = $('slotColor').value, body = { id: aceHub.id || 0, index: slotNow };
  if (tag) body.tag = true;
  else {
    if (!$('slotKind').value) { toast('Choose the material'); return; }
    body.type = $('slotKind').value;
    body.color = [1, 3, 5].map(i => parseInt(h.slice(i, i + 2), 16));
  }
  const r = await apiPost('/opens1/ace/slot/info', body);
  if (r.error) { toast(r.error.message); return; }
  const left = $('slotLeft').value.trim(), was = spoolsLeft[aceBase() + slotNow];
  if (left !== (was === undefined ? '' : String(Math.round(was)))) {
    const l = await apiPost('/opens1/ace/spools', { slot: String(aceBase() + slotNow), left: left === '' ? null : Number(left) });
    if (l.error) { toast(l.error.message); return; }
    spoolsLeft = l.left;
  }
  $('slotDialog').close();
  toast(`Slot ${aceBase() + slotNow + 1} is now ${r.slot.type || 'unknown'}`);
  pollState();
}

// ---------------------------------------------------------------------------
// Files
// ---------------------------------------------------------------------------

let fileList = [];

async function loadFiles() {
  const box = $('fileList');
  loadStorage();
  try {
    fileList = (await apiGet('/server/files/list')).result || [];
  } catch (e) {
    box.textContent = 'The file list could not be loaded';
    return;
  }
  $('fileCount').textContent = fileList.length || '';
  renderFiles();
}

const CUBE = '<svg class="ico" viewBox="0 0 24 24"><path d="M12 3l8 4.500v9L12 21l-8-4.500v-9z"/><path d="M4 7.500l8 4.500 8-4.500M12 12v9"/></svg>';

// The slicer's picture sits inside the G-code, so the printer has to open each file for it. Only
// ask for files that are on screen, and only two at a time.
const pictureQueue = [];
let picturesBusy = 0;
const pictureWatcher = new IntersectionObserver(entries => {
  for (const e of entries) {
    const at = pictureQueue.indexOf(e.target);
    if (e.isIntersecting && at < 0) pictureQueue.push(e.target);
    else if (!e.isIntersecting && at >= 0) pictureQueue.splice(at, 1);
  }
  loadPictures();
}, { rootMargin: '200px' });

function loadPictures() {
  while (picturesBusy < 2 && pictureQueue.length) {
    const box = pictureQueue.shift();
    pictureWatcher.unobserve(box);
    picturesBusy++;
    slicerPicture(box.dataset.slicer).then(src => {
      if (src) { const img = new Image(); img.alt = ''; img.src = src; box.replaceChildren(img); }
    }).finally(() => { picturesBusy--; loadPictures(); });
  }
}

const fileOrder = {
  new: (a, b) => b.modified - a.modified, big: (a, b) => b.size - a.size,
  long: (a, b) => (b.estimated_time || 0) - (a.estimated_time || 0), name: (a, b) => shortName(a.path).localeCompare(shortName(b.path), undefined, { numeric: true }),
};

function renderFiles() {
  const box = $('fileList'), words = $('fileSearch').value.toLowerCase().split(/\s+/).filter(Boolean);
  pictureWatcher.disconnect();
  pictureQueue.length = 0;
  if (!fileList.length) { box.innerHTML = '<div class="muted">No files yet. Send one from OrcaSlicer or drop it above.</div>'; return; }
  const shown = fileList.map((f, i) => ({ f, i })).filter(({ f }) => words.every(w => f.path.toLowerCase().includes(w)))
    .sort((a, b) => fileOrder[$('fileSort').value](a.f, b.f));
  if (!shown.length) { box.innerHTML = '<div class="muted">No file matches your search.</div>'; return; }
  box.innerHTML = shown.map(({ f, i }) => {
    const meta = [f.estimated_time ? shortTime(f.estimated_time) : '', f.layer_height ? f.layer_height + ' mm' : '', fmtSize(f.size)].filter(Boolean).join(' · ');
    const pic = f.opens1_preview ? `<img src="${previewURL(f.opens1_preview, 'png')}" alt="" loading="lazy" />` : CUBE;
    return `<article class="file-item">
      <button class="file-pic" ${f.opens1_preview ? '' : `data-slicer="${esc(f.path)}"`} onclick="openPrintDialog(${i})" title="Open in 3D">${pic}</button>
      <div class="file-name" title="${esc(f.path)}">${esc(shortName(f.path))}</div>
      <div class="file-meta" title="${esc(f.slicer || '')}">${esc(meta)}</div>
      <div class="file-actions">
        <button class="btn btn-sm btn-primary" onclick="openPrintDialog(${i})">Print</button>
        <a class="btn btn-sm btn-plain" href="/server/files/gcodes/${f.path.split('/').map(encodeURIComponent).join('/')}" download>Download</a>
        <button class="btn btn-sm btn-danger-outline" onclick="deleteFile(fileList[${i}].path)">Delete</button>
      </div></article>`;
  }).join('');
  for (const b of box.querySelectorAll('[data-slicer]')) pictureWatcher.observe(b);
}

// ---------------------------------------------------------------------------
// Print dialog
// ---------------------------------------------------------------------------

let dialogFile = null, dialogCheck = null;

async function openPrintDialog(index) {
  const f = dialogFile = fileList[index], s = (lastState && lastState.settings) || {};
  const busy = !!(lastState && lastState.job && lastState.job.active);
  $('dialogName').textContent = shortName(f.path);
  $('dialogFacts').innerHTML = [f.estimated_time && ['Time', shortTime(f.estimated_time)], f.layer_height && ['Layer height', f.layer_height + ' mm'], f.filament_total && ['Filament', (f.filament_total / 1000).toFixed(1) + ' m'], ['Size', fmtSize(f.size)]]
    .filter(Boolean).map(([k, v]) => `<div><span>${k}</span><strong>${esc(v)}</strong></div>`).join('');
  dialogCheck = null;
  $('dlgCalMode').value = s.auto_calibrate ? 'auto' : 'manual';
  renderCalChoice(null);
  $('dlgLevel').checked = !!s.print_auto_level;
  $('dlgFlow').checked = !!s.print_flow_cal;
  $('dlgVib').checked = !!s.print_vibration_cal;
  $('dlgTimelapse').checked = !!s.timelapse_enabled;
  $('dialogSlots').innerHTML = '';
  dialogPauses = [];
  showDialogPauses();
  $('dialogNote').classList.remove('warn');
  $('dialogNote').textContent = busy ? 'A print is running. You can start this one when it is done.' : '';
  $('dialogPrint').disabled = busy;
  $('dialogLayerBar').hidden = true;
  showImage($('dialogPoster'), f.opens1_preview ? previewURL(f.opens1_preview, 'png') : '');
  $('dialogMsg').hidden = !!f.opens1_preview;
  $('dialogMsg').textContent = busy ? 'The 3D view is prepared when the printer is not printing' : 'Preparing the 3D view';
  $('printDialog').showModal();
  if (!dialogView) { dialogView = new ModelView($('dialogViewer')); dialogView.ghost = false; }
  dialogView.setModel(null);
  if (!busy) loadSlotChoice(f);
  let key = f.opens1_preview;
  for (let i = 0; !key && !busy && i < 20 && dialogFile === f && $('printDialog').open; i++) { // just uploaded: being made now
    const r = await apiGet('/opens1/preview?filename=' + encodeURIComponent(f.path)).catch(() => ({}));
    if (r.ready) { key = r.key; loadFiles(); break; }
    if (r.info && r.info.error) { $('dialogMsg').textContent = 'This file has nothing to show in 3D'; return; }
    await new Promise(res => setTimeout(res, 1500));
  }
  if (!key || !dialogView.ok || dialogFile !== f) return;
  try {
    const m = await ModelView.fetch(key);
    if (dialogFile !== f) return;
    dialogView.setColors(m.hdr.colors);
    dialogView.setLayer(-1, 1);
    dialogView.setModel(m);
    $('dialogMsg').hidden = true;
    $('dialogPoster').hidden = true;
    $('dialogLayer').max = m.layers; // before the value, which is limited by it
    $('dialogLayer').value = m.layers;
    $('dialogLayerOut').textContent = m.layers + ' layers';
    $('dialogLayerBar').hidden = false;
  } catch (e) { /* the picture stays */ }
}

async function loadSlotChoice(f) {
  const c = await apiGet('/opens1/print/check?filename=' + encodeURIComponent(f.path)).catch(() => null);
  if (!c || dialogFile !== f) return;
  dialogCheck = c;
  renderCalChoice(c);
  if (c.short) $('dialogNote').textContent = c.short.join(' ');
  $('dialogNote').classList.toggle('warn', !!c.short);
  if (c.error && !c.slots || !c.ace_active) return;
  const a = c.analysis || {}, tools = a.tools && a.tools.length ? a.tools : [0];
  $('dialogSlots').innerHTML = tools.map(t => {
    const auto = c.mapping ? c.mapping[t] : undefined;
    const opts = c.slots.filter(s => s.status !== 'empty').map(s => `<option value="${s.index}" ${s.index === auto ? 'selected' : ''}>Slot ${s.index + 1}, ${esc(s.type || 'unknown')}</option>`).join('');
    const type = (a.filament_types || [])[t] || (a.filament_types || [])[0] || 'filament';
    return `<label class="line"><span>${esc(type)} from</span><select data-tool="${t}" data-auto="${auto ?? ''}">${auto === undefined ? '<option value="">Choose a slot</option>' : ''}${opts}</select></label>`;
  }).join('');
  if (c.error) $('dialogNote').textContent = c.error;
}

function scrubDialog(v) {
  const m = dialogView.model;
  if (!m) return;
  dialogView.setLayer(Number(v) >= m.layers ? -1 : Number(v) - 1, 1);
  $('dialogLayerOut').textContent = Number(v) >= m.layers ? m.layers + ' layers' : `${v} / ${m.layers}`;
}

function toggleDialogTypes() { dialogView.byType = !dialogView.byType; dialogView.draw(); }

// What is chosen in the dialog, as the printer wants it. The options that stay are saved.
async function dialogChoice() {
  const f = dialogFile, slots = {};
  let chosen = false;
  for (const sel of document.querySelectorAll('#dialogSlots select')) {
    if (sel.value === '') { $('dialogNote').textContent = 'Choose a slot first.'; return null; }
    slots[sel.dataset.tool] = Number(sel.value);
    if (sel.value !== sel.dataset.auto) chosen = true;
  }
  const mode = $('dlgCalMode').value, opt = { timelapse_enabled: $('dlgTimelapse').checked };
  if (mode !== 'skip') opt.auto_calibrate = mode === 'auto'; // skipping counts for this print only
  if (mode === 'manual') Object.assign(opt, { print_auto_level: $('dlgLevel').checked, print_flow_cal: $('dlgFlow').checked, print_vibration_cal: $('dlgVib').checked });
  const r = await apiPost('/opens1/settings', opt);
  if (r.error) { $('dialogNote').textContent = r.error.message; return null; }
  return { file: f.path, calibration: mode, ...(chosen ? { slots } : {}), ...(dialogPauses.length ? { pause_at: dialogPauses } : {}) };
}

async function printFromDialog() {
  const f = dialogFile;
  $('dialogPrint').disabled = true;
  $('dialogNote').textContent = 'Checking the file';
  const { file, ...choice } = (await dialogChoice()) || {};
  if (!file) { $('dialogPrint').disabled = false; return; }
  const r = await apiPost('/printer/print/start', { filename: file, ...choice });
  $('dialogPrint').disabled = false;
  if (r.error) { $('dialogNote').textContent = r.error.message; return; }
  $('printDialog').close();
  toast('Started ' + shortName(f.path));
  switchTab('dashboard', 'Device');
  pollState();
}

// ---------------------------------------------------------------------------
// Start
// ---------------------------------------------------------------------------

document.querySelectorAll('.wheel .seg').forEach(g => g.addEventListener('keydown', e => {
  if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); g.dispatchEvent(new MouseEvent('click', { bubbles: true })); }
}));

applyTheme(currentTheme);
loadCalibration();
loadAceConfig();
// The printer has no clock battery and no internet time: take the time from this browser.
apiPost('/opens1/time', { unix: Math.floor(Date.now() / 1000), offset: -new Date().getTimezoneOffset() }).catch(() => {});
