'use strict';
// Automatic calibration: what runs before a print, the flow test, and the saved filaments.

const AUTO_STEPS = { optAutoAll: 'auto_calibrate', optAutoStepLevel: 'auto_level', optAutoStepFlow: 'auto_flow', optAutoStepVib: 'auto_vibration', optCleanNozzle: 'clean_nozzle', optQuickBed: 'quick_bed_check', optAreaLevel: 'area_leveling' };

function renderCalibration(data) {
  const s = data.settings || {}, job = data.job || {};
  for (const [id, key] of Object.entries(AUTO_STEPS)) $(id).checked = !!s[key];
  $('autoSteps').hidden = !s.auto_calibrate;
  $('ownSteps').hidden = !!s.auto_calibrate;
  $('btnSkipCal').hidden = !job.can_skip;
  renderPadTest('flow', data.flow_test, job);
  renderPadTest('layer', data.layer_test, job);
  renderPadTest('ghost', data.ghost_test, job);
}

async function saveAutoOptions() {
  const body = {};
  for (const [id, key] of Object.entries(AUTO_STEPS)) body[key] = $(id).checked;
  const r = await apiPost('/opens1/settings', body);
  toast(r.error ? r.error.message : body.auto_calibrate ? 'Saved. Each print runs only what is needed' : 'Automatic calibration is off');
  pollState();
}

async function skipCalibration() {
  const r = await apiPost('/opens1/calibration/skip');
  toast(r.error ? r.error.message : 'The print starts after this step');
  pollState();
}

// Print dialog -----------------------------------------------------------------

function renderCalChoice(check) {
  const mode = $('dlgCalMode').value, plan = check && check.calibration && check.calibration[mode];
  $('dlgOwn').hidden = mode !== 'manual';
  const box = $('dlgPlan');
  box.hidden = mode === 'manual';
  if (mode === 'skip') { box.textContent = 'The print starts right away with the last measurements.'; return; }
  if (mode !== 'auto') return;
  if (!plan) { box.textContent = 'Only what this print needs is measured first.'; return; }
  const total = plan.reduce((sum, p) => sum + p.minutes, 0);
  box.innerHTML = plan.length
    ? plan.map(p => `<div><strong>${esc(p.title)}</strong> ${esc(p.why)}</div>`).join('') + `<div>About ${total} min before the print starts. You can skip it while it runs.</div>`
    : 'Nothing has to be measured for this print.';
}

// Flow calibration of a chosen filament -----------------------------------------

let flowChoices = [], flowExternal = [], flowPick = null;

async function openFlowCal() {
  const r = await apiGet('/opens1/calibrate/flow').catch(() => null);
  if (!r) { toast('The printer did not answer'); return; }
  flowChoices = r.slots || [];
  flowExternal = r.external || [];
  $('flowMaterial').innerHTML = flowExternal.map((c, i) => `<option value="${i}">${esc(c.type)}</option>`).join('');
  const usable = flowChoices.filter(c => !c.why);
  chooseFlow((usable.find(c => c.loaded) || usable[0] || { slot: -1 }).slot);
  if (!$('flowDialog').open) $('flowDialog').showModal();
}

function chooseFlow(slot) {
  flowPick = slot < 0 ? flowExternal[Number($('flowMaterial').value) || 0] : flowChoices.find(c => c.slot === slot);
  const tile = (c, name, note) => `<button class="flow-pick${c.slot === slot ? ' on' : ''}" aria-pressed="${c.slot === slot}" ${c.why ? 'disabled' : ''} onclick="chooseFlow(${c.slot})">
      <span class="muted">${name}</span><i class="swatch" style="background:${c.slot < 0 || c.empty ? 'transparent' : `rgb(${c.color.map(Number).join(',')})`}"></i>
      <strong>${esc(c.slot < 0 ? 'Spool holder' : c.empty ? 'Empty' : c.type || 'Unknown')}</strong><span class="muted">${esc(note)}</span></button>`;
  const note = c => c.why || (c.k ? 'Saved ' + c.k.toFixed(3) : 'New');
  $('flowPicks').innerHTML = flowChoices.map(c => tile(c, `Slot ${c.slot + 1}${c.loaded ? ', in the nozzle' : ''}`, c.empty ? '' : note(c))).join('') + tile({ slot: -1 }, 'External', slot < 0 ? note(flowPick) : '');
  $('flowMaterialLine').hidden = slot >= 0;
  $('flowTemp').value = flowPick.temp || '';
  $('flowStart').disabled = !!flowPick.why;
  flowTempChanged();
}

function pickFlowMaterial() { chooseFlow(-1); }

function flowTempChanged() {
  $('flowNote').textContent = flowPick.why ? flowPick.why
    : (flowPick.slot < 0 ? 'It takes about 6 minutes. The printer tells you when to push the filament in.' : 'It takes about 8 minutes.')
      + ' Use the temperature you print with. The build plate must be empty.';
}

async function startFlowCal() {
  const r = await apiPost('/opens1/calibrate/run', { kind: 'flow_pa', slot: flowPick.slot, material: flowPick.type, target_temp: Number($('flowTemp').value) || 0 });
  if (r.error) { $('flowNote').textContent = r.error.message; return; }
  $('flowDialog').close();
  toast('Started. A message tells when it is done');
  switchTab('dashboard', 'Device');
  pollState();
}

// Messages that have to be confirmed ---------------------------------------------

let shownNotice = null, confirmedNotice = 0;

function renderNotice(n) {
  const box = $('noticeDialog');
  if (!n || n.id === confirmedNotice) {
    shownNotice = null;
    if (box.open) box.close(); // confirmed on the printer
    return;
  }
  if (shownNotice && shownNotice.id === n.id) return;
  shownNotice = n;
  $('noticeTitle').textContent = n.title;
  $('noticeTitle').className = n.ok ? '' : 'warn';
  $('noticeText').textContent = n.text;
  $('noticeGo').hidden = !n.page;
  $('noticeGo').textContent = n.page === 'update' ? 'Show it' : 'Choose now';
  if (!box.open) box.showModal();
  if ($('tab-calibration').classList.contains('active')) { loadCalibration(); loadFilaments(); }
}

async function confirmNotice(go) {
  const n = shownNotice;
  $('noticeDialog').close();
  if (!n) return;
  confirmedNotice = n.id;
  shownNotice = null;
  if (go && n.page === 'update') switchTab('system', 'System');
  else if (go) { switchTab('dashboard', 'Device'); $(n.page.replace('test', 'TestCard')).scrollIntoView({ behavior: 'smooth' }); }
  const r = await apiPost('/opens1/notice', { confirm: n.id }).catch(() => null);
  // Not confirmed on the printer: it comes up again, instead of staying hidden and holding
  // back every message after it.
  if (!r || r.error) { confirmedNotice = 0; return; }
  renderNotice(r.notice);
}
$('noticeDialog').addEventListener('cancel', e => { e.preventDefault(); confirmNotice(false); }); // the Escape key

// Test prints with seven pads or sections: the user chooses the best one ----------------------

const percent = v => (v * 100).toFixed(1).replace('.0', '') + '%';
const height = v => (v < 0 ? '' : '+') + v.toFixed(2) + ' mm';

const PAD_TESTS = {
  flow: {
    url: '/opens1/flowtest', name: 'flow test', source: 'testSource', fine: 'testFine', values: t => t.flows.map(percent), saved: r => percent(r.flow),
    question: 'Which pad has the smoothest top? The marks in front of it are its number. Gaps mean too little plastic, ridges mean too much.',
    ask: 'Print the flow test now? It takes about 25 minutes and 12 g. The build plate must be empty.',
    done: 'Every print with this filament uses it now. A test with fine steps makes it exact.',
  },
  layer: {
    url: '/opens1/layertest', name: 'first layer test', source: 'layerSource', fine: 'layerFine', values: t => t.heights.map(height), saved: r => height(r.height),
    question: 'Which pad is closed and smooth? The marks in front of it are its number. Rough or see-through means too close to the plate, gaps between the lines mean too far away.',
    ask: 'Print the first layer test now? The printer cleans the nozzle and levels first. The build plate must be empty.',
    done: 'Every print starts at this height now. A test with fine steps makes it exact.',
  },
  ghost: {
    url: '/opens1/ghosttest', name: 'ghosting test', source: 'ghostSource', tower: true, values: t => t.accels.map(v => v + ' mm/s²'), saved: r => r.accel + ' mm/s²',
    question: 'Which is the highest section without waves behind the corners? The front wall is printed from left to right, so look right of its left corner, with light from the side.',
    ask: 'Print the ghosting test now? It takes about 15 minutes after leveling, and 11 g. The build plate must be empty.',
    done: 'Enter it in OrcaSlicer: Process, Speed, Acceleration, Outer wall.',
  },
};
const testNote = { flow: '', layer: '', ghost: '' };

function renderPadTest(kind, test, job) {
  const p = PAD_TESTS[kind], card = $(kind + 'TestCard');
  card.hidden = !test && !testNote[kind];
  if (card.hidden) return;
  $(kind + 'TestNote').textContent = testNote[kind];
  $(kind + 'TestText').hidden = !test;
  $(kind + 'TestPads').hidden = !test;
  $(kind + 'TestDrop').textContent = test ? 'Forget test' : 'Close';
  if (!test) return;
  // Only while the test itself prints: any other job, or the spool being rolled up after it,
  // used to count as the test, and the pads could not be chosen.
  const printing = !!job.active && job.file === test.file;
  $(kind + 'TestText').textContent = printing ? `The ${p.name} is being printed. Choose here when it is done.` : p.question;
  const key = test.at + '|' + printing;
  const box = $(kind + 'TestPads');
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  box.innerHTML = p.values(test).map((value, i) => `<button class="pad" style="${p.tower ? `grid-row:${7 - i}` : `grid-row:${i < 4 ? 2 : 1};grid-column:${i % 4 + 1}`}" ${printing ? 'disabled' : ''} onclick="choosePad('${kind}', ${i + 1})"><strong>${i + 1}</strong><span>${value}</span></button>`).join('');
}

async function choosePad(kind, pad) {
  const p = PAD_TESTS[kind];
  const r = await apiPost(p.url + '/result', { pad });
  if (r.error) { toast(r.error.message); return; }
  testNote[kind] = `Saved ${p.saved(r)}. ` + (r.repeat ? 'It was the last pad, so a better value may lie beyond it. Please test once more.' : p.done);
  if (p.fine) $(p.fine).checked = !r.repeat;
  loadFilaments();
  pollState();
}

async function dropPadTest(kind) {
  await fetch(PAD_TESTS[kind].url, { method: 'DELETE' });
  testNote[kind] = '';
  pollState();
}

async function startPadTest(kind) {
  const p = PAD_TESTS[kind], src = $(p.source).value;
  if (!src) { toast('Put a spool in first'); return; }
  if (!confirm(p.ask)) return;
  const body = { fine: !!p.fine && $(p.fine).checked, temp: kind === 'flow' ? Number($('testTemp').value) || 0 : 0 };
  if (src.startsWith('slot:')) body.slot = Number(src.slice(5)); else { body.slot = -1; body.type = src; }
  testNote[kind] = '';
  const r = await apiPost(p.url, body);
  if (r.error) { toast(r.error.message); return; }
  toast(`The ${p.name} has started`);
  switchTab('dashboard', 'Device');
  pollState();
}

function fillTestSources(data) {
  const hubs = ((data.status || {}).filament_hub || {});
  const slots = hubs.ext_spool ? [] : (hubs.filament_hubs || []).flatMap((h, hi) => (h.slots || []).map((s, i) => ({ ...s, n: (h.id ?? hi) * 4 + (s.index ?? i) }))).filter(s => s.status !== 'empty');
  const opts = hubs.filament_hubs && hubs.filament_hubs.length && !hubs.ext_spool
    ? slots.map(s => [`slot:${s.n}`, `Slot ${s.n + 1}, ${s.type || 'unknown'}`])
    : ['PLA', 'PETG', 'ABS', 'ASA', 'TPU'].map(k => [k, k]);
  const html = opts.map(([v, t]) => `<option value="${esc(v)}">${esc(t)}</option>`).join('');
  for (const sel of Object.values(PAD_TESTS).map(p => $(p.source))) {
    if (sel.dataset.html === html) continue;
    const old = sel.value;
    sel.dataset.html = html; sel.innerHTML = html;
    if (opts.some(o => o[0] === old)) sel.value = old;
  }
}

// Saved filaments ----------------------------------------------------------------

let savedFilaments = [];

async function loadFilaments() {
  const r = await apiGet('/opens1/filaments').catch(() => null);
  if (!r) return;
  savedFilaments = r.filaments || [];
  const s = r.shaper || {};
  $('shaperNote').textContent = s.at ? `Vibration: X ${s.x}, Y ${s.y}. Measured ${new Date(s.at * 1000).toLocaleDateString()}.` : 'Vibration has not been measured yet.';
  if (r.outer_accel) $('shaperNote').textContent += ` Outer wall acceleration for OrcaSlicer: ${r.outer_accel} mm/s².`;
  $('filamentList').innerHTML = savedFilaments.length ? savedFilaments.map((f, i) => `<div class="filament-row">
      <i class="swatch" style="background:${f.external ? 'transparent' : `rgb(${f.color.map(Number).join(',')})`}"></i>
      <div><strong>${esc(f.type)}</strong> <span class="muted">${f.external ? 'external spool, ' : ''}${f.nozzle} mm, ${f.temp}°C</span>
        <div class="muted">${f.k ? 'Pressure ' + f.k.toFixed(3) : 'Pressure not measured'}</div></div>
      <label class="muted">Amount <input type="number" min="80" max="120" step="0.5" value="${f.flow ? (f.flow * 100).toFixed(1) : ''}" placeholder="100" onchange="setFilamentFlow(${i}, this.value)" /> %</label>
      <button class="btn btn-sm btn-plain" ${f.k ? '' : 'disabled'} onclick="measureFilamentAgain(${i})">Measure again</button>
      <button class="btn btn-sm btn-danger-outline" onclick="forgetFilament(${i})">Forget</button></div>`).join('')
    : '<div class="muted">Nothing yet. A new filament is measured before its first print.</div>';
}

async function setFilamentFlow(i, value) {
  const r = await apiPost('/opens1/filaments', { key: savedFilaments[i].key, flow: value === '' ? 0 : Number(value) / 100 });
  toast(r.error ? r.error.message : 'Saved');
  loadFilaments();
}

async function measureFilamentAgain(i) {
  const r = await apiPost('/opens1/filaments', { key: savedFilaments[i].key, measure_again: true });
  toast(r.error ? r.error.message : 'It is measured before the next print');
  loadFilaments();
}

async function forgetFilament(i) {
  if (!confirm(`Forget the saved values of this ${savedFilaments[i].type}?`)) return;
  await fetch('/opens1/filaments?key=' + encodeURIComponent(savedFilaments[i].key), { method: 'DELETE' });
  loadFilaments();
}

// ---------------------------------------------------------------------------
// The printer's own screen, in the System tab
// ---------------------------------------------------------------------------

let screenTimer = null;

async function loadScreen() {
  const img = $('screenImg'), note = $('screenNote');
  if (!img) return;
  try {
    let s;
    try { s = await apiGet('/opens1/screen', 8000); } catch { note.textContent = 'The printer did not answer.'; return; }
    if (!s.present) { $('screenCard').hidden = true; return; }
    const h = s.health || {};
    note.textContent = `A picture takes ${Math.round(h.average_ms || 0)} ms (longest ${Math.round(h.worst_ms || 0)} ms). ` +
      (h.stalls ? `The screen was stuck ${h.stalls} time${h.stalls === 1 ? '' : 's'} since the start; reports are kept on the printer.` : 'The screen was never stuck since the start.');
    await showScreen(img);
  } finally {
    // Also after a question that got no answer: one lost answer used to stop the picture until
    // the tab was opened again. Only while somebody looks at it, since every picture costs the
    // printer a little work.
    clearTimeout(screenTimer);
    if (screenWatched()) screenTimer = setTimeout(loadScreen, 2000);
  }
}

function screenWatched() {
  return !document.hidden && $('tab-system').classList.contains('active') && !$('screenCard').hidden;
}

// The picture is fetched with the mark of the one that is shown. A screen that did not change
// then costs the printer no packing and the network nothing.
let screenTag = '', screenURL = '';
async function showScreen(img) {
  const stop = new AbortController();
  const timer = setTimeout(() => stop.abort(), 8000);
  let r, picture;
  try {
    r = await fetch('/opens1/screen.png', { headers: screenTag ? { 'If-None-Match': screenTag } : {}, cache: 'no-store', signal: stop.signal });
    if (r.status !== 200) return;
    picture = await r.blob();
  } catch { return; } finally { clearTimeout(timer); }
  const old = screenURL;
  screenTag = r.headers.get('ETag') || '';
  screenURL = URL.createObjectURL(picture);
  img.src = screenURL;
  if (old) URL.revokeObjectURL(old);
}

async function tapScreen(ev) {
  const img = $('screenImg'), r = img.getBoundingClientRect();
  if (!img.naturalWidth) return;
  const x = Math.floor((ev.clientX - r.left) * img.naturalWidth / r.width);
  const y = Math.floor((ev.clientY - r.top) * img.naturalHeight / r.height);
  const res = await apiPost('/opens1/screen/tap', { x, y });
  if (res.error) { toast(res.error.message); return; }
  setTimeout(loadScreen, 150);
}

// ---------------------------------------------------------------------------
// Start
// ---------------------------------------------------------------------------

// One question at a time: a printer that is slow to answer got a new one every 1.5 seconds on
// top, which made it slower still.
let polling = false;
async function pollTick() {
  if (polling || document.hidden) return;
  polling = true;
  try { await pollState(); } finally { polling = false; }
}

loadTimelapses();
pollTick();
setInterval(pollTick, 1500);
document.addEventListener('visibilitychange', () => { pollTick(); if (screenWatched()) loadScreen(); });
