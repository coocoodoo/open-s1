let jogStep = 10;
let ledOn = false;
let camStreaming = false;
let uploadAndPrint = false;
let cmdHistory = [];
let histIdx = -1;
let printerIP = window.location.hostname;
let currentTheme = localStorage.getItem('opens1_theme') || 'dark';
let selectedMeshGrid = 5;
let lastTemps = null;
let lastMeshObj = null;

function applyTheme(mode) {
  currentTheme = mode === 'light' ? 'light' : 'dark';
  document.documentElement.setAttribute('data-theme', currentTheme);
  localStorage.setItem('opens1_theme', currentTheme);
  const lbl = document.getElementById('themeLbl');
  const ico = document.getElementById('themeIco');
  if (lbl) lbl.textContent = currentTheme === 'dark' ? 'Light' : 'Dark';
  if (ico) {
    ico.innerHTML = currentTheme === 'dark'
      ? '<circle cx="12" cy="12" r="4"/><path d="M12 2.5v2.2M12 19.3v2.2M4.9 4.9l1.6 1.6M17.5 17.5l1.6 1.6M2.5 12h2.2M19.3 12h2.2M4.9 19.1l1.6-1.6M17.5 6.5l1.6-1.6"/>'
      : '<path d="M20 14.2A8 8 0 0 1 9.8 4a8.2 8.2 0 1 0 10.2 10.2z"/>';
  }
  if (lastTemps) drawTempChart(lastTemps);
  if (lastMeshObj) drawBedMesh(lastMeshObj);
  if (lastObjectsData) drawPlateObjects(lastObjectsData);
  if (typeof redrawViews === 'function') redrawViews();
}

async function toggleTheme() {
  const next = currentTheme === 'dark' ? 'light' : 'dark';
  applyTheme(next);
  try { await apiPost('/opens1/theme', { theme: next }); } catch {}
  toast(next === 'light' ? 'Light Mode enabled (synced to printer)' : 'Dark Mode enabled (synced to printer)');
}

let toastTimer = 0;
function toast(msg) {
  const el = document.getElementById('toast');
  el.textContent = msg;
  el.classList.add('show');
  clearTimeout(toastTimer); // the one of the message before would take this one away early
  toastTimer = setTimeout(() => el.classList.remove('show'), Math.max(2600, msg.length * 70));
}

function switchTab(name, title) {
  document.querySelectorAll('.tab').forEach(b => b.classList.toggle('active', b.dataset.tab === name));
  document.querySelectorAll('.tab-panel').forEach(p => p.classList.toggle('active', p.id === 'tab-' + name));
  const cr = document.getElementById('crumbPage');
  if (cr && title) cr.textContent = title;
  if (name === 'dashboard') { loadAceConfig(); loadTimelapses(); }
  if (name === 'calibration') { loadCalibration(); loadFilaments(); }
  if (name === 'health') loadHMS();
  if (name === 'files') { loadFiles(); loadQueue(); }
  if (name === 'console') loadConsole();
  if (name === 'system') { loadStorage(); loadPrivacy(); loadUpdate(); loadOTA(); loadConfig(true); loadScreen(); loadEngine(); loadNotify(); loadOutside(); loadPIN(); }
  window.scrollTo(0, 0);
}

// A printer that was switched off does not refuse a question, it never answers, and the browser
// waits for minutes. The page then stood still with "Connected" and the last temperatures.
async function apiGet(url, ms = 20000) {
  const stop = new AbortController();
  const timer = setTimeout(() => stop.abort(), ms);
  try {
    const r = await fetch(url, { signal: stop.signal });
    return await r.json();
  } finally {
    clearTimeout(timer);
  }
}

// A printer that does not answer, or answers with something that is no JSON, gives an error like
// any other. Before, the button that was pressed stayed switched off and nothing was said.
async function apiPost(url, body) {
  try {
    const r = await fetch(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: body ? JSON.stringify(body) : '{}'
    });
    return await r.json();
  } catch (e) {
    return { error: { message: 'The printer did not answer. Check that it is on and try again.' } };
  }
}

// For anything that would stop a running print: the printer refuses, the user may insist.
async function apiPostGuarded(url, body) {
  const r = await apiPost(url, body);
  if (!r.print_active) return r;
  if (!confirm(r.error.message + '\n\nDo it anyway? The print will be lost.')) return { cancelled: true };
  return apiPost(url + '?force=1', body);
}

async function sendGcode(script) {
  const firstLine = script.split('\n')[0];
  toast('Running: ' + firstLine);
  setTimeout(loadConsole, 150);
  try {
    const res = await apiPost('/printer/gcode/script', { script });
    if (res.error) { toast('Error: ' + res.error.message); loadConsole(); return false; }
    toast('Done: ' + firstLine);
    loadConsole();
    return true;
  } catch (e) {
    toast('G-code failed: ' + e.message);
    loadConsole();
  }
}

async function emergencyStop() {
  if (!confirm('Trigger EMERGENCY STOP (M112)? Heaters and steppers will immediately halt.')) return;
  const r = await apiPost('/printer/emergency_stop');
  toast(r.error ? 'EMERGENCY STOP FAILED: ' + r.error.message + ' Switch the printer off.' : 'EMERGENCY STOP SENT');
}

function confirmCancel() {
  const job = (lastState && lastState.job) || {};
  if (job.task) {
    if (confirm(`Stop: ${job.file}? The step that is running may still finish first.`)) apiPost('/printer/print/cancel').then(r => toast(r.error ? r.error.message : 'Stopping'));
    return;
  }
  if (confirm('Stop the print? It cannot be continued afterwards.')) {
    apiPost('/printer/print/cancel').then(r => toast(r.error ? r.error.message : 'Print stopped'));
  }
}

function setNozzle(v) {
  const val = v !== undefined ? v : Number(document.getElementById('extInput').value || 0);
  sendGcode('M104 S' + Math.max(0, Math.min(320, val)));
}

function setBed(v) {
  const val = v !== undefined ? v : Number(document.getElementById('bedInput').value || 0);
  sendGcode('M140 S' + Math.max(0, Math.min(120, val)));
}

function setSpeed(pct) { sendGcode('M220 S' + pct); }
function setFlow(pct) { sendGcode('M221 S' + pct); }
async function zAdjust(delta) {
  const r = await apiPost('/opens1/zoffset', { adjust: delta });
  toast(r.error ? r.error.message : `Nozzle ${delta < 0 ? 'lower' : 'higher'} by ${Math.abs(delta).toFixed(2)} mm`);
  if (!r.error) renderTrim(r);
}

function setFan(idx, pct) {
  const spd = (Number(pct) / 100).toFixed(2);
  if (idx === 0) sendGcode('M106 S' + Math.round((Number(pct) / 100) * 255));
  else if (idx === 2) sendGcode(`SET_FAN_SPEED FAN=box_fan SPEED=${spd}`);
  else if (idx === 3) sendGcode(`SET_FAN_SPEED FAN=air_filter_fan SPEED=${spd}`);
}

function setStep(val, btn) {
  jogStep = val;
  document.querySelectorAll('.step-chip').forEach(c => c.classList.remove('active'));
  btn.classList.add('active');
}

// When the printer refuses the move (not homed, past the end), it switches back by itself: see
// RunUserGcode on the printer.
function jog(axis, dir) {
  const dist = (jogStep * dir).toFixed(2);
  const feed = axis === 'Z' ? 600 : 6000;
  sendGcode(`G91\nG1 ${axis}${dist} F${feed}\nG90`);
}

function extrude(mm) {
  // Restore the extrusion mode: leaving M82 active would ruin a paused relative-E print.
  sendGcode(`SAVE_GCODE_STATE NAME=opens1_ui\nM83\nG1 E${mm} F300\nRESTORE_GCODE_STATE NAME=opens1_ui`);
}

async function saveFinishTune() {
  const on = !!document.getElementById('finishTune').checked;
  const name = document.getElementById('finishTuneName').value;
  const r = await apiPost('/opens1/settings', { finish_tune: on, finish_tune_name: name });
  toast(r.error ? r.error.message : on ? 'Saved. The motors play a tune after a finished print' : 'Saved. No tune after a print');
}

async function playFinishTune() {
  const r = await apiPost('/opens1/tune/play', { name: document.getElementById('finishTuneName').value });
  toast(r.error ? r.error.message : 'Playing. The print head moves');
}

async function saveIdleHeat() {
  const minutes = Number(document.getElementById('idleHeat').value);
  const r = await apiPost('/opens1/settings', { idle_heat_minutes: minutes });
  toast(r.error ? r.error.message : minutes ? 'Saved. Forgotten heaters go off after ' + minutes + ' minutes' : 'Saved. Heaters are never switched off by themselves');
}

async function toggleLED() {
  const want = !ledOn;
  const r = await apiPost('/opens1/led', { on: want });
  if (r.error) { toast(r.error.message); return; }
  ledOn = want;
  const lbl = document.getElementById('ledLbl');
  if (lbl) lbl.textContent = ledOn ? 'LED On' : 'LED Off';
}

function toggleCam() {
  const img = document.getElementById('camImg');
  const ph = document.getElementById('camPlaceholder');
  camStreaming = !camStreaming;
  if (camStreaming) {
    img.src = '/webcam/?action=stream&_t=' + Date.now();
    img.style.display = 'block';
    ph.style.display = 'none';
  } else {
    img.src = '';
    img.style.display = 'none';
    ph.style.display = 'flex';
  }
}

async function aceSlotSwitch(index) {
  const n = aceBase() + index + 1;
  if (!confirm(`Load slot ${n}? The printer heats the nozzle, takes out the old filament and loads this one.`)) return;
  const r = await apiPost('/opens1/ace/slot', { action: 'switch', id: aceHub.id || 0, index });
  toast(r.error ? r.error.message : `Loading slot ${n}. A message tells when it is done`);
  pollState();
}

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

// Print preparation: progress, what was changed in the file, and why a print did not start.
function renderPrep(p) {
  const el = document.getElementById('prepBanner');
  if (!el || !p) return;
  const parts = [];
  if (p.active) parts.push(`<strong>${esc(p.stage)}</strong> ${esc(p.file)}`);
  if (p.active && p.plan && p.plan.length) parts.push('Calibration: ' + p.plan.map(s => esc(s.title)).join(', ') + (p.skipped ? '. The rest is skipped.' : '.'));
  else if (p.error) parts.push(`<strong class="warn">Did not start ${esc(p.last_file)}</strong> ${esc(p.error)}`);
  if (p.notes && p.notes.length) parts.push('Prepared: ' + p.notes.map(esc).join('; ') + '.');
  if (p.ignored && p.ignored.length) parts.push('The printer skips these commands in the file: ' + p.ignored.map(esc).join(', ') + '.');
  el.innerHTML = parts.join('<br>');
  el.style.display = parts.length ? 'block' : 'none';
}

async function savePrintOptions() {
  const on = id => !!document.getElementById(id)?.checked;
  const r = await apiPost('/opens1/settings', {
    print_auto_level: on('optAutoLevel'), print_flow_cal: on('optFlowCal'), print_vibration_cal: on('optVibCal')
  });
  toast(r.error ? r.error.message : 'Pre-print steps saved');
}

async function setNozzleSize(d) {
  if (!confirm(`Set the fitted nozzle to ${d} mm? The motion engine restarts, and files sliced for another size will be refused.`)) return;
  const r = await apiPost('/opens1/nozzle', { diameter: d });
  toast(r.error ? r.error.message : 'Restarting the motion system. A message tells when it is done');
  setTimeout(loadCalibration, 4000);
}

async function aceDry(action, temp, duration) {
  const r = await apiPost('/opens1/ace/dry', { action, id: aceHub.id || 0, temp, duration, fan_speed: 7000 });
  toast(r.error ? 'ACE Pro: ' + r.error.message : (action === 'stop' ? 'ACE Pro dryer stopped' : `ACE Pro dryer ON (${temp}°C)`));
}

function fmtTime(sec) {
  sec = Math.max(0, Math.floor(sec || 0));
  const h = String(Math.floor(sec / 3600)).padStart(2, '0');
  const m = String(Math.floor((sec % 3600) / 60)).padStart(2, '0');
  const s = String(sec % 60).padStart(2, '0');
  return `${h}:${m}:${s}`;
}

function fmtSize(bytes) {
  if (bytes > 1024 * 1024) return (bytes / (1024 * 1024)).toFixed(2) + ' MB';
  if (bytes > 1024) return (bytes / 1024).toFixed(1) + ' KB';
  return bytes + ' B';
}

function drawTempChart(temps) {
  lastTemps = temps;
  const c = document.getElementById('tempChart');
  if (!c || !temps) return;
  const ctx = c.getContext('2d');
  const W = c.width, H = c.height;
  ctx.clearRect(0, 0, W, H);
  const ext = (temps.extruder && temps.extruder.temperatures) || [];
  const bed = (temps.heater_bed && temps.heater_bed.temperatures) || [];
  const maxT = Math.max(100, ...ext, ...bed, 260);
  const isLight = currentTheme === 'light';

  ctx.strokeStyle = isLight ? '#e4e7e1' : '#343434';
  ctx.fillStyle = isLight ? '#666c61' : '#8c8c8c';
  ctx.font = '10px monospace';
  ctx.lineWidth = 1;
  for (let i = 1; i <= 4; i++) {
    const y = (H / 5) * i;
    ctx.beginPath(); ctx.moveTo(32, y); ctx.lineTo(W - 6, y); ctx.stroke();
    const tLbl = Math.round(maxT * (1 - i / 5)) + '°';
    ctx.fillText(tLbl, 4, y + 3);
  }

  const plot = (arr, color) => {
    if (arr.length < 2) return;
    ctx.strokeStyle = color;
    ctx.lineWidth = 2.2;
    ctx.beginPath();
    arr.forEach((v, i) => {
      const x = 34 + (i / Math.max(1, arr.length - 1)) * (W - 42);
      const y = H - 8 - (v / maxT) * (H - 18);
      if (i === 0) ctx.moveTo(x, y); else ctx.lineTo(x, y);
    });
    ctx.stroke();
  };
  plot(bed, isLight ? '#1f6fc4' : '#6cb6ff');
  plot(ext, isLight ? '#c9372c' : '#ff6f61');
}

function heatColor(norm) {
  // Smooth thermal palette: Blue (low) -> Cyan -> Emerald (flat) -> Amber -> Red (high)
  const stops = [
    [0.00, 37, 99, 235],
    [0.28, 6, 182, 212],
    [0.50, 16, 185, 129],
    [0.75, 245, 158, 11],
    [1.00, 239, 68, 68]
  ];
  const t = Math.max(0, Math.min(1, norm));
  for (let i = 0; i < stops.length - 1; i++) {
    const a = stops[i], b = stops[i + 1];
    if (t >= a[0] && t <= b[0]) {
      const f = (t - a[0]) / (b[0] - a[0]);
      return `rgb(${Math.round(a[1] + (b[1] - a[1]) * f)},${Math.round(a[2] + (b[2] - a[2]) * f)},${Math.round(a[3] + (b[3] - a[3]) * f)})`;
    }
  }
  return 'rgb(16,185,129)';
}

function drawBedMesh(meshObj) {
  lastMeshObj = meshObj;
  const c = document.getElementById('meshCanvas');
  const stats = document.getElementById('meshStats');
  if (!c) return;
  const ctx = c.getContext('2d');
  ctx.clearRect(0, 0, c.width, c.height);
  let mat = meshObj && ((meshObj.probed_matrix && meshObj.probed_matrix.length ? meshObj.probed_matrix : null)
    || (meshObj.mesh_matrix && meshObj.mesh_matrix.length ? meshObj.mesh_matrix : null)
    || (meshObj.profiles && meshObj.profiles.default && meshObj.profiles.default.points));
  if (!mat || !mat.length) {
    if (stats) stats.textContent = 'No bed mesh data yet — click Run Bed Level above';
    ctx.fillStyle = currentTheme === 'light' ? '#64748b' : '#94a3b8';
    ctx.font = '13px sans-serif';
    ctx.textAlign = 'center';
    ctx.fillText('No active bed mesh matrix — select 5×5 to 9×9 and click Run Bed Level', c.width / 2, c.height / 2);
    return;
  }
  const rows = mat.length, cols = mat[0].length;
  let mn = Infinity, mx = -Infinity;
  mat.forEach(r => r.forEach(v => { if (v < mn) mn = v; if (v > mx) mx = v; }));
  const rng = mx - mn;
  if (stats) stats.textContent = `Active Mesh: ${cols}×${rows} (${cols * rows} pts) · Min ${mn.toFixed(3)} mm · Max ${mx.toFixed(3)} mm · Variance ${rng.toFixed(3)} mm`;
  const mnL = document.getElementById('meshMinLbl');
  const mxL = document.getElementById('meshMaxLbl');
  if (mnL) mnL.textContent = `Low (${mn.toFixed(3)} mm)`;
  if (mxL) mxL.textContent = `High (${mx.toFixed(3)} mm)`;

  const pad = 12;
  const cw = (c.width - pad * 2) / cols;
  const ch = (c.height - pad * 2) / rows;
  const fontSize = Math.max(9, Math.min(13, Math.floor(Math.min(cw / 5.4, ch * 0.44))));
  ctx.textAlign = 'center';
  ctx.textBaseline = 'middle';
  ctx.font = `600 ${fontSize}px ui-monospace, Consolas, monospace`;

  for (let r = 0; r < rows; r++) {
    for (let col = 0; col < cols; col++) {
      const v = mat[rows - 1 - r][col];
      const norm = mx === mn ? 0.5 : (v - mn) / (mx - mn);
      const x = pad + col * cw + 2;
      const y = pad + r * ch + 2;
      const w = Math.max(4, cw - 4);
      const h = Math.max(4, ch - 4);
      ctx.fillStyle = heatColor(norm);
      ctx.beginPath();
      if (ctx.roundRect) ctx.roundRect(x, y, w, h, 4);
      else ctx.rect(x, y, w, h);
      ctx.fill();
      ctx.fillStyle = 'rgba(0,0,0,0.65)';
      ctx.fillText(v.toFixed(3), x + w / 2 + 0.8, y + h / 2 + 0.8);
      ctx.fillStyle = '#ffffff';
      ctx.fillText(v.toFixed(3), x + w / 2, y + h / 2);
    }
  }
}

async function pollState() {
  try {
    const data = await apiGet('/opens1/state', 8000);
    document.getElementById('fwVer').textContent = 'v' + (data.version || '');
    if (data.theme && data.theme !== currentTheme) applyTheme(data.theme);
    const ip = data.ip || window.location.hostname;
    printerIP = ip;
    document.getElementById('ipBadge').textContent = ip;
    document.getElementById('orcaHost').textContent = ip + ':7125';
    document.getElementById('orcaUiUrl').textContent = 'http://' + ip;
    const ro = document.getElementById('railOrca');
    if (ro) ro.textContent = ip + ':7125';

    const cp = document.getElementById('connPill');
    cp.textContent = data.connected ? 'Connected' : 'Motion system offline';
    cp.className = 'pill ' + (data.connected ? 'pill-green' : 'pill-red');
    const cc = document.getElementById('connCheck');
    if (cc) cc.style.display = data.connected ? 'inline-flex' : 'none';

    ledOn = !!data.led;
    const ll = document.getElementById('ledLbl');
    if (ll) ll.textContent = ledOn ? 'LED On' : 'LED Off';

    const st = data.status || {};
    const ext = st.extruder || {};
    const bed = st.heater_bed || {};
    const ps = st.print_stats || {};
    const vsd = st.virtual_sdcard || {};
    const th = st.toolhead || {};

    const extVal = (ext.temperature || 0).toFixed(1);
    const extT = Math.round(ext.target || 0);
    const bedVal = (bed.temperature || 0).toFixed(1);
    const bedT = Math.round(bed.target || 0);
    document.getElementById('extTemp').textContent = extVal;
    document.getElementById('extTarget').textContent = extT;
    document.getElementById('bedTemp').textContent = bedVal;
    document.getElementById('bedTarget').textContent = bedT;
    if (document.getElementById('railExt')) {
      document.getElementById('railExt').textContent = extVal;
      document.getElementById('railExtTgt').textContent = extT;
      document.getElementById('railBed').textContent = bedVal;
      document.getElementById('railBedTgt').textContent = bedT;
      const eb = document.getElementById('railExtBar');
      const bb = document.getElementById('railBedBar');
      if (eb) eb.style.width = Math.min(100, ((ext.temperature || 0) / 300) * 100) + '%';
      if (bb) bb.style.width = Math.min(100, ((bed.temperature || 0) / 120) * 100) + '%';
    }

    renderPrep(data.prep);
    renderNotice(data.notice);
    renderJob(data);
    const job = data.job || {};
    const stTxt = job.stage || 'Ready';
    const pct = Math.floor((job.progress || 0) * 100);
    const gcm = st.gcode_move || {};
    const zv = document.getElementById('zOffsetVal');
    if (zv && gcm.homing_origin && gcm.homing_origin.length >= 3) {
      zv.textContent = Number(gcm.homing_origin[2] || 0).toFixed(3) + ' mm';
    }
    const syncPct = (v, valId, slId) => {
      const se = document.getElementById(slId);
      if (!v || document.activeElement === se) return;
      document.getElementById(valId).textContent = Math.round(v * 100) + '%';
      se.value = Math.round(v * 100);
    };
    syncPct(gcm.speed_factor, 'speedVal', 'speedSlider');
    syncPct(gcm.extrude_factor, 'flowVal', 'flowSlider');
    if (data.z_trim) renderTrim(data.z_trim);
    // Sync live fan sliders from gklib
    const syncFan = (obj, valId, slId) => {
      if (!obj) return;
      const p = Math.round((obj.speed || 0) * 100);
      const ve = document.getElementById(valId);
      const se = document.getElementById(slId);
      if (ve) ve.textContent = p + '%';
      if (se && document.activeElement !== se) se.value = p;
    };
    syncFan(st.fan, 'fan0Val', 'fan0Slider');
    syncFan(st['fan_generic box_fan'], 'fan2Val', 'fan2Slider');
    syncFan(st['fan_generic air_filter_fan'], 'fan3Val', 'fan3Slider');
    if (document.getElementById('railState')) {
      document.getElementById('railState').textContent = stTxt + (job.active && pct > 0 ? ' · ' + pct + '%' : '');
    }

    const pos = th.position || [0, 0, 0, 0];
    document.getElementById('posX').textContent = Number(pos[0] || 0).toFixed(1);
    document.getElementById('posY').textContent = Number(pos[1] || 0).toFixed(1);
    document.getElementById('posZ').textContent = Number(pos[2] || 0).toFixed(2);
    document.getElementById('homedAxes').textContent = th.homed_axes || 'none';
    if (document.getElementById('railPos')) {
      document.getElementById('railPos').textContent = `X${Number(pos[0]||0).toFixed(0)} Y${Number(pos[1]||0).toFixed(0)} Z${Number(pos[2]||0).toFixed(1)}`;
    }

    if (data.camera && !camStreaming) {
      document.getElementById('camStatusText').textContent = data.camera.active
        ? `Camera ready on ${data.camera.device} (${data.camera.card})`
        : (data.camera.error || 'No camera detected');
    }

    const aceEl = document.getElementById('aceSummary');
    const railAce = document.getElementById('railAce');
    const hubs = data.ace && data.ace.hub_status && data.ace.hub_status.filament_hubs;
    if (hubs && hubs.length) {
      const h0 = shownHub(hubs);
      const ds = h0.dryer_status || {};
      const drying = !!(ds.status && ds.status !== 'stop');
      const dryTxt = drying ? `Drying ${ds.target_temp}°C (${Math.floor((ds.remain_time || 0) / 60)}h ${Math.round(ds.remain_time || 0) % 60}m left)` : 'Dryer Standby';
      const slotsTxt = (h0.slots || []).map(s => `S${aceBase() + s.index + 1}: ${s.type || '?'} (${s.status})`).join(' · ');
      aceEl.textContent = `${h0.filament_model || 'ACE Pro'} — ${dryTxt}${h0.temp ? ' · Chamber ' + h0.temp + '°C' : ''}`;
      if (railAce) railAce.textContent = drying ? `Drying ${ds.target_temp}°C` : `ACE Pro · ${hubs.length * 4} Slots`;
      const db = document.getElementById('aceDryBadge');
      if (db) {
        db.textContent = drying ? `Drying ${ds.target_temp}°C` : 'Dryer Standby';
        db.className = 'pill ' + (drying ? 'pill-green' : 'pill-neutral');
      }
      loadKinds();
      spoolsLeft = data.spools || {};
      const ext = document.getElementById('extLeft');
      if (ext && document.activeElement !== ext) ext.value = spoolsLeft.ext === undefined ? '' : Math.round(spoolsLeft.ext);
      renderSpools(h0, data.ace.hub_status);
    } else if (data.ace && data.ace.connected !== false && Object.keys(data.ace).length > 0) {
      aceEl.textContent = 'ACE Pro Connected (4 Slots Ready)';
      if (railAce) railAce.textContent = 'ACE Pro · 4 Slots';
    } else {
      aceEl.textContent = 'No ACE Pro detected (single-spool mode)';
      if (railAce) railAce.textContent = 'Single Spool';
    }

    drawTempChart(data.temps);
    drawBedMesh(st.bed_mesh);
    if (data.settings) {
      const at = document.getElementById('adaptiveToggle');
      if (at) at.checked = !!data.settings.adaptive_mesh_enabled;
      const opts = { optAutoLevel: 'print_auto_level', optFlowCal: 'print_flow_cal', optVibCal: 'print_vibration_cal' };
      for (const [id, key] of Object.entries(opts)) {
        const o = document.getElementById(id);
        if (o) o.checked = !!data.settings[key];
      }
      const stg = document.getElementById('spaghettiToggle');
      if (stg) stg.checked = !!data.settings.spaghetti_enabled;
      const spt = document.getElementById('spaghettiPauseToggle');
      if (spt) spt.checked = !!data.settings.spaghetti_auto_pause;
      const lct = document.getElementById('layerCheckToggle');
      if (lct) lct.checked = !!data.settings.first_layer_check;
      const fai = document.getElementById('failureAI');
      if (fai && document.activeElement !== fai && !fai.dataset.typed) fai.value = data.settings.failure_ai || '';
      const ss = document.getElementById('spagSensSlider');
      const sv = document.getElementById('spagSensVal');
      if (ss && data.settings.spaghetti_sensitivity) { ss.value = data.settings.spaghetti_sensitivity; if (sv) sv.textContent = data.settings.spaghetti_sensitivity + '%'; }
      const tl = document.getElementById('timelapseToggle');
      if (tl) tl.checked = !!data.settings.timelapse_enabled;
      const sm = job.speed_mode || 'standard'; // what the engine really uses
      document.querySelectorAll('.speed-chip').forEach(b => b.classList.toggle('active', b.dataset.mode === sm));
      const rsm = document.getElementById('railSpeedMode');
      if (rsm) rsm.textContent = sm === 'custom' ? job.speed + '%' : sm.charAt(0).toUpperCase() + sm.slice(1);
      if (data.settings.mesh_grid_size) updateMeshGridUI(data.settings.mesh_grid_size);
      const ft = document.getElementById('finishTune');
      if (ft) ft.checked = !!data.settings.finish_tune;
      const fn = document.getElementById('finishTuneName');
      if (fn && document.activeElement !== fn && data.settings.finish_tune_name) fn.value = data.settings.finish_tune_name;
      const ih = document.getElementById('idleHeat');
      if (ih && document.activeElement !== ih) ih.value = String(data.settings.idle_heat_minutes || 0);
    }
    if (data.vision) renderVisionStatus(data.vision);
    if (data.hms) {
      renderHMS(data.hms);
      const rh = document.getElementById('railHms');
      if (rh) rh.textContent = `Health ${data.hms.health_score}%`;
      const dot = document.getElementById('hmsDot');
      const open = (data.hms.alerts || []).filter(a => a.severity !== 'info').length;
      dot.hidden = !open;
      dot.textContent = open;
    }
    loadObjects();
  } catch (e) {
    const cp = document.getElementById('connPill');
    cp.textContent = 'Disconnected';
    cp.className = 'pill pill-red';
  }
}

// Files & OrcaSlicer upload
function copyOrcaHost() {
  navigator.clipboard?.writeText(printerIP + ':7125');
  toast('Copied ' + printerIP + ':7125');
}

function pickFile(andPrint) {
  uploadAndPrint = andPrint;
  document.getElementById('fileInput').click();
}

async function handleFileSelect(files) {
  if (!files || !files.length) return;
  const f = files[0];
  // Choosing the same file once more is a change too, for a part that was sliced again.
  document.getElementById('fileInput').value = '';
  const st = document.getElementById('uploadStatus');
  st.textContent = `Uploading ${f.name} (${fmtSize(f.size)})...`;
  const fd = new FormData();
  fd.append('file', f);
  if (uploadAndPrint) fd.append('print', 'true');
  try {
    const r = await fetch('/server/files/upload', { method: 'POST', body: fd });
    const j = await r.json();
    if (j.error) { st.textContent = 'Upload error: ' + j.error.message; return; }
    if (uploadAndPrint && j.print_error) st.textContent = `Uploaded, but not started: ${j.print_error}`;
    else st.textContent = uploadAndPrint ? `Uploaded & started: ${f.name}` : `Uploaded: ${f.name}`;
    toast(st.textContent);
    loadFiles();
  } catch (e) {
    st.textContent = 'Upload failed: ' + e.message;
  }
}

async function deleteFile(path) {
  if (!confirm('Delete ' + path + '?')) return;
  const r = await fetch('/server/files/gcodes/' + path.split('/').map(encodeURIComponent).join('/'), { method: 'DELETE' }).then(r => r.json()).catch(e => ({ error: e }));
  toast(r.error ? r.error.message : 'Deleted ' + path);
  loadFiles();
}

// Console
async function loadConsole() {
  const box = document.getElementById('consoleBox');
  if (!box) return;
  try {
    const res = await apiGet('/server/gcode_store?count=120');
    const logs = (res.result && res.result.gcode_store) || [];
    box.innerHTML = logs.map(l => {
      const cls = l.type === 'command' ? 'log-cmd' : (l.message.startsWith('!!') ? 'log-err' : 'log-resp');
      const prefix = l.type === 'command' ? '&gt; ' : '';
      return `<div class="${cls}">${prefix}${l.message.replace(/</g, '&lt;')}</div>`;
    }).join('');
    box.scrollTop = box.scrollHeight;
  } catch {}
}

function submitConsole() {
  const inp = document.getElementById('gcodeInput');
  const cmd = inp.value.trim();
  if (!cmd) return;
  cmdHistory.unshift(cmd);
  histIdx = -1;
  inp.value = '';
  sendGcode(cmd);
}

function handleConsoleKey(e) {
  if (e.key === 'Enter') submitConsole();
  else if (e.key === 'ArrowUp' && cmdHistory.length) {
    histIdx = Math.min(cmdHistory.length - 1, histIdx + 1);
    e.target.value = cmdHistory[histIdx];
  } else if (e.key === 'ArrowDown') {
    histIdx = Math.max(-1, histIdx - 1);
    e.target.value = histIdx === -1 ? '' : cmdHistory[histIdx];
  }
}

function clearConsole() { document.getElementById('consoleBox').innerHTML = ''; }

// System & Privacy
async function loadPrivacy() {
  const box = document.getElementById('privacyReport');
  try {
    const p = await apiGet('/opens1/privacy');
    box.innerHTML = `
      <div class="audit-row"><span>Zero-Cloud Status</span><span class="${p.zero_cloud_verified ? 'ok' : 'warn'}">${p.zero_cloud_verified ? 'VERIFIED 100% LOCAL' : 'CHECK CONNECTIONS'}</span></div>
      <div class="audit-row"><span>Stock Cloud Daemons Removed</span><span class="ok">${(p.cloud_daemons_removed || []).join(', ')}</span></div>
      <div class="audit-row"><span>Running Cloud Processes</span><span class="${(p.running_cloud_daemons || []).length === 0 ? 'ok' : 'warn'}">${(p.running_cloud_daemons || []).length}</span></div>
      <div class="audit-row"><span>External (Non-LAN) TCP Sockets</span><span class="${(p.external_tcp_connections || []).length === 0 ? 'ok' : 'warn'}">${(p.external_tcp_connections || []).length}</span></div>
      <div class="audit-row"><span>Switched on by you</span><span class="muted">${(p.switched_on_by_you || []).join(', ') || 'Nothing'}</span></div>
      <div class="audit-row"><span>Vendor servers blocked</span><span class="${p.hosts_sinkhole_active ? 'ok' : 'muted'}">${p.hosts_sinkhole_active ? 'ACTIVE (0.0.0.0)' : 'Standby'}</span></div>
      <div class="audit-row"><span>Camera Mode</span><span class="ok">${(p.camera && p.camera.protocol) || 'Local V4L2'}</span></div>
      <div class="audit-row"><span>Stock Firmware Backup</span><span class="${p.stock_backup_available ? 'ok' : 'muted'}">${p.stock_backup_available ? 'Saved (/userdata/opens1/stock_backup)' : 'Not detected'}</span></div>
    `;
  } catch {
    box.textContent = 'Privacy audit unavailable';
  }
}

async function scanWifi() {
  toast('Scanning Wi-Fi...');
  const list = document.getElementById('wifiScanList');
  let res;
  try { res = await apiGet('/opens1/wifi/scan'); } catch { toast('The scan did not work. Try again.'); return; }
  // The names come from whoever is nearby: they go in as text, never as a piece of the page.
  list.textContent = '';
  for (const n of res.networks || []) {
    const b = document.createElement('button');
    b.className = 'chip';
    b.textContent = n;
    b.onclick = () => { document.getElementById('wifiSsid').value = n; };
    list.appendChild(b);
  }
  if (!list.children.length) list.innerHTML = '<span class="muted">No networks returned</span>';
}

async function connectWifi() {
  const ssid = document.getElementById('wifiSsid').value.trim();
  const password = document.getElementById('wifiPass').value;
  if (!ssid) { toast('Enter an SSID first'); return; }
  const r = await apiPost('/opens1/wifi/connect', { ssid, password });
  toast(r.error ? r.error.message : 'Connecting. If it fails, the printer returns to this network in a minute.');
}

// Messages to a phone. The token is never sent back by the printer; an empty field keeps it.
let notifySaved = {};

// The fields that the chosen service needs. A saved token belongs to the service it was saved for.
function showNotifyService() {
  const el = id => document.getElementById(id);
  const ha = el('notifyService').value === 'homeassistant';
  const saved = notifySaved.has_token && notifySaved.service === el('notifyService').value;
  el('notifyServer').placeholder = ha ? 'http://192.168.1.20:8123' : 'http://192.168.1.20:2586';
  el('notifyTopicLbl').hidden = el('notifyTopic').hidden = ha;
  el('notifyTokenLbl').textContent = ha ? 'Webhook ID' : 'Access token';
  el('notifyToken').placeholder = saved ? 'Saved. Leave empty to keep it' : ha ? 'From the webhook trigger of your automation' : 'Only if your server asks for one';
  el('notifyNoTokenRow').hidden = ha || !saved;
  el('notifyOwnCertRow').hidden = !/^\s*https:/i.test(el('notifyServer').value);
}

function showNotify(d) {
  const el = id => document.getElementById(id);
  notifySaved = d;
  el('notifyOn').checked = !!d.enabled;
  el('notifyService').value = d.service || 'ntfy';
  el('notifyServer').value = d.server || '';
  el('notifyTopic').value = d.topic || '';
  el('notifyToken').value = '';
  el('notifyNoToken').checked = false;
  el('notifyOwnCert').checked = !!d.own_cert;
  el('notifyAccept').hidden = true;
  el('notifyFirstLayer').checked = !!d.first_layer;
  el('notifyPicture').checked = !!d.picture;
  showNotifyService();
  el('notifyWhat').value = d.problems_only ? 'problems' : 'all';
  el('notifyNote').textContent = d.last_error ? 'The last message did not arrive. ' + d.last_error : d.note || '';
}

async function loadNotify() {
  try { showNotify(await apiGet('/opens1/notify')); } catch (e) { document.getElementById('notifyNote').textContent = 'The printer did not answer.'; }
}

async function saveNotify(test) {
  const el = id => document.getElementById(id);
  const body = { enabled: el('notifyOn').checked, service: el('notifyService').value, server: el('notifyServer').value, topic: el('notifyTopic').value, problems_only: el('notifyWhat').value === 'problems', first_layer: el('notifyFirstLayer').checked, picture: el('notifyPicture').checked, own_cert: el('notifyOwnCert').checked };
  const token = el('notifyToken').value.trim();
  if (token || el('notifyNoToken').checked) body.token = token;
  const r = await apiPost('/opens1/notify', body);
  if (r.error) { toast(r.error.message); return; }
  showNotify(r);
  if (!test) { toast(r.enabled ? 'Saved. Messages go to your phone' : 'Saved. No messages are sent'); return; }
  toast('Sending a test message');
  const t = await apiPost('/opens1/notify/test');
  const noPicture = r.picture && !t.picture ? ', but the camera gave no picture' : '';
  const how = t.error ? t.error.message : r.service === 'homeassistant'
    ? 'Home Assistant answered' + noPicture + '. If nothing arrives, check the webhook ID: Home Assistant does not say when it is wrong'
    : t.note || 'The server took the test message' + (noPicture || '. It should be on your phone now');
  toast(how);
  el('notifyNote').textContent = how; // stays to be read
  el('notifyAccept').hidden = !t.ask_for_own_cert;
}

function acceptOwnCert() {
  document.getElementById('notifyOwnCert').checked = true;
  saveNotify(true);
}

// Help for the service that is chosen. For Home Assistant the ID of the webhook is made here and
// put into the form too, so that both sides have the same.
function openNotifyHelp() {
  const el = id => document.getElementById(id);
  const box = el('notifyHelp');
  const ha = el('notifyService').value === 'homeassistant';
  el('notifyHelpTitle').textContent = ha ? 'Messages through Home Assistant' : 'Messages through ntfy';
  el('notifyHelpNtfy').hidden = ha;
  el('notifyHelpHA').hidden = !ha;
  const saved = notifySaved.has_token && notifySaved.service === 'homeassistant';
  // Home Assistant names a camera after the address it was made with.
  el('notifyHelpPicture').textContent = 'http://' + printerIP + '/opens1/notify/picture.jpg';
  el('notifyHelpCamera').textContent = 'camera.' + printerIP.toLowerCase().replace(/[^a-z0-9]+/g, '_');
  if (ha && !saved && !el('notifyToken').value.trim()) newWebhookId();
  else showWebhookId();
  box.showModal();
  box.scrollTop = 0;
}

function newWebhookId() {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  document.getElementById('notifyToken').value = 'open-s1-' + Array.from(bytes, b => b.toString(16).padStart(2, '0')).join('');
  showWebhookId();
}

function showWebhookId() {
  const id = document.getElementById('notifyToken').value.trim();
  document.getElementById('notifyHelpId').textContent = id || 'the-id-you-saved';
  document.getElementById('notifyHelpIdNote').textContent = id
    ? 'The webhook ID is in the form already. It works like a password, and counts from when you press Save.'
    : 'An ID is saved, and the printer does not show it. Use the one in your automation, or make a new one for both.';
}

// Copies the text of an element. Browsers have navigator.clipboard only on pages with https or on
// localhost, which the printer is not; there the text is selected and copied the old way.
async function copyHelp(id, btn) {
  const el = document.getElementById(id);
  let done = false;
  try {
    await navigator.clipboard.writeText(el.textContent);
    done = true;
  } catch (e) {
    getSelection().selectAllChildren(el);
    done = document.execCommand('copy');
  }
  btn.textContent = done ? 'Copied' : 'Selected. Copy it with Ctrl+C';
  setTimeout(() => { btn.textContent = 'Copy'; }, 2500);
}

// Changes in the editor that are not saved yet stay when the tab is opened again (keepEdits).
// Only the Reload button takes them away.
let cfgDirty = false;
async function loadConfig(keepEdits) {
  const ed = document.getElementById('cfgEditor');
  if (cfgDirty && keepEdits) return;
  try {
    const res = await apiGet('/opens1/config');
    if (cfgDirty && keepEdits) return; // typed while the printer answered
    ed.value = res.content || '';
    cfgDirty = false;
  } catch {}
}

async function saveConfig() {
  const content = document.getElementById('cfgEditor').value;
  const res = await apiPost('/opens1/config', { content });
  if (!res.error && document.getElementById('cfgEditor').value === content) cfgDirty = false;
  toast(res.error ? 'Save error: ' + res.error.message : 'Saved printer.cfg (backup created). Click Firmware Restart to apply.');
}

async function restartFirmware() {
  const r = await apiPostGuarded('/printer/firmware_restart');
  if (!r.cancelled) toast(r.error ? r.error.message : 'Restarting the motion system. A message tells when it is ready');
}

function confirmReboot() {
  if (confirm('Reboot the Kobra S1 now?')) {
    apiPostGuarded('/machine/reboot').then(r => { if (!r.cancelled) toast(r.error ? r.error.message : 'Rebooting printer...'); });
  }
}

function confirmRestoreStock() {
  if (confirm('Restore stock Anycubic startup scripts and reboot?')) {
    apiPostGuarded('/opens1/restore-stock').then(r => { if (!r.cancelled) toast(r.message || r.error?.message || 'Restoring...'); });
  }
}

// Updates from the release page on GitHub
let updTimer = 0;
async function loadUpdate() {
  const el = id => document.getElementById(id);
  let u;
  try { u = await apiGet('/opens1/update'); } catch { el('updState').textContent = 'Not available'; return; }
  if (document.activeElement !== el('updMode')) el('updMode').value = u.mode;
  const at = u.checked ? new Date(u.checked * 1000).toLocaleString() : '';
  let text = 'Version ' + u.version + ' is running. ';
  if (u.doing) text += u.doing + (u.percent ? ', ' + u.percent + '%' : '') + '…';
  else if (u.new) text += 'Version ' + u.new + ' of ' + u.new_date + ' is available.' + (u.skipped ? ' It is not installed by itself: ' + u.skipped + '.' : '');
  else if (at) text += 'It is the newest one. Last look: ' + at + '.';
  else text += 'Nobody has looked for a newer one yet.';
  el('updState').textContent = text;
  el('updFailed').hidden = !u.failed || !!u.doing;
  el('updFailed').textContent = u.failed || '';
  el('updTag').hidden = !u.new;
  el('updTag').textContent = u.new ? u.new + ' available' : '';
  // The changes come from outside: they go in as text.
  const news = el('updNews');
  news.textContent = '';
  for (const c of u.changes || []) {
    const h = document.createElement('strong');
    h.textContent = (u.new ? 'New in ' : 'What came with ') + c.version + ', ' + c.date;
    const p = document.createElement('div');
    p.className = 'muted';
    p.style.cssText = 'white-space:pre-line;margin:4px 0 12px';
    p.textContent = c.text;
    news.append(h, p);
  }
  el('updGo').hidden = !u.new || !!u.doing;
  el('updGo').textContent = 'Install ' + (u.new || '');
  el('updCheck').disabled = !!u.doing;
  el('updBack').hidden = !u.can_go_back || !!u.doing;
  el('updBack').textContent = 'Go back to ' + (u.previous || 'the version before');
  clearTimeout(updTimer);
  if (u.doing) updTimer = setTimeout(loadUpdate, 1000);
}

async function saveUpdateMode() {
  const r = await apiPost('/opens1/settings', { update_mode: document.getElementById('updMode').value });
  toast(r.error ? r.error.message : 'Saved');
}

async function checkUpdate() {
  const r = await apiPost('/opens1/update', { action: 'check' });
  if (r.error) toast(r.error.message);
  setTimeout(loadUpdate, 300);
}

async function installUpdate() {
  if (!confirm('Install the new version now? Open S1 restarts, which takes a few seconds. If the new version does not run well, this one comes back by itself.')) return;
  const r = await apiPost('/opens1/update', { action: 'install' });
  toast(r.error ? r.error.message : 'Downloading the update');
  setTimeout(loadUpdate, 300);
}

// Local Wi-Fi OTA
let otaUploadKind = 'bundle';

async function loadOTA() {
  const box = document.getElementById('otaStatus');
  if (!box) return;
  try {
    const o = await apiGet('/opens1/ota/status');
    const sha = o.binary_sha256 ? o.binary_sha256.slice(0, 16) + '...' : 'n/a';
    box.innerHTML = `
      <div class="audit-row"><span>Firmware / Build</span><span class="ok">Open S1 v${o.version} (${o.build_id || 'dev'})</span></div>
      <div class="audit-row"><span>Wi-Fi OTA Receiver</span><span class="ok">ACTIVE (Local LAN Only)</span></div>
      <div class="audit-row"><span>Running Binary SHA-256</span><span class="muted" style="font-family:monospace">${sha}</span></div>
      <div class="audit-row"><span>Previous Binary Rollback</span><span class="${o.has_prev_binary ? 'ok' : 'muted'}">${o.has_prev_binary ? 'Available' : 'None yet'}</span></div>
      <div class="audit-row"><span>Last Update</span><span class="muted">${o.last_update || 'Before the last restart'}</span></div>
    `;
  } catch {
    box.textContent = 'OTA status unavailable';
  }
}

function pickOTA(kind) {
  otaUploadKind = kind;
  document.getElementById('otaFileInput').click();
}

async function uploadOTAFile(files) {
  if (!files || !files.length) return;
  const f = files[0];
  document.getElementById('otaFileInput').value = '';
  const msg = document.getElementById('otaMsg');
  msg.textContent = `Uploading ${f.name} over Wi-Fi...`;
  const fd = new FormData();
  fd.append('file', f);
  const endpoint = otaUploadKind === 'bundle' ? '/opens1/ota/bundle' : '/opens1/ota/binary';
  try {
    const r = await fetch(endpoint, { method: 'POST', body: fd });
    const j = await r.json();
    if (j.print_active) { msg.textContent = 'A print is running. Install the update when it is done.'; return; }
    if (j.error) { msg.textContent = 'OTA Error: ' + j.error.message; return; }
    msg.textContent = j.message || 'Update applied! Reconnecting in 4s...';
    toast('Wi-Fi OTA applied — restarting daemon');
    setTimeout(() => { loadOTA(); pollState(); }, 4500);
  } catch (e) {
    msg.textContent = 'OTA upload failed: ' + e.message;
  }
}

async function rollbackOTA() {
  if (!confirm('Go back to the previous version of Open S1?')) return;
  const r = await apiPostGuarded('/opens1/ota/rollback');
  if (r.cancelled) return;
  toast(r.error ? r.error.message : 'Going back. Open S1 restarts.');
  setTimeout(() => { loadUpdate(); loadOTA(); pollState(); }, 6000);
}

// Motion engine: the one the printer came with, or the open one built from the published source.
// The open one is started by hand and only until the printer restarts.
async function loadEngine() {
  const box = document.getElementById('engineStatus');
  if (!box) return;
  try {
    const e = await apiGet('/opens1/engine/status');
    const names = { open: 'Open engine', stock: 'Stock engine', none: 'None (starting)' };
    const running = e.switching ? 'Switching…' : (names[e.running] || e.running);
    box.innerHTML = `
      <div class="audit-row"><span>Running now</span><span class="${e.running === 'none' || e.switching ? 'muted' : 'ok'}">${esc(running)}</span></div>
      <div class="audit-row"><span>Open engine on the printer</span><span class="${e.installed ? 'ok' : 'muted'}">${e.installed ? esc(e.version || 'Yes') : 'Not yet'}</span></div>
      <div class="audit-row"><span>After a restart of the printer</span><span class="muted">Stock engine</span></div>
      ${e.last_error ? `<div class="audit-row"><span>Last switch</span><span class="muted">${esc(e.last_error)}</span></div>` : ''}
    `;
    document.getElementById('engineOpenBtn').disabled = !e.installed || e.switching || e.running === 'open';
    document.getElementById('engineStockBtn').disabled = e.switching || e.running !== 'open';
    if (e.switching) setTimeout(loadEngine, 2000);
  } catch {
    box.textContent = 'Engine status unavailable';
  }
}

async function useEngine(which) {
  const ask = which === 'open'
    ? 'Start the open motion engine?\n\nThe printer must be idle. It homes again before the next move. A restart of the printer, or "Use stock engine", brings the stock engine back.'
    : 'Go back to the stock motion engine?';
  if (!confirm(ask)) return;
  const msg = document.getElementById('engineMsg');
  const r = await apiPost('/opens1/engine/use?engine=' + which);
  msg.textContent = r.error ? r.error.message : (r.message || 'Switching…') + ' A message tells how it went.';
  setTimeout(loadEngine, 1000);
}

async function uploadEngineFiles(files) {
  const msg = document.getElementById('engineMsg');
  const wanted = ['gklib', 'libc_helper.so', 'VERSION'];
  const picked = Array.from(files || []);
  document.getElementById('engineFileInput').value = '';
  for (const f of picked) {
    if (!wanted.includes(f.name)) { msg.textContent = `"${f.name}" is not a file of the open engine (gklib, libc_helper.so, VERSION).`; return; }
  }
  for (const f of picked) {
    msg.textContent = `Putting ${f.name} on the printer…`;
    const fd = new FormData();
    fd.append('file', f);
    try {
      const r = await fetch('/opens1/engine/file?name=' + encodeURIComponent(f.name), { method: 'POST', body: fd });
      const j = await r.json();
      if (j.error) { msg.textContent = `${f.name}: ${j.error.message}`; loadEngine(); return; }
    } catch (e) {
      msg.textContent = `${f.name}: ${e.message}`;
      return;
    }
  }
  if (picked.length) msg.textContent = 'The files are on the printer. Nothing was started.';
  loadEngine();
}

// Drag & drop support
const dz = document.getElementById('dropzone');
if (dz) {
  ['dragenter', 'dragover'].forEach(ev => dz.addEventListener(ev, e => { e.preventDefault(); dz.classList.add('drag'); }));
  ['dragleave', 'drop'].forEach(ev => dz.addEventListener(ev, e => { e.preventDefault(); dz.classList.remove('drag'); }));
  dz.addEventListener('drop', e => { uploadAndPrint = false; handleFileSelect(e.dataTransfer.files); });
}

// Skip Failed Objects + Adaptive Bed Mesh
let lastObjectsData = null;

function excludeObjectAt(i) {
  const o = ((lastObjectsData || {}).objects || [])[i];
  if (o) excludeObject(o.name, !!o.excluded);
}

async function loadObjects() {
  const canvas = document.getElementById('plateCanvas');
  if (!canvas) return;
  try {
    const d = await apiGet('/opens1/objects');
    lastObjectsData = d;
    drawPlateObjects(d);
  } catch {}
}

function drawPlateObjects(d) {
  const canvas = document.getElementById('plateCanvas');
  const listEl = document.getElementById('objectList');
  const metaEl = document.getElementById('plateMeta');
  const planEl = document.getElementById('adaptivePlanTxt');
  if (!canvas || !d) return;

  const ctx = canvas.getContext('2d');
  const W = canvas.width, H = canvas.height;
  const pad = 16;
  const bedW = (d.bed_size && d.bed_size[0]) || 250;
  const bedH = (d.bed_size && d.bed_size[1]) || 250;
  const sx = (W - pad * 2) / bedW;
  const sy = (H - pad * 2) / bedH;
  const toX = x => pad + x * sx;
  const toY = y => H - pad - y * sy;

  ctx.clearRect(0, 0, W, H);
  // 25mm grid
  ctx.strokeStyle = currentTheme === 'light' ? '#dcdfd9' : '#343434';
  ctx.lineWidth = 1;
  for (let g = 0; g <= bedW; g += 25) {
    ctx.beginPath(); ctx.moveTo(toX(g), toY(0)); ctx.lineTo(toX(g), toY(bedH)); ctx.stroke();
    ctx.beginPath(); ctx.moveTo(toX(0), toY(g)); ctx.lineTo(toX(bedW), toY(g)); ctx.stroke();
  }
  ctx.strokeStyle = currentTheme === 'light' ? '#a3a99e' : '#5a5a5a';
  ctx.strokeRect(pad, pad, W - pad * 2, H - pad * 2);

  // Adaptive mesh probe footprint box
  const plan = d.adaptive_plan;
  if (plan && plan.adaptive && plan.mesh_min && plan.mesh_max) {
    const x0 = toX(plan.mesh_min[0]), y0 = toY(plan.mesh_max[1]);
    const x1 = toX(plan.mesh_max[0]), y1 = toY(plan.mesh_min[1]);
    ctx.save();
    ctx.setLineDash([5, 4]);
    ctx.strokeStyle = '#38bdf8';
    ctx.lineWidth = 1.5;
    ctx.strokeRect(x0, y0, x1 - x0, y1 - y0);
    ctx.restore();
    if (planEl) {
      planEl.textContent = `Next adaptive probe: [${plan.mesh_min[0]},${plan.mesh_min[1]}] → [${plan.mesh_max[0]},${plan.mesh_max[1]}] (${plan.probe_count[0]}×${plan.probe_count[1]} ${plan.algorithm})`;
    }
  } else if (planEl) {
    planEl.textContent = 'Probes only the print footprint for faster, flatter first layers.';
  }

  const objs = d.objects || [];
  objs.forEach(o => {
    const fill = o.excluded ? 'rgba(239,68,68,0.22)' : (o.current ? 'rgba(255,138,31,0.34)' : 'rgba(56,189,248,0.22)');
    const stroke = o.excluded ? '#ef4444' : (o.current ? '#ff8a1f' : '#38bdf8');
    ctx.fillStyle = fill;
    ctx.strokeStyle = stroke;
    ctx.lineWidth = o.current ? 2.2 : 1.5;
    if (o.polygon && o.polygon.length >= 3) {
      ctx.beginPath();
      o.polygon.forEach((pt, idx) => {
        if (idx === 0) ctx.moveTo(toX(pt[0]), toY(pt[1]));
        else ctx.lineTo(toX(pt[0]), toY(pt[1]));
      });
      ctx.closePath();
      ctx.fill();
      ctx.stroke();
    } else if (o.max_x > o.min_x) {
      const rx = toX(o.min_x), ry = toY(o.max_y);
      const rw = toX(o.max_x) - rx, rh = toY(o.min_y) - ry;
      ctx.fillRect(rx, ry, rw, rh);
      ctx.strokeRect(rx, ry, rw, rh);
    }
    if (o.center) {
      ctx.fillStyle = currentTheme === 'light' ? '#0f172a' : '#f1f5f9';
      ctx.font = '10px sans-serif';
      ctx.textAlign = 'center';
      ctx.fillText((o.name || '').slice(0, 14), toX(o.center[0]), toY(o.center[1]) + 3);
    }
  });

  if (metaEl) {
    metaEl.textContent = objs.length
      ? `${objs.length} object(s) · ${d.excluded_count || 0} skipped${d.current_object ? ' · Printing: ' + d.current_object : ''}`
      : (d.filename ? `Active: ${d.filename} (no object labels)` : 'No active print');
  }
  if (listEl) {
    if (!objs.length) {
      listEl.innerHTML = '<span class="muted">Start a multi-part print sliced with OrcaSlicer "Label objects" enabled to skip failed parts mid-print.</span>';
    } else {
      // The names come from the print file: shown as text, and the button passes a number.
      listEl.innerHTML = objs.map((o, i) => {
        const cls = o.excluded ? 'excluded' : (o.current ? 'current' : '');
        const tag = o.excluded ? 'SKIPPED' : (o.current ? 'PRINTING' : 'Skip');
        return `<button class="obj-chip ${cls}" onclick="excludeObjectAt(${i})">${esc(o.name)} <small>(${tag})</small></button>`;
      }).join('');
    }
  }
}

const plateCanvasEl = document.getElementById('plateCanvas');
if (plateCanvasEl) {
  plateCanvasEl.addEventListener('click', e => {
    if (!lastObjectsData || !lastObjectsData.objects || !lastObjectsData.objects.length) return;
    const rect = plateCanvasEl.getBoundingClientRect();
    const px = ((e.clientX - rect.left) / rect.width) * plateCanvasEl.width;
    const py = ((e.clientY - rect.top) / rect.height) * plateCanvasEl.height;
    const pad = 16, bedW = 250, bedH = 250;
    const bx = ((px - pad) / (plateCanvasEl.width - pad * 2)) * bedW;
    const by = ((plateCanvasEl.height - pad - py) / (plateCanvasEl.height - pad * 2)) * bedH;
    const hit = lastObjectsData.objects.find(o => bx >= o.min_x && bx <= o.max_x && by >= o.min_y && by <= o.max_y);
    if (hit) excludeObject(hit.name, !!hit.excluded);
  });
}

async function excludeObject(name, alreadyExcluded) {
  if (alreadyExcluded) { toast(name + ' is already skipped'); return; }
  if (!confirm(`Skip failed object "${name}"?\n\nThe printer will stop printing this object and continue all remaining parts on the bed.`)) return;
  const r = await apiPost('/opens1/objects/exclude', { name });
  toast(r.error ? 'Skip failed: ' + r.error.message : 'Skipped object: ' + name);
  loadObjects();
}

async function setAdaptiveMesh(enabled) {
  await apiPost('/opens1/settings', { adaptive_mesh_enabled: !!enabled });
  toast(enabled ? 'Adaptive Bed Mesh ON (auto-probes print area)' : 'Adaptive Bed Mesh OFF');
}

async function runAdaptiveMesh(highRes) {
  const r = await apiPost('/opens1/mesh/adaptive', { high_res: !!highRes, home_first: true, save: !!highRes });
  toast(r.error ? r.error.message : 'Measuring the bed. A message tells when it is done');
  pollState();
}

// Phase 2: Speed Modes, Auto Calibration Suite & Smart ACE Pro-Mode
async function setSpeedMode(mode) {
  toast('Switching to ' + mode.toUpperCase() + ' speed mode...');
  const r = await apiPost('/opens1/speed', { mode });
  if (r.error) { toast('Speed mode error: ' + r.error.message); return; }
  document.querySelectorAll('.speed-chip').forEach(b => b.classList.toggle('active', b.dataset.mode === mode));
  const sv = document.getElementById('speedVal');
  const sl = document.getElementById('speedSlider');
  if (sv && r.percent) sv.textContent = r.percent + '%';
  if (sl && r.percent) sl.value = r.percent;
  toast(`Speed mode: ${mode.toUpperCase()} (${r.percent}%)`);
}

async function loadCalibration() {
  const row = document.getElementById('calInfoRow');
  if (!row) return;
  try {
    const c = await apiGet('/opens1/calibrate/info');
    row.innerHTML = `
      <div><span class="muted">Input Shaper X:</span> <strong>${c.shaper_type_x || 'mzv'} @ ${c.shaper_freq_x || '60'} Hz</strong></div>
      <div><span class="muted">Input Shaper Y:</span> <strong>${c.shaper_type_y || 'mzv'} @ ${c.shaper_freq_y || '60'} Hz</strong></div>
      <div><span class="muted">Installed Nozzle:</span> <strong>${c.nozzle_diameter || 0.4} mm (${c.nozzle_material || 'std'})</strong></div>
      <div><span class="muted">Pressure advance:</span> <strong>${Number(c.pressure_advance || 0).toFixed(3)}, ${c.dyna_pa_enabled ? 'speed dependent, not remembered' : 'remembered per filament'}</strong></div>
    `;
    document.querySelectorAll('.nozzle-chip').forEach(b =>
      b.classList.toggle('active', Math.abs(Number(b.dataset.nozzle) - Number(c.nozzle_diameter || 0)) < 0.001));
    const banner = document.getElementById('fix06Banner');
    if (banner) banner.style.display = c.needs_06mm_pa_fix ? 'flex' : 'none';
    const ps = document.getElementById('paSlider');
    const pv = document.getElementById('paLiveVal');
    if (ps && c.pressure_advance !== undefined) ps.value = c.pressure_advance;
    if (pv && c.pressure_advance !== undefined) pv.textContent = Number(c.pressure_advance).toFixed(3);
  } catch {}
}

async function runCal(kind, save) {
  const r = await apiPost('/opens1/calibrate/run', { kind, save: !!save });
  toast(r.error ? r.error.message : r.started ? 'Started. A message tells when it is done' : (r.message || 'Done'));
  pollState();
  loadCalibration();
}

async function setLivePA(val) {
  const r = await apiPost('/opens1/calibrate/run', { kind: 'set_pa', advance: Number(val) });
  toast(r.error ? r.error.message : 'Pressure Advance set to ' + Number(val).toFixed(3));
}

function updateFlushLabel(val) {
  const v = Number(val);
  const el = document.getElementById('flushVal');
  const sv = document.getElementById('flushSave');
  if (el) el.textContent = v.toFixed(2) + '×';
  if (sv) {
    const diff = Math.round((1 - v / 1.5) * 100);
    sv.textContent = diff > 0 ? `(saves ~${diff}% purge vs 1.50× stock)` : `(vs 1.50× stock)`;
  }
}

async function loadAceConfig() {
  try {
    const c = await apiGet('/opens1/ace/config');
    const ar = document.getElementById('aceAutoRefill');
    const fl = document.getElementById('flushSlider');
    if (ar) ar.checked = !!c.auto_refill;
    const ti = document.getElementById('aceTighten');
    if (ti) ti.checked = !!c.tighten_spool;
    const st = document.getElementById('aceStuck');
    if (st) {
      st.checked = !!c.clog_detect || !c.can_watch_stuck;
      st.disabled = !c.can_watch_stuck;
      document.getElementById('aceStuckNote').textContent = c.can_watch_stuck
        ? 'Pauses when the filament does not follow: a tangled spool, a blocked tube or a clogged nozzle.'
        : "Anycubic's engine does this in its own way, always.";
    }
    if (fl && c.flush_multiplier) { fl.value = c.flush_multiplier; updateFlushLabel(c.flush_multiplier); }
  } catch {}
}

async function saveAceConfig() {
  const auto_refill = !!document.getElementById('aceAutoRefill')?.checked;
  const flush_multiplier = Number(document.getElementById('flushSlider')?.value || 1.0);
  const r = await apiPost('/opens1/ace/config', { auto_refill, flush_multiplier, tighten_spool: !!document.getElementById('aceTighten')?.checked, ...(document.getElementById('aceStuck')?.disabled === false ? { clog_detect: document.getElementById('aceStuck').checked } : {}) });
  toast(r.error ? 'ACE config error: ' + r.error.message : `ACE Pro saved (Refill:${auto_refill?'ON':'OFF'}, Flush:${flush_multiplier.toFixed(2)}×)`);
}

async function aceAction(action, slot) {
  const r = await apiPost('/opens1/ace/action', { action, slot: aceBase() + slot });
  toast(r.error ? r.error.message : r.started ? 'Started. A message tells when it is done' : `ACE Pro ${action} done`);
  pollState();
}

// Phase 3: Local Timelapse & Local CV Spaghetti Detection
function renderVisionStatus(v) {
  const txt = document.getElementById('spagScoreTxt');
  if (txt) {
    const m = v.metrics || {};
    const how = { plate: 'plate compared with the print', server: 'judged by your server', picture: 'only by how much the picture changes' }[v.method];
    txt.textContent = `Suspicion ${Math.round(v.anomaly_score || 0)} of 100${how ? ', ' + how : ''}${v.recording ? ', recording ' + v.frames_recorded + ' pictures' : ''}`;
  }
  const ban = document.getElementById('spaghettiAlertBanner');
  const at = document.getElementById('spaghettiAlertTxt');
  if (ban && at) {
    ban.style.display = v.alert_active ? 'flex' : 'none';
    at.textContent = v.alert_message || '';
  }
  const an = document.getElementById('failureAINote');
  if (an) an.textContent = v.server_error ? 'Last try: ' + v.server_error : '';
}

function typingAI() { document.getElementById('failureAI').dataset.typed = 1; }

async function saveFailureAI() {
  const field = document.getElementById('failureAI'), want = field.value.trim();
  const r = await apiPost('/opens1/settings', { failure_ai: want });
  if (r.error) { toast(r.error.message); return; }
  if (want && !r.failure_ai) { toast('That is not the address of a computer on your network'); return; }
  delete field.dataset.typed;
  field.value = r.failure_ai || '';
  toast(want ? 'The server is asked while the watch is on' : 'No server is asked');
}

async function saveVisionSettings() {
  const spaghetti_enabled = !!document.getElementById('spaghettiToggle')?.checked;
  const spaghetti_auto_pause = !!document.getElementById('spaghettiPauseToggle')?.checked;
  const spaghetti_sensitivity = Number(document.getElementById('spagSensSlider')?.value || 60);
  const timelapse_enabled = !!document.getElementById('timelapseToggle')?.checked;
  const first_layer_check = !!document.getElementById('layerCheckToggle')?.checked;
  await apiPost('/opens1/settings', { spaghetti_enabled, spaghetti_auto_pause, spaghetti_sensitivity, timelapse_enabled, first_layer_check });
  toast('Saved');
}

async function runSpaghettiScan() {
  toast('Running local CV camera scan...');
  const r = await apiPost('/opens1/spaghetti/scan');
  if (r.error) { toast('CV scan error: ' + r.error.message); return; }
  renderVisionStatus(r);
  toast(`Suspicion ${Math.round(r.anomaly_score || 0)} of 100`);
}

async function resetSpaghetti() {
  const r = await apiPost('/opens1/spaghetti/reset');
  renderVisionStatus(r);
  toast('CV baseline reset & alert cleared');
}

async function takeTimelapseSnap() {
  toast('Capturing local timelapse clip...');
  const r = await apiPost('/opens1/timelapse/snap');
  toast(r.error ? 'Snap failed: ' + r.error.message : 'Saved local timelapse: ' + (r.file || 'frame appended'));
  loadTimelapses();
}

async function loadTimelapses() {
  const box = document.getElementById('timelapseList');
  if (!box) return;
  try {
    const res = await apiGet('/opens1/timelapse/list');
    const files = timelapses = res.files || [];
    if (!files.length) { box.innerHTML = '<span class="muted">No local timelapses yet — switch on the recording, or press "Record a test clip".</span>'; return; }
    box.innerHTML = files.map((f, i) => {
      const recording = res.status && res.status.recording && res.status.recording_file === f.name;
      const thumb = f.thumb_url ? `<img src="${esc(f.thumb_url)}" alt="" loading="lazy" />` : '';
      return `<div class="tl-item">
        <button class="tl-play" onclick="openPlayer(${i})" title="Play">${thumb}<svg class="ico" viewBox="0 0 24 24"><path d="M8 5l11 7-11 7V5z"/></svg></button>
        <div class="tl-name"><span>${esc(timelapseName(f.name))}</span><small class="muted">${recording ? 'Recording now' : new Date(f.modified * 1000).toLocaleDateString() + ' · ' + fmtSize(f.size)}</small></div>
        <div class="btn-group">
          <a class="btn btn-sm btn-plain" href="${esc(f.url)}" download>Save</a>
          ${recording ? '' : `<button class="btn btn-sm btn-danger-outline" onclick="deleteTimelapse('${esc(f.name)}')">Delete</button>`}
        </div>
      </div>`;
    }).join('');
  } catch {}
}

async function deleteTimelapse(name) {
  await fetch('/opens1/timelapse/file/' + encodeURIComponent(name), { method: 'DELETE' });
  toast('Deleted timelapse ' + name);
  loadTimelapses();
}

// Phase 4: OpenS1 HMS Health & Maintenance Tracker
function renderHMS(h) {
  const pill = document.getElementById('hmsScorePill');
  if (pill) {
    pill.textContent = `${h.health_score}% ${h.status || 'Healthy'}`;
    pill.className = 'pill ' + (h.health_score >= 85 ? 'pill-green' : 'pill-red');
  }
  const list = document.getElementById('hmsAlertList');
  if (list) {
    const alerts = h.alerts || [];
    if (!alerts.length) {
      list.innerHTML = '<div class="audit-row"><span class="ok">All systems nominal — zero active faults</span><span class="muted">HMS Clear</span></div>';
    } else {
      list.innerHTML = alerts.map(a => `
        <div class="hms-card ${a.severity}">
          <div>
            <div class="hms-title">[${esc(a.code)}] ${esc(a.title)}</div>
            <div class="hms-desc">${esc(a.description)}</div>
          </div>
          ${a.fix_action ? `<button class="btn btn-sm btn-primary" onclick="runHMSFix('${a.fix_action}')">${a.fix_label || 'Fix'}</button>` : ''}
        </div>`).join('');
    }
  }
  const sg = document.getElementById('hmsStatsGrid');
  if (sg && h.stats) {
    sg.innerHTML = `
      <div><span class="muted">Total Print Time:</span> <strong>${h.stats.total_print_hours || 0} hrs</strong></div>
      <div><span class="muted">Nozzle Hours:</span> <strong>${h.stats.nozzle_hours || 0} hrs</strong></div>
      <div><span class="muted">Filament Used:</span> <strong>${h.stats.filament_meters || 0} m</strong></div>
      <div><span class="muted">Completed / Canceled:</span> <strong>${h.stats.prints_completed || 0} / ${h.stats.prints_canceled || 0}</strong></div>
    `;
  }
  const ml = document.getElementById('maintList');
  if (ml && h.maintenance) {
    ml.innerHTML = h.maintenance.map(m => `
      <div class="audit-row">
        <div>
          <strong>${m.name}</strong>
          <div class="muted" style="font-size:11.5px">${m.remaining_hours}h remaining of ${m.interval_hours}h interval (${m.percent_used}% used)</div>
        </div>
        <button class="btn btn-sm ${m.due ? 'btn-primary' : 'btn-plain'}" onclick="markServiced('${m.id}')">${m.due ? 'Due · Mark Done' : 'Reset'}</button>
      </div>`).join('');
  }
}

async function loadHMS() {
  try { renderHMS(await apiGet('/opens1/hms')); } catch {}
}

async function runHMSFix(action) {
  toast('Running HMS fix: ' + action + '...');
  const r = await apiPostGuarded('/opens1/hms/fix', { action });
  if (r.cancelled) return;
  toast(r.error ? 'HMS fix error: ' + r.error.message : (r.message || 'HMS fix applied'));
  loadHMS();
  loadCalibration();
}

async function markServiced(item) {
  const r = await apiPost('/opens1/hms/service', { item });
  renderHMS(r);
  toast('Maintenance timer reset');
}

// Configurable Bed Mesh Grid Selector (5x5, 6x6, 7x7, 8x8, 9x9)
function updateMeshGridUI(sz) {
  selectedMeshGrid = Math.max(5, Math.min(9, Number(sz) || 5));
  const pts = selectedMeshGrid * selectedMeshGrid;
  const alg = selectedMeshGrid >= 6 ? 'bicubic' : 'lagrange';
  document.querySelectorAll('.mesh-chip').forEach(b => b.classList.toggle('active', Number(b.dataset.grid) === selectedMeshGrid));
  const btn = document.getElementById('runMeshBtn');
  if (btn) btn.textContent = `Run ${selectedMeshGrid}×${selectedMeshGrid} Bed Level`;
  const ql = document.getElementById('qLevelLbl');
  if (ql) ql.textContent = `Level ${selectedMeshGrid}×${selectedMeshGrid}`;
  const hint = document.getElementById('meshGridHint');
  if (hint) hint.textContent = `${pts} probe points · ${alg}`;
  const rmg = document.getElementById('railMeshGrid');
  if (rmg) rmg.textContent = `${selectedMeshGrid}×${selectedMeshGrid}`;
}

async function selectMeshGrid(sz) {
  updateMeshGridUI(sz);
  const r = await apiPost('/opens1/mesh/grid', { size: selectedMeshGrid, run_now: false });
  toast(r.error ? 'Grid error: ' + r.error.message : (r.message || `Bed mesh grid set to ${selectedMeshGrid}×${selectedMeshGrid}`));
}

async function runSelectedMeshGrid() {
  const sz = selectedMeshGrid;
  const r = await apiPost('/opens1/mesh/grid', { size: sz, run_now: true, home_first: true, save: true });
  toast(r.error ? r.error.message : `Measuring ${sz * sz} points. A message tells when it is done`);
  pollState();
}

