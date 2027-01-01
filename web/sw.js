// Lets a phone keep the page as an app. Nothing is stored: the page always comes from the printer.
self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', e => e.waitUntil(self.clients.claim()));
self.addEventListener('fetch', e => {
  if (e.request.mode !== 'navigate') return;
  e.respondWith(fetch(e.request).catch(() => new Response(
    '<!DOCTYPE html><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Open S1</title><body style="background:#17181a;color:#eee;font:18px system-ui;display:grid;place-items:center;height:90vh;text-align:center"><div><p>The printer does not answer.</p><p><a style="color:#ff8a1f" href="/">Try again</a></p></div>',
    { headers: { 'Content-Type': 'text/html; charset=utf-8' } })));
});
