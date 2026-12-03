// nogt service worker: notifications only (no offline caching). A push carries
// {title, body, url, tag}; tapping the notification opens that session.
self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', e => e.waitUntil(self.clients.claim()));

self.addEventListener('push', e => {
  let d = {};
  try { d = e.data ? e.data.json() : {}; } catch (_) { d = { body: e.data && e.data.text() }; }
  e.waitUntil(self.registration.showNotification(d.title || 'nogt', {
    body: d.body || '',
    tag: d.tag || undefined,
    renotify: !!d.tag,
    icon: '/icons/any-192.png',
    badge: '/icons/badge-96.png',   // Android uses only its shape
    data: { url: d.url || '/' },
  }));
});

// Tapping a notification: an open nogt window is told which session to show (navigate() only
// works on windows this worker controls, so a message is what always works); otherwise a new
// window opens on it.
self.addEventListener('notificationclick', e => {
  e.notification.close();
  const url = (e.notification.data && e.notification.data.url) || '/';
  e.waitUntil(self.clients.matchAll({ type: 'window', includeUncontrolled: true }).then(ws => {
    // A window at / is asked to show the session: the sessions page answers and does, keeping
    // its drafts. The login page (also at /) can't answer, so after a moment it's navigated
    // there instead. With no window at /, a new one opens.
    const w = ws.find(c => 'focus' in c && new URL(c.url).pathname === '/');
    if (!w) return self.clients.openWindow(url);
    // Focus first, while the tap still allows it (and so a page frozen in the background wakes
    // up to answer); then ask; navigate only when there's no answer.
    return w.focus().then(() => new Promise(done => {
      const ch = new MessageChannel();
      ch.port1.onmessage = () => done(true);
      w.postMessage({ open: url }, [ch.port2]);
      setTimeout(() => done(false), 1000);
    })).then(ok => ok || w.navigate(url).catch(() => {}), () => self.clients.openWindow(url));   // a new window only if focusing failed
  }));
});

// The push service renewed this device's subscription: tell the hub, so alerts keep arriving.
self.addEventListener('pushsubscriptionchange', e => {
  const post = (path, body) => fetch(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  e.waitUntil((async () => {
    const old = e.oldSubscription;
    const sub = e.newSubscription || (old && await self.registration.pushManager.subscribe(old.options));
    if (!sub) return;
    // The hub keeps the device's name from the subscription this one replaces, and drops that one.
    await post('/api/push/subscribe', { subscription: sub.toJSON(), replaces: old ? old.endpoint : '' });
  })());
});
