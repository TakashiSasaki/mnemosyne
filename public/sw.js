'use strict';
// Deployment substitutes the Git revision. Only the exact, public app shell is eligible.
const prefix = 'mnemosyne-public-shell-';
const cacheName = prefix + '__SITE_REVISION__';
const shell = new Set([
  '/', '/site.css', '/thread.svg', '/app.js', '/manifest.webmanifest', '/favicon.svg',
  '/favicon.ico', '/apple-touch-icon.png', '/icons/any-192.png', '/icons/any-512.png',
  '/icons/maskable-192.png', '/icons/maskable-512.png'
]);

self.addEventListener('install', event => event.waitUntil((async () => {
  const cache = await caches.open(cacheName);
  await cache.addAll([...shell].map(path => new Request(path, {cache:'reload',credentials:'omit'})));
  await self.skipWaiting();
})()));

self.addEventListener('activate', event => event.waitUntil((async () => {
  const keys = await caches.keys();
  await Promise.all(keys.filter(k => k.startsWith(prefix) && k !== cacheName).map(k => caches.delete(k)));
  await self.clients.claim();
})()));

self.addEventListener('fetch', event => {
  const req = event.request;
  if (req.method !== 'GET' || req.headers.has('Authorization') || req.headers.has('Range')) return;
  const url = new URL(req.url);
  if (url.origin !== self.location.origin || url.search || !shell.has(url.pathname)) return;
  event.respondWith(fetch(req).catch(async () => {
    const cache = await caches.open(cacheName);
    return (await cache.match(url.pathname)) || Response.error();
  }));
});
