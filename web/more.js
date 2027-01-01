'use strict';
// What came with 1.5: the waiting list and prints for later, light and air, the touchscreen's rest and
// PIN, the helper for a clogged nozzle, and the page on a phone, at home and from outside.

let outsideNow = false; // this page is open from outside the home network

// ---------------------------------------------------------------------------
// Waiting list
// ---------------------------------------------------------------------------

const inWords = sec => (sec < 60 ? 'in a moment' : 'in ' + shortTime(sec));
function clockAt(sec) {
  const at = new Date(Math.round((Date.now() + sec * 1000) / 60000) * 60000), two = n => String(n).padStart(2, '0');
  const day = at.toDateString() === new Date().toDateString() ? '' : at.toLocaleDateString('en', { weekday: 'long' }) + ' ';
  return `${day}${two(at.getHours())}:${two(at.getMinutes())}`;
}

function laterWords(p) {
  let t = p.waits ? 'Starts as soon as the printer is free' : p.left === undefined ? 'Waits for the printer\'s clock' : p.left <= 0 ? 'Starts now' : `Starts at ${clockAt(p.left)}, ${inWords(p.left)}`;
  if (p.drying) t += `. Drying now: ${p.dry}`;
  else if (p.dry_hours) t += `. Dries ${p.dry_hours} h before`;
  return t;
}

// On the device page: what comes next.
function renderQueueBox(data) {
  const q = data.queue, box = $('queueBox');
  if (!q) return;
  $('privacyPill').textContent = outsideNow ? 'From outside' : data.door ? 'Open from outside' : 'Local only';
  $('privacyPill').className = 'pill wide ' + (data.door ? 'pill-neutral' : 'pill-green');
  const busy = !!(data.job && data.job.active);
  let html = data.guide ? '<div class="line"><span>The helper for a clogged nozzle is open</span><button class="btn btn-sm btn-primary" onclick="openUnclog()">Show it</button></div>' : '';
  if (q.later) html += `<div class="line"><span><strong>${esc(q.later.name)}</strong><br><small class="muted">${esc(laterWords(q.later))}</small></span><button class="btn btn-sm btn-plain" onclick="dropLater(${Number(q.later.id)})">Do not start</button></div>`;
  if (q.next) html += `<div class="line"><span>Next in the list: <strong>${esc(q.next.name)}</strong>${q.count > 1 ? `<br><small class="muted">and ${q.count - 1} more</small>` : ''}</span><button class="btn btn-sm btn-primary" onclick="startNext(${Number(q.next.id)})"${busy ? ' disabled' : ''}>Print it</button></div>`;
  box.hidden = !html;
  if (box.dataset.html !== html) { box.dataset.html = html; box.innerHTML = html; }
}

async function queueDo(body, done) {
  const r = await apiPost('/opens1/queue', body);
  if (r.error) { toast(r.error.message); return false; }
  if (done) toast(done);
  renderQueue(r);
  pollState();
  return true;
}

async function startNext(id) {
  if (!confirm('Is the plate empty and seated?\n\nThe printer heats up and moves right away.')) return;
  if (await queueDo({ action: 'start', id, plate_empty: true }, 'Started')) switchTab('dashboard', 'Device');
}
const dropLater = id => queueDo({ action: 'cancel', id }, 'It will not start by itself');
const dropQueued = id => queueDo({ action: 'remove', id });
const moveQueued = (id, to) => queueDo({ action: 'move', id, to });

async function loadQueue() {
  const q = await apiGet('/opens1/queue').catch(() => null);
  if (q && q.items) renderQueue(q);
}

function renderQueue(q) {
  const box = $('queueList');
  let html = '';
  if (q.later) html += `<div class="queue-item planned"><span class="queue-pic">${CLOCK}</span><div><strong>${esc(q.later.name)}</strong><div class="muted">${esc(laterWords(q.later))}</div></div><button class="btn btn-sm btn-plain" onclick="dropLater(${Number(q.later.id)})">Do not start</button></div>`;
  html += q.items.map((f, i) => {
    const pic = f.preview ? `<img src="${previewURL(f.preview, 'png')}" alt="" loading="lazy" />` : CUBE;
    const meta = [f.missing ? 'The file is gone' : '', f.time ? shortTime(f.time) : '', (f.pause_at || []).length ? 'pauses before layer ' + f.pause_at.join(', ') : ''].filter(Boolean).join(' · ');
    return `<div class="queue-item"><span class="queue-pic">${pic}</span><div><strong>${esc(f.name)}</strong><div class="muted">${esc(meta)}</div></div>
      <span class="btn-row"><button class="btn btn-sm btn-primary" onclick="startNext(${Number(f.id)})"${q.busy || f.missing ? ' disabled' : ''}>Print</button>
      <button class="btn btn-sm btn-plain" onclick="moveQueued(${Number(f.id)}, ${i - 1})"${i ? '' : ' disabled'} aria-label="Move up">&uarr;</button>
      <button class="btn btn-sm btn-plain" onclick="moveQueued(${Number(f.id)}, ${i + 1})"${i < q.items.length - 1 ? '' : ' disabled'} aria-label="Move down">&darr;</button>
      <button class="btn btn-sm btn-danger-outline" onclick="dropQueued(${Number(f.id)})">Remove</button></span></div>`;
  }).join('');
  box.innerHTML = html || '<p class="hint">Nothing is waiting. Open a file, press Print and choose Later.</p>';
  $('queueCount').textContent = q.items.length || '';
}
const CLOCK = '<svg viewBox="0 0 24 24" class="ico"><circle cx="12" cy="12" r="8.5"/><path d="M12 7v5l3.500 2"/></svg>';

// The dialog for a print that does not start now.
let laterChoice = null;
async function openLater() {
  const c = await dialogChoice();
  if (!c) return;
  laterChoice = c;
  $('laterName').textContent = shortName(c.file);
  $('laterDryRow').hidden = !(dialogCheck && dialogCheck.ace_active);
  $('laterDry').value = '0';
  $('laterEmpty').checked = false;
  $('laterNote').textContent = '';
  laterLook();
  $('laterDialog').showModal();
}

function laterSeconds() {
  const [h, m] = ($('laterTime').value || '06:00').split(':').map(Number), at = new Date();
  at.setHours(h, m, 0, 0);
  if (at - Date.now() < 60000) at.setDate(at.getDate() + 1);
  return Math.max((at - Date.now()) / 1000, Number($('laterDry').value) * 3600);
}

function laterLook() {
  const sec = laterSeconds(), dry = Number($('laterDry').value);
  $('laterWhen').textContent = `${clockAt(sec)}, ${inWords(sec)}` + (dry && dry * 3600 >= sec - 1 ? '. Drying takes until then' : '');
}

async function addToQueue() {
  if (!await queueDo({ action: 'add', ...laterChoice }, 'On the waiting list')) return;
  $('laterDialog').close();
  $('printDialog').close();
}

async function planLater() {
  if (!$('laterEmpty').checked) { $('laterNote').textContent = 'Look at the plate first, then tick the box.'; return; }
  const sec = laterSeconds();
  const r = await apiPost('/opens1/queue', { action: 'later', ...laterChoice, in: sec, dry_hours: Number($('laterDry').value), plate_empty: true });
  if (r.error) { $('laterNote').textContent = r.error.message; return; }
  $('laterDialog').close();
  $('printDialog').close();
  toast(`It starts at ${clockAt(sec)}`);
  renderQueue(r);
  pollState();
}

// ---------------------------------------------------------------------------
// Light, air, touchscreen
// ---------------------------------------------------------------------------

let extrasTouched = 0; // the answers of the printer must not undo what is being chosen
function renderExtras(s) {
  if (!s || Date.now() - extrasTouched < 4000) return;
  $('exLightOn').checked = !!s.light_on_print;
  for (const [id, v] of [['exLightOff', s.light_off_minutes], ['exFilter', s.air_filter], ['scMinutes', s.screen_minutes], ['scRest', s.screen_rest]]) {
    const el = $(id), text = String(v ?? '');
    if (![...el.options].some(o => o.value === text)) el.add(new Option(`${text} minutes`, text));
    el.value = text;
  }
  $('scBright').value = s.screen_bright;
  $('scBrightVal').textContent = s.screen_bright + '%';
}

async function saveExtras() {
  extrasTouched = Date.now();
  const r = await apiPost('/opens1/settings', {
    light_on_print: $('exLightOn').checked, light_off_minutes: Number($('exLightOff').value), air_filter: $('exFilter').value,
    screen_minutes: Number($('scMinutes').value), screen_rest: $('scRest').value, screen_bright: Number($('scBright').value),
  });
  toast(r.error ? r.error.message : 'Saved');
}

async function loadPIN() {
  if (outsideNow) return;
  const r = await apiGet('/opens1/screen/lock').catch(() => null);
  if (r && !r.error) showPIN(r);
}
function showPIN(r) {
  $('pinTag').textContent = r.pin ? 'PIN on' : 'No PIN';
  $('pinSet').textContent = r.pin ? 'Change the PIN' : 'Set a PIN';
  $('pinOff').hidden = $('pinLock').hidden = !r.pin;
}
async function pinDo(body, done) {
  const r = await apiPost('/opens1/screen/lock', body);
  toast(r.error ? r.error.message : done);
  if (!r.error) { $('pinNew').value = ''; showPIN(r); }
}
function setPIN() {
  const v = $('pinNew').value.trim();
  if (!/^[0-9]{4,8}$/.test(v)) { toast('A PIN has 4 to 8 digits'); return; }
  pinDo({ pin: v }, 'The screen locks from now on when it rests');
}
const dropPIN = () => pinDo({ pin: '' }, 'The PIN is gone');
const lockScreen = () => pinDo({ lock: true }, 'The screen is locked');

// ---------------------------------------------------------------------------
// Unclog the nozzle
// ---------------------------------------------------------------------------

let unclogTimer = 0, unclogShown = '';
function openUnclog() {
  $('unclogDialog').showModal();
  unclogShown = '';
  followUnclog();
}

async function followUnclog(answer) {
  clearTimeout(unclogTimer);
  if (!$('unclogDialog').open) return;
  const u = answer && !answer.error ? answer : await apiGet('/opens1/unclog').catch(() => null);
  if (u && !u.error) {
    const key = JSON.stringify([u.active, u.step, u.stage]);
    if (key !== unclogShown) { unclogShown = key; showUnclog(u); }
  }
  unclogTimer = setTimeout(followUnclog, 1000);
}

function showUnclog(u) {
  const s = u.step;
  $('unclogStart').hidden = u.active;
  $('unclogStop').hidden = !u.active;
  $('unclogTitle').textContent = !u.active ? 'Unclog the nozzle' : s ? s.title : 'Hands off, the printer is working';
  $('unclogHot').hidden = !(s && s.hot);
  $('unclogText').innerHTML = !u.active
    ? '<p>The printer leads you through it, from the easy to the hard: pushing hot, a needle from below, and a cold pull, which draws the dirt out with a piece of PLA. It takes 10 to 30 minutes, and you stay with the printer.</p><p class="muted">Useful to have: the cleaning needle, 30 cm of PLA, pliers or a glove.</p>'
    : s ? s.text.map(t => `<p>${esc(t)}</p>`).join('') : `<p>${esc(u.stage || '')}</p>`;
  $('unclogButtons').innerHTML = s ? s.buttons.map((b, i) => `<button class="btn ${i ? 'btn-plain' : 'btn-primary'}" onclick="answerUnclog(${Number(s.id)}, ${i})">${esc(b)}</button>`).join('') : '';
}

async function unclogDo(body) {
  const r = await apiPost('/opens1/unclog', body);
  if (r.error) toast(r.error.message);
  followUnclog(r);
}
const startUnclog = () => unclogDo({ action: 'start', material: $('unclogKind').value });
const answerUnclog = (id, button) => unclogDo({ action: 'answer', id, button });
const stopUnclog = () => { if (confirm('Stop here? The heater goes off. The nozzle stays hot for some minutes.')) unclogDo({ action: 'stop' }); };

// ---------------------------------------------------------------------------
// On the phone, at home and from outside
// ---------------------------------------------------------------------------

let doorTimer = 0;
async function loadOutside() {
  clearTimeout(doorTimer);
  const d = await apiGet('/opens1/outside').catch(() => null);
  if (!d || d.error) return;
  if (d.outside) { seenFromOutside(); return; }
  showDoor(d);
  if (d.on && !d.address && $('tab-system').classList.contains('active')) doorTimer = setTimeout(loadOutside, 2000);
}

function qrInto(img, text) {
  const src = '/opens1/qr.svg?text=' + encodeURIComponent(text);
  if (img.getAttribute('src') !== src) img.src = src;
}

function showDoor(d) {
  const home = 'http://' + (printerIP || location.hostname);
  qrInto($('qrHome'), home);
  $('qrHomeText').textContent = home;
  $('doorTag').textContent = d.on ? (d.address ? 'Open' : 'Connecting') : 'Off';
  $('doorQR').hidden = !d.address;
  if (d.address) { qrInto($('qrOut'), d.address); $('doorAddress').textContent = d.address; $('doorAddress').href = d.address; }
  $('doorNote').textContent = d.problem || (!d.password ? 'Set a password for this page first, in the card above.' : d.on && !d.address ? 'Building the line' : '');
  $('doorOn').hidden = d.on;
  $('doorOff').hidden = !d.on;
  $('doorForget').hidden = !/another key/.test(d.problem || '');
  if (document.activeElement && ['doorServer', 'doorUser', 'doorOwn'].includes(document.activeElement.id)) return;
  $('doorServer').value = d.server || '';
  $('doorUser').value = d.user || '';
  $('doorOwn').value = d.own_address || '';
  $('doorPort').textContent = d.port;
  $('doorKey').textContent = d.key || '';
  $('doorKeyRow').hidden = !d.key;
}

async function saveDoor(body) {
  const r = await apiPost('/opens1/outside', body);
  if (r.error) { toast(r.error.message); return; }
  showDoor(r);
  loadOutside();
}
function openDoor() {
  const own = $('doorServer').value.trim();
  if (!confirm(`Whoever has the address and the password can then use the printer from anywhere.\n\nEverything passes through ${own || 'localhost.run'}, which could read it, the camera too. Open it?`)) return;
  saveDoor({ on: true, server: own, user: $('doorUser').value, address: $('doorOwn').value });
}
const closeDoor = () => saveDoor({ on: false });
const forgetDoor = () => saveDoor({ forget_host: true });
const saveDoorServer = () => saveDoor({ server: $('doorServer').value, user: $('doorUser').value, address: $('doorOwn').value });

function seenFromOutside() {
  outsideNow = true;
  document.body.classList.add('outside');
  $('privacyPill').textContent = 'From outside';
}

// The page as an app: only where the browser allows it, which is over https.
if ('serviceWorker' in navigator && window.isSecureContext) navigator.serviceWorker.register('sw.js').catch(() => {});

loadOutside();
