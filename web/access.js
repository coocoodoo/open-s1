// The password of the web page, and the backup in one file.

// Every answer comes through here: when the printer asks for its password, the page asks the user.
const plainFetch = window.fetch.bind(window);
window.fetch = async (...args) => {
  const r = await plainFetch(...args);
  if (r.status === 401 && r.headers.get('X-OpenS1-Password')) askLogin();
  return r;
};

function askLogin() {
  const d = document.getElementById('loginDialog');
  if (!d || d.open) return;
  d.showModal();
  document.getElementById('loginPass').focus();
}

async function login(ev) {
  ev.preventDefault();
  const note = document.getElementById('loginNote'), field = document.getElementById('loginPass');
  note.textContent = 'Checking';
  const r = await apiPost('/opens1/auth/login', { password: field.value });
  if (r.error) { note.textContent = r.error.message; field.select(); return; }
  location.reload(); // everything that was refused is asked for again
}

async function loadAccess() {
  const a = await apiGet('/opens1/auth').catch(() => null);
  if (!a) return;
  if (a.password && !a.in) { askLogin(); return; }
  document.getElementById('accessTag').textContent = a.password ? 'On' : 'Off';
  document.getElementById('accessOldRow').hidden = !a.password;
  document.getElementById('accessOffBtn').hidden = !a.password;
  document.getElementById('accessLogout').hidden = !a.password;
  document.getElementById('accessKeyRow').hidden = !a.key;
  document.getElementById('accessKey').textContent = a.key || '';
  document.getElementById('accessSet').textContent = a.password ? 'Change the password' : 'Set the password';
}

async function setAccess(off) {
  const old = document.getElementById('accessOld'), a = document.getElementById('accessNew'), b = document.getElementById('accessAgain');
  if (!off && a.value !== b.value) { toast('The two new passwords are not the same'); return; }
  if (!off && !a.value) { toast('Type the new password twice'); return; }
  if (off && !confirm('Take the password away? Everybody on your network can use the printer then.')) return;
  const r = await apiPost('/opens1/auth/password', { old: old.value, new: off ? '' : a.value });
  if (r.error) { toast(r.error.message); return; }
  old.value = a.value = b.value = '';
  toast(off ? 'The password is gone' : 'The password is set');
  loadAccess();
}

async function logout() {
  await apiPost('/opens1/auth/logout', {});
  location.reload();
}

function saveBackup() {
  const day = new Date(), two = n => String(n).padStart(2, '0');
  const a = document.createElement('a');
  a.href = '/opens1/backup';
  a.download = `open-s1-backup-${day.getFullYear()}-${two(day.getMonth() + 1)}-${two(day.getDate())}.json`;
  document.body.append(a);
  a.click();
  a.remove();
}

async function restoreBackup(input) {
  const f = input.files[0];
  input.value = '';
  if (!f) return;
  const send = async url => plainFetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: f })
    .then(r => r.json()).catch(() => ({ error: { message: 'The printer did not answer. Check that it is on and try again.' } }));
  const c = await send('/opens1/backup?check=1');
  if (c.error) { toast(c.error.message); return; }
  if (!confirm(`This backup holds ${c.contents.join(', ')}.\n\nPut it back? It replaces what the printer has now.`)) return;
  const r = await send('/opens1/backup');
  toast(r.error ? r.error.message : 'The backup is back on the printer');
  if (!r.error) setTimeout(() => location.reload(), 1200);
}

loadAccess();
