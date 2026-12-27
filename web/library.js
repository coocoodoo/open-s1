'use strict';
// Print history, storage, the offer to continue after a power cut, and the timelapse player.

// ---------------------------------------------------------------------------
// After a power cut
// ---------------------------------------------------------------------------

function renderResume(data) {
  const r = data.resume;
  $('resumeCard').hidden = !r && !data.resuming;
  $('resumeButtons').hidden = !r;
  if (data.resuming) {
    $('resumeTitle').textContent = 'Continuing the print';
    $('resumeFacts').textContent = 'Heating up, this takes a few minutes';
    return;
  }
  if (!r) return;
  $('resumeTitle').textContent = 'Print was interrupted';
  $('resumeFile').textContent = shortName(r.file);
  $('resumeFacts').textContent = `Stopped at layer ${r.layer} of ${r.layers}, ${Math.round(r.progress * 100)}% done`;
  showImage($('resumePic'), r.preview ? previewURL(r.preview, 'png') : '');
}

async function answerResume(goOn) {
  if (!confirm(goOn ? 'Is the part still stuck to the plate, and is the plate clear around it?\n\nThe printer heats up and moves right away.' : 'Forget the saved position? The print cannot be continued afterwards.')) return;
  const r = await apiPost('/opens1/resume', { resume: goOn });
  toast(r.error ? r.error.message : goOn ? 'Continuing the print' : 'Discarded');
  pollState();
}

// ---------------------------------------------------------------------------
// History and storage
// ---------------------------------------------------------------------------

function showFilesView(which) {
  const history = which === 'history';
  document.querySelectorAll('.files-chip').forEach(b => b.classList.toggle('active', b.dataset.view === which));
  $('fileList').hidden = $('fileSearch').hidden = $('fileSort').hidden = history;
  $('historyCard').hidden = !history;
  if (history) loadHistory();
}

const factHTML = list => list.map(([k, v]) => `<div><span>${k}</span><strong>${esc(v)}</strong></div>`).join('');
const outcome = { completed: ['Finished', 'on'], cancelled: ['Cancelled', 'bad'], error: ['Stopped', 'bad'], interrupted: ['Power cut or restart', 'warn-badge'], in_progress: ['Printing', 'on'] };

async function loadHistory(change) {
  const r = change || await apiGet('/opens1/history').catch(() => null);
  if (!r) return;
  const t = r.totals;
  $('historyTotals').innerHTML = factHTML([['Prints', t.jobs], ['Finished', t.jobs ? Math.round(t.completed / t.jobs * 100) + '%' : '-'], ['Print time', shortTime(t.printed)], ['Filament', (t.filament / 1000).toFixed(1) + ' m']]);
  $('historyList').innerHTML = r.jobs.map(j => {
    const [label, cls] = outcome[j.status] || [j.status, ''];
    const when = j.start > 1735689600 ? new Date(j.start * 1000).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' }) : 'Time unknown';
    const facts = [when, shortTime(j.printed), j.layers ? `layer ${j.layer} of ${j.layers}` : '', j.filament ? (j.filament / 1000).toFixed(1) + ' m' + (j.material ? ' ' + j.material : '') : ''].filter(Boolean).join(' · ');
    return `<div class="history-item">
      <div class="history-pic">${j.picture ? `<img src="/opens1/history/picture/${esc(j.id)}.png" alt="" loading="lazy" />` : CUBE}</div>
      <div class="history-main"><strong title="${esc(j.file)}">${esc(shortName(j.file))}</strong><small class="muted">${esc(facts)}</small></div>
      <span class="badge ${cls}">${esc(label)}</span>
      <div class="btn-group">${j.exists && j.status !== 'in_progress' ? `<button class="btn btn-sm btn-primary" data-file="${esc(j.file)}" onclick="printAgain(this.dataset.file)">Print again</button>` : ''}
      ${j.status === 'in_progress' ? '' : `<button class="btn btn-sm btn-plain" onclick="removeHistory('${esc(j.id)}')">Remove</button>`}</div></div>`;
  }).join('') || '<div class="muted">Prints are listed here from now on.</div>';
}

async function removeHistory(id) {
  loadHistory(await fetch('/opens1/history?id=' + id, { method: 'DELETE' }).then(r => r.json()));
}

function clearHistory() {
  if (confirm('Remove all entries from the print history? The files stay.')) removeHistory('all');
}

async function printAgain(path) {
  if (!fileList.some(f => f.path === path)) await loadFiles();
  const i = fileList.findIndex(f => f.path === path);
  if (i < 0) { toast('The file is no longer on the printer'); return; }
  openPrintDialog(i);
}

const gb = b => b >= 1073741824 ? (b / 1073741824).toFixed(1) + ' GB' : Math.round(b / 1048576) + ' MB';

function renderStorage(s) {
  if (!s || !s.total) { $('storageLine').textContent = ''; $('storageFacts').innerHTML = ''; return; }
  const used = 1 - s.free / s.total;
  $('storageLine').textContent = `${gb(s.free)} free of ${gb(s.total)}`;
  $('storageFill').style.width = Math.round(used * 100) + '%';
  $('storageFacts').innerHTML = factHTML([['Free', gb(s.free)], [`${s.gcode_files} print files`, gb(s.gcode)], [`${s.timelapse_files ? Math.ceil(s.timelapse_files / 2) : 0} timelapses`, gb(s.timelapse)], ['3D previews', gb(s.previews)]]);
}

async function loadStorage() { renderStorage(await apiGet('/opens1/storage').catch(() => null)); }

async function clearPreviews() {
  if (!confirm('Delete the prepared 3D previews? The newest ones are made again when the printer is idle.')) return;
  renderStorage(await apiPost('/opens1/storage/clear-previews'));
  toast('Previews cleared');
}

// ---------------------------------------------------------------------------
// Timelapse player. Browsers cannot play this kind of AVI, but it is only a row of JPEG
// pictures: read them out of the file while it downloads and show them on a canvas.
// ---------------------------------------------------------------------------

const timelapseName = n => n.replace(/^(tl|snap)_\d{8}_\d{6}_?/, '').replace(/\.avi$/, '').replace(/_+/g, ' ').trim() || 'Test clip';

class AviReader {
  constructor() { this.buf = new Uint8Array(0); this.pos = 224; this.base = 0; this.frames = []; this.fps = 24; }
  // Takes the next piece of the file and cuts out every picture that is complete.
  push(chunk) {
    const b = new Uint8Array(this.buf.length + chunk.length);
    b.set(this.buf); b.set(chunk, this.buf.length);
    const v = new DataView(b.buffer);
    if (this.base === 0 && b.length >= 224) { const us = v.getUint32(32, true); if (us) this.fps = Math.round(1e6 / us); }
    let p = this.pos - this.base;
    while (p + 8 <= b.length && b[p] === 0x30 && b[p + 1] === 0x30 && b[p + 2] === 0x64 && b[p + 3] === 0x63) {
      const size = v.getUint32(p + 4, true);
      if (p + 8 + size > b.length) break;
      this.frames.push(b.slice(p + 8, p + 8 + size));
      p += 8 + size + size % 2;
    }
    this.pos = this.base + p;
    const cut = Math.min(p, b.length);
    this.buf = b.slice(cut);
    this.base += cut;
  }
}

let timelapses = [];
let player = null;

async function openPlayer(index) {
  const f = timelapses[index], me = player = { avi: new AviReader(), at: 0, playing: true, abort: new AbortController(), loaded: false };
  $('playerSave').href = f.url;
  $('playerPos').value = 0;
  $('playerPlay').textContent = 'Pause';
  $('playerOut').textContent = 'Loading';
  $('playerDialog').showModal();
  playLoop(me);
  try {
    const reader = (await fetch(f.url + '?play=1', { signal: me.abort.signal })).body.getReader();
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      me.avi.push(value);
      $('playerPos').max = Math.max(0, me.avi.frames.length - 1);
    }
    me.loaded = true;
    if (!me.avi.frames.length) $('playerOut').textContent = 'This recording is empty';
  } catch (e) {
    if (player === me) $('playerOut').textContent = 'The video could not be loaded';
  }
}

async function playLoop(me) {
  const canvas = $('playerCanvas'), ctx = canvas.getContext('2d');
  let shown = -1;
  while (player === me) {
    const start = performance.now(), n = me.avi.frames.length;
    if (me.at < n && me.at !== shown) {
      const pic = await createImageBitmap(new Blob([me.avi.frames[me.at]], { type: 'image/jpeg' })).catch(() => null);
      if (player !== me) return;
      if (pic) {
        if (canvas.width !== pic.width) { canvas.width = pic.width; canvas.height = pic.height; }
        ctx.drawImage(pic, 0, 0);
        pic.close();
      }
      shown = me.at;
      $('playerPos').value = shown;
      $('playerOut').textContent = `${shown + 1} / ${n}`;
    }
    if (me.playing && me.at === shown && shown >= 0) {
      if (me.at + 1 < me.avi.frames.length) me.at++;
      else if (me.loaded) { me.playing = false; $('playerPlay').textContent = 'Play'; }
    }
    await new Promise(r => setTimeout(r, Math.max(8, 1000 / me.avi.fps - (performance.now() - start))));
  }
}

function togglePlayer() {
  if (!player) return;
  player.playing = !player.playing;
  if (player.playing && player.at >= player.avi.frames.length - 1) player.at = 0;
  $('playerPlay').textContent = player.playing ? 'Pause' : 'Play';
}

function seekPlayer(v) {
  if (!player) return;
  player.playing = false;
  player.at = Number(v);
  $('playerPlay').textContent = 'Play';
}

function stopPlayer() {
  if (player) player.abort.abort();
  player = null;
}

// ---------------------------------------------------------------------------
// Start
// ---------------------------------------------------------------------------

loadTimelapses();
pollState();
setInterval(() => { if (!document.hidden) pollState(); }, 1500);
document.addEventListener('visibilitychange', () => { if (!document.hidden) pollState(); });
