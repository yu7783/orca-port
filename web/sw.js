// 画面の部品だけを保存する。状態やAPIの応答は保存しない。
// 通信できる時は必ず新しい物を使うので、更新後に古い画面は残らない。
const CACHE = 'orca-shell-v2';
const SHELL = ['./', 'index.html', 'app.css', 'tokens.css', 'app.js', 'i18n.js', 'ui.js', 'store.js', 'queue.js', 'models.js', 'setup.js', 'history.js',
  'settings.js', 'devices.js', 'phone.js', 'compare.js', 'manifest.json', 'icon.svg', 'icon-192.png', 'badge-96.png'];
const PATHS = new Set(SHELL.map((p) => new URL(p, self.location).pathname));

self.addEventListener('install', (e) => {
  e.waitUntil(caches.open(CACHE).then((c) => c.addAll(SHELL.map((p) => new Request(p, { cache: 'reload' })))).then(() => self.skipWaiting()));
});

self.addEventListener('activate', (e) => {
  e.waitUntil(caches.keys()
    .then((keys) => Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k))))
    .then(() => self.clients.claim()));
});

self.addEventListener('fetch', (e) => {
  const url = new URL(e.request.url);
  if (e.request.method !== 'GET' || url.origin !== self.location.origin || url.search || !PATHS.has(url.pathname)) return;
  e.respondWith((async () => {
    const cache = await caches.open(CACHE);
    try {
      const res = await fetch(url.href, { cache: 'no-cache', credentials: 'same-origin' });
      if (res.ok && !res.redirected) await cache.put(url.href, res.clone());
      return res;
    } catch (err) {
      const saved = await cache.match(url.href);
      if (saved) return saved;
      throw err;
    }
  })());
});

self.addEventListener('push', (e) => {
  let m = {};
  try { m = e.data.json(); } catch { /* 本文が読めなくても知らせる */ }
  // 本文は件数と、利用者が許した場合の束の名前だけ(サーバー側で作る)
  e.waitUntil(self.registration.showNotification(String(m.title || 'Orca Port'), {
    body: String(m.body || ''),
    icon: 'icon-192.png',
    badge: 'badge-96.png',
    tag: (m.kinds || []).join(',') || 'orca',
    renotify: true,
  }));
});

self.addEventListener('notificationclick', (e) => {
  e.notification.close();
  e.waitUntil(self.clients.matchAll({ type: 'window' }).then((list) => (list.length ? list[0].focus() : self.clients.openWindow('./'))));
});
