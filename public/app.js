'use strict';
const el = id => document.getElementById(id);
const all = selector => document.querySelectorAll(selector);
const install = el('install');
const guide = el('guide');
const installedBadge = el('installed');
const appMode = matchMedia('(display-mode: standalone), (display-mode: minimal-ui), (display-mode: window-controls-overlay)');
const inApp = () => appMode.matches || navigator.standalone === true;
const manifestUrl = document.querySelector('link[rel="manifest"]').href;
const appId = new URL('/', location.href).href;
let promptEvent;
let confirmation = null;
let prompting = false;
let waiting;
let query = 0;
// Keep the manual guide available even if the browser never answers.
const initialFallback = setTimeout(displayInstall, 1500);

function displayInstall() {
  clearTimeout(initialFallback);
  const installed = inApp() || confirmation !== null;
  installedBadge.hidden = !installed;
  install.hidden = installed;
  install.disabled = prompting || Boolean(waiting);
  install.querySelector('span').textContent = waiting ? '確認中…' : 'インストール';
  if (installed && guide.open) guide.close();
}

function matchesThisApp(app) {
  if (app?.platform !== 'webapp' || !(app.id || app.url)) return false;
  try {
    return (!app.id || new URL(app.id, location.href).href === appId) &&
      (!app.url || new URL(app.url, location.href).href === manifestUrl);
  } catch {
    return false;
  }
}

function confirmedInstall(source) {
  // A prompt or focus query may still be pending when the browser confirms.
  ++query;
  confirmation = source;
  clearTimeout(waiting);
  waiting = undefined;
  promptEvent = undefined;
  displayInstall();
}

async function checkInstall() {
  const request = ++query;
  if (inApp() || typeof navigator.getInstalledRelatedApps !== 'function') {
    displayInstall();
    return;
  }
  try {
    const apps = await navigator.getInstalledRelatedApps();
    if (request !== query) return;
    if (apps.some(matchesThisApp)) return confirmedInstall('lookup');
    // An empty result can also mean this browser does not yet support PWA
    // lookups. Only revoke an earlier positive lookup, not appinstalled.
    if (confirmation === 'lookup') confirmation = null;
  } catch {
    // A blocked or unsupported lookup is inconclusive. Never infer from storage.
  }
  if (request === query) displayInstall();
}

window.addEventListener('beforeinstallprompt', event => {
  event.preventDefault();
  promptEvent = event;
  if (confirmation === 'event') confirmation = null;
  checkInstall();
});
window.addEventListener('appinstalled', () => {
  confirmedInstall('event');
  checkInstall();
});
window.addEventListener('focus', checkInstall);
if (appMode.addEventListener) appMode.addEventListener('change', checkInstall);
else appMode.addListener(checkInstall);

function showGuide() {
  const apple = /iPhone|iPad|iPod/.test(navigator.userAgent) ||
    (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
  let text;
  if (apple) {
    text = 'Safari でこのページを開き、共有メニューで「ホーム画面に追加」を選びます。「Web アプリとして開く」が表示されたらオンにして「追加」をタップしてください。';
  } else if (/Android/.test(navigator.userAgent)) {
    text = 'Chrome のメニューから「ホーム画面に追加」を開き、「インストール」を選んでください。';
  } else if (/Macintosh/.test(navigator.userAgent) && /Safari/.test(navigator.userAgent) && !/Chrome|Chromium|Edg/.test(navigator.userAgent)) {
    text = 'Safari の「ファイル」メニューから「Dock に追加」を選びます。項目がない場合は、Chrome または Edge でお試しください。';
  } else {
    text = 'Chrome または Edge のアドレスバーやメニューから、このサイトのインストールを選んでください。項目がない場合は、すでにインストール済みか、この環境で利用できない可能性があります。';
  }
  el('instructions').textContent = text;
  guide.showModal();
}
install.addEventListener('click', async () => {
  if (!promptEvent) return showGuide();
  const pending = promptEvent;
  promptEvent = undefined;
  prompting = true;
  displayInstall();
  try {
    await pending.prompt();
    const choice = await pending.userChoice;
    if (choice.outcome === 'accepted' && !confirmation && !inApp()) {
      // Acceptance alone is not confirmation. Allow time for appinstalled.
      waiting = setTimeout(() => {
        waiting = undefined;
        displayInstall();
        checkInstall();
      }, 10000);
      checkInstall();
    }
  } catch {
    if (!inApp() && !confirmation) showGuide();
  } finally {
    prompting = false;
    displayInstall();
  }
});
if ('serviceWorker' in navigator) {
  navigator.serviceWorker.register('/sw.js', {updateViaCache:'none'}).catch(() => {
    // Keep status and manual installation help available without a worker.
  });
}

const labels = {
  ok: ['正常', 'good', ''],
  running: ['実行中', 'warn', 'バックアップを実行しています。保存量と最終成功日時は検証済みの前回分です。'],
  failed: ['失敗', 'bad', '直近の処理が失敗しました。保存済みの情報は最後に復元検証を通過した分です。'],
  paused: ['停止中', 'warn', '定期バックアップのタイマーが停止しています。'],
  overdue: ['遅延', 'warn', '前回の予定時刻を過ぎても、新しいバックアップを確認できません。'],
  unverified: ['要確認', 'bad', '保存ファイルの整合性を確認できません。'],
  unknown: ['確認不可', 'warn', '現在のバックアップ状況を確認できません。']
};
const health = {up:['稼働中','good'], down:['停止中','bad'], unknown:['確認不可','warn']};
const filenameDate = str => str.slice(5).replace('-', '/');
const size = bytes => (bytes / 1048576).toFixed(2);
const pad = n => String(n).padStart(2,'0');
let zone = 'UTC';
let data = null;
let chosen;
let busy = false;
try { if (localStorage.getItem('mnemosyne-zone') === 'JST') zone = 'JST'; } catch {}

function fields(value) {
  const date = new Date(Date.parse(value) + (zone === 'JST' ? 9*3600000 : 0));
  return [date.getUTCFullYear(), pad(1 + date.getUTCMonth()) + '/' + pad(date.getUTCDate()),
    pad(date.getUTCHours()) + ':' + pad(date.getUTCMinutes()), pad(date.getUTCSeconds())];
}

function showTime(id, time) {
  const node = el(id);
  if (!time) {
    node.textContent = '—';
    node.removeAttribute('datetime');
    node.removeAttribute('title');
    return;
  }
  const [year, date, hm, ss] = fields(time);
  node.dateTime = time;
  const span = document.createElement('span');
  span.textContent = date + ' ';
  node.replaceChildren(span, hm);
  node.title = year + '/' + date + ' ' + hm + ':' + ss + ' ' + zone;
}

function showTimes() {
  all('[data-zone]').forEach(b => b.setAttribute('aria-pressed', String(b.dataset.zone === zone)));
  showTime('last', data?.backup?.completed);
  showTime('next', data?.next);
  el('schedule').textContent = data?.next ? '毎日 ' + fields(data.next)[2] + ' ' + zone : '次回予定なし';
  if (data?.asOf) {
    const [year, date, hm, ss] = fields(data.asOf);
    el('asof').textContent = '確認時刻　' + year + '/' + date + ' ' + hm + ':' + ss + ' ' + zone;
  }
}
all('[data-zone]').forEach(b => b.addEventListener('click', () => {
  zone = b.dataset.zone;
  try { localStorage.setItem('mnemosyne-zone', zone); } catch {}
  showTimes();
}));

function badge(id, [name, kind]) {
  el(id).textContent = name;
  el(id).dataset.kind = kind;
}

function chooseDay(item) {
  chosen = item.date;
  el('selected').textContent = filenameDate(item.date) + '  ·  ' + size(item.bytes) + ' MiB';
  all('#chart button').forEach(b => b.setAttribute('aria-pressed', String(b.dataset.day === chosen)));
}

function chart(days) {
  const node = el('chart');
  const prior = document.activeElement?.dataset.day;
  const previousLatest = node.lastElementChild?.dataset.day;
  node.replaceChildren();
  el('selected').textContent = '—';
  if (!days?.length) return;
  const max = Math.max(...days.map(d => d.bytes));
  const ns = 'http://www.w3.org/2000/svg';
  for (const day of days) {
    const button = document.createElement('button');
    button.type = 'button';
    button.dataset.day = day.date;
    button.setAttribute('aria-label', day.date + ' UTC　' + size(day.bytes) + ' MiB');
    const svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('aria-hidden','true');
    const bar = document.createElementNS(ns, 'rect');
    const pct = 100 * day.bytes / max;
    for (const [key, value] of Object.entries({width:'100%',height:pct+'%',y:(100-pct)+'%',rx:4})) {
      bar.setAttribute(key, value);
    }
    svg.append(bar);
    button.append(svg, filenameDate(day.date));
    button.addEventListener('click', () => chooseDay(day));
    node.append(button);
    if (prior === day.date) button.focus({preventScroll:true});
  }
  const latest = days[days.length-1];
  chooseDay((chosen !== previousLatest && days.find(d => d.date === chosen)) || latest);
}

function draw(value, problem = '') {
  data = value;
  const state = labels[data?.state] || labels.unknown;
  badge('service', health[data?.service] || health.unknown);
  badge('state', state);
  const note = problem || state[2];
  el('notice').textContent = note;
  el('notice').hidden = !note;
  showTimes();
  if (!data) {
    el('asof').textContent = '確認時刻を取得できません';
    el('schedule').textContent = '確認できません';
  }
  const backup = data?.backup;
  el('tested').dataset.ok = Boolean(backup);
  el('tested').querySelector('span').textContent = backup ? '復元検証済み' : '検証結果なし';
  el('body-days').textContent = backup ? backup.days.length + ' 日分' : '—';
  all('.recent').forEach(item => item.textContent = backup ? '最新 1 回' : '—');
  const total = backup ? Object.values(backup.sizes).reduce((a,b) => a + b, 0) : 0;
  el('total').textContent = total ? size(total) : '—';
  let x = 0;
  for (const type of ['body','vectors','sqlite']) {
    const count = backup?.sizes[type] || 0;
    el(type).textContent = count ? size(count) : '—';
    const width = total ? 100 * count / total : 0;
    const part = document.querySelector('#storage .' + type);
    part.setAttribute('x', x);
    part.setAttribute('width', width);
    x += width;
  }
  chart(backup?.days);
  el('chart-note').textContent = backup ? 'バーを選ぶと日別の圧縮容量を表示します（UTC）。' : '履歴を表示できません。';
}

const offline = 'オフラインです。再接続すると最新の状態を取得します。';
async function refresh() {
  checkInstall();
  if (!navigator.onLine) return draw(null, offline);
  if (busy) return;
  busy = true;
  el('refresh').disabled = true;
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), 8000);
  try {
    const res = await fetch('/status.json', {cache:'no-store',credentials:'omit',signal:controller.signal});
    if (!res.ok) throw new Error('Unavailable');
    const payload = await res.json();
    if (!payload.asOf || !Object.hasOwn(labels, payload.state) || !Object.hasOwn(health, payload.service)) {
      throw new Error('Invalid summary');
    }
    if (navigator.onLine) draw(payload);
    else draw(null, offline);
  } catch {
    draw(null, navigator.onLine ? '最新の状態を取得できません。しばらくしてから更新してください。' : offline);
  } finally {
    clearTimeout(timeout);
    busy = false;
    el('refresh').disabled = false;
  }
}
el('refresh').addEventListener('click', refresh);
window.addEventListener('offline', () => draw(null, offline));
window.addEventListener('online', refresh);
window.addEventListener('pageshow', e => { if (e.persisted) refresh(); });
document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
setInterval(() => { if (!document.hidden) refresh(); }, 60000);
refresh();
