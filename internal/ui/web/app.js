'use strict';

// ---------------------------------------------------------------- helpers

const $ = (s) => document.querySelector(s);

function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
      else if (k === 'value') el.value = v;
      else if (k === 'checked') el.checked = !!v;
      else el.setAttribute(k, v === true ? '' : v);
    }
  }
  for (const c of children.flat(Infinity)) {
    if (c === undefined || c === null || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

function icon(name, cls) {
  const ns = 'http://www.w3.org/2000/svg';
  const s = document.createElementNS(ns, 'svg');
  if (cls) s.setAttribute('class', cls);
  const u = document.createElementNS(ns, 'use');
  u.setAttribute('href', '#i-' + name);
  s.append(u);
  return s;
}

function fmtBytes(n) {
  if (!n) return '0 Б';
  const u = ['Б', 'КБ', 'МБ', 'ГБ', 'ТБ'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i ? n.toFixed(1) : n) + ' ' + u[i];
}

function fmtTime(ms) {
  const d = new Date(ms);
  return d.toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' });
}

function ago(sec) {
  if (!sec) return 'никогда';
  const s = Math.max(0, Math.round(Date.now() / 1000 - sec));
  if (s < 60) return s + ' с назад';
  if (s < 3600) return Math.round(s / 60) + ' мин назад';
  return Math.round(s / 3600) + ' ч назад';
}

async function copy(text, what) {
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    const ta = h('textarea', { style: 'position:fixed;opacity:0' });
    ta.value = text;
    document.body.append(ta);
    ta.select();
    document.execCommand('copy');
    ta.remove();
  }
  toast((what || 'Текст') + ' скопирован', 'ok');
}

function toast(text, kind) {
  const t = h('div', { class: 'toast ' + (kind || '') }, text);
  $('#toasts').append(t);
  setTimeout(() => t.remove(), kind === 'err' ? 7000 : 3500);
}

function download(name, text) {
  const a = h('a', { href: URL.createObjectURL(new Blob([text], { type: 'text/plain' })), download: name });
  document.body.append(a);
  a.click();
  setTimeout(() => { URL.revokeObjectURL(a.href); a.remove(); }, 1000);
}

// ------------------------------------------------------------------ state

// One page, three kinds of windows: the compact main window (?view absent),
// a chat window per network (?view=chat&net=ID) and the settings window
// (?view=settings[&net=ID]).
const params = new URLSearchParams(location.search);
const VIEW = params.get('view') || 'main';

const S = {
  st: null,
  info: {},
  net: params.get('net') || '',
  closed: JSON.parse(localStorage.getItem('beamwg.closed') || '{}'),
  unread: JSON.parse(localStorage.getItem('beamwg.unread') || '{}'),
  chat: {},
  chatLoaded: {},
  chatTo: {},
  settingsTab: params.get('net') ? 'net' : 'app',
  seen: new Set(),
  down: false,
};

const STATE = {
  starting: 'Запуск…',
  joining: 'Подключение к создателю сети…',
  waiting_approval: 'Ждём одобрения создателя',
  connecting: 'Соединение…',
  online: 'В сети',
  error: 'Ошибка',
  stopped: 'Отключена',
};

const NAT = {
  open: 'без NAT (белый IP)',
  cone: 'конусный — P2P работает',
  symmetric: 'симметричный — P2P маловероятен, трафик пойдёт через создателя',
  unknown: 'не определён',
};

async function api(method, path, body) {
  // A request that never completes must not hold one of the browser's few
  // connections to this page forever.
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), 20000);
  const opt = { method, headers: {}, signal: ctl.signal };
  if (body !== undefined) {
    opt.headers['Content-Type'] = 'application/json';
    opt.body = JSON.stringify(body);
  }
  let r;
  try { r = await fetch(path, opt); } catch (e) {
    throw new Error(e.name === 'AbortError' ? 'Служба BeamWG не отвечает' : e.message);
  } finally { clearTimeout(timer); }
  let data = null;
  try { data = await r.json(); } catch { /* empty body */ }
  if (!r.ok) {
    if (data && data.service_down) setDown(true);
    throw new Error((data && data.error) || ('HTTP ' + r.status));
  }
  return data;
}

function setDown(down) {
  if (S.down === down) return;
  S.down = down;
  $('#serviceDown').classList.toggle('hidden', !down);
  $('#startServiceBtn').classList.toggle('hidden', !S.info.can_start);
  if (!S.info.can_start) {
    $('#serviceDownText').textContent = 'Фоновая служба недоступна. Запустите её: sudo beamwg daemon (Linux) или «Службы» → BeamWG (Windows).';
  }
}

function nets() { return (S.st && S.st.networks) || []; }
function netById(id) { return nets().find((n) => n.id === id) || null; }

let refreshing = null;
function refresh() {
  if (!refreshing) {
    refreshing = (async () => {
      try {
        S.st = await api('GET', '/api/state');
        setDown(false);
        render();
      } catch (e) {
        if (!S.down) console.warn(e);
      } finally {
        refreshing = null;
      }
    })();
  }
  return refreshing;
}

function upsertNetwork(st) {
  if (!S.st) return;
  const list = S.st.networks || (S.st.networks = []);
  const i = list.findIndex((n) => n.id === st.id);
  if (i >= 0) list[i] = st; else list.push(st);
}

function saveUnread() { localStorage.setItem('beamwg.unread', JSON.stringify(S.unread)); }

// openWindow shows the chat or settings window: a native window in the
// application, a popup in the browser.
async function openWindow(view, net) {
  if (S.info.windows) {
    try { await api('POST', '/ui/window', { view, net: net || '' }); return; } catch (e) { toast(e.message, 'err'); }
  }
  const q = new URLSearchParams({ view });
  if (net) q.set('net', net);
  const size = view === 'chat' ? 'width=440,height=600' : 'width=520,height=640';
  const w = window.open('/?' + q, 'beamwg-' + view + (net || ''), size);
  if (w) w.focus();
}

function openChat(n) {
  S.unread[n.id] = 0;
  saveUnread();
  render();
  openWindow('chat', n.id);
}

// ----------------------------------------------------------------- events

let es = null;
function connectEvents() {
  if (es) es.close();
  es = new EventSource('/api/events');
  es.addEventListener('network', (e) => { upsertNetwork(JSON.parse(e.data)); render(); });
  es.addEventListener('chat', (e) => { const ev = JSON.parse(e.data); addChat(ev.network, ev.data); });
  es.addEventListener('join_request', (e) => {
    const ev = JSON.parse(e.data);
    if (VIEW === 'main') toast(`«${ev.data.name}» просит доступ к сети`, 'ok');
    refresh();
  });
  es.addEventListener('state', refresh);
  es.addEventListener('removed', refresh);
  es.onerror = () => {
    es.close();
    es = null;
    setTimeout(connectEvents, 3000);
    refresh();
  };
}

function addChat(id, m) {
  if (VIEW === 'main') {
    // The chat has its own window; the main window only counts news.
    if (!m.mine && !S.seen.has(m.id)) {
      S.seen.add(m.id);
      S.unread[id] = (S.unread[id] || 0) + 1;
      saveUnread();
      render();
    }
    return;
  }
  if (VIEW !== 'chat' || id !== S.net) return;
  const list = S.chat[id] || (S.chat[id] = []);
  const i = list.findIndex((x) => x.id === m.id);
  if (i >= 0) list[i] = m; else list.push(m);
  if (list.length > 300) list.splice(0, list.length - 300);
  renderChatLog(false);
  markRead();
}

// markRead clears the unread counter shown in the main window while the
// chat window is in front.
function markRead() {
  if (VIEW === 'chat' && document.hasFocus() && S.unread[S.net]) {
    S.unread[S.net] = 0;
    saveUnread();
  }
}

async function loadChat(id) {
  if (S.chatLoaded[id]) return;
  S.chatLoaded[id] = true;
  try {
    const r = await api('GET', `/api/networks/${id}/chat`);
    const history = r.messages || [];
    const seen = new Set(history.map((m) => m.id));
    S.chat[id] = history.concat((S.chat[id] || []).filter((m) => !seen.has(m.id)));
    renderChatLog(true);
  } catch { S.chatLoaded[id] = false; }
}

// ------------------------------------------------------------ small parts

function dot(state) { return h('span', { class: 'dot ' + state, title: STATE[state] || state }); }

function memberIcon(m) { return icon(m.kind === 'phone' ? 'phone' : 'pc'); }

function pathLabel(n, m) {
  if (m.self) return 'это вы';
  if (!m.online) return 'не в сети';
  if (n.role === 'hub' || m.hub) return m.kind === 'phone' ? 'подключён к вам' : 'подключён';
  if (m.kind === 'phone') return 'через создателя сети';
  return m.path === 'direct' ? 'напрямую (P2P)' : 'через создателя сети';
}

function pathBadge(n, m) {
  if (m.self || !m.online) return null;
  if (n.role !== 'hub' && !m.hub && m.kind !== 'phone') {
    return m.path === 'direct'
      ? h('span', { class: 'badge p2p', title: 'Прямой туннель между компьютерами' }, 'P2P')
      : h('span', { class: 'badge relay', title: 'Трафик идёт через компьютер создателя сети' }, 'хаб');
  }
  return null;
}

// ------------------------------------------------------------ main window

// Status updates arrive several times a second while traffic flows.
// Rebuilding the page for each of them made clicks get lost (the button
// was replaced between mouse down and mouse up), so renders are coalesced,
// skipped when nothing visible changed, and held while a mouse button is
// pressed or a menu is open.
let renderTimer = null;
let lastRender = 0;
let pointerDown = false;
let lastSig = '';
document.addEventListener('pointerdown', () => { pointerDown = true; }, true);
document.addEventListener('pointerup', () => { pointerDown = false; if (renderTimer === null) render(); }, true);
document.addEventListener('pointercancel', () => { pointerDown = false; }, true);

function render() {
  if (renderTimer !== null) return;
  const wait = Math.max(0, 400 - (Date.now() - lastRender));
  renderTimer = setTimeout(() => {
    renderTimer = null;
    if (pointerDown || document.querySelector('.menu')) { renderTimer = setTimeout(() => { renderTimer = null; render(); }, 300); return; }
    lastRender = Date.now();
    renderNow();
  }, wait);
}

function renderNow() {
  if (!S.st) return;
  const sig = JSON.stringify([S.st, S.unread, S.closed, S.settingsTab, S.net, VIEW === 'chat' ? (S.chat[S.net] || []).length : 0]);
  if (sig === lastSig && $('#app').firstChild) return;
  lastSig = sig;
  if (VIEW === 'chat') renderChatWindow();
  else if (VIEW === 'settings') renderSettingsWindow();
  else renderMainWindow();
}

function renderMainWindow() {
  const app = $('#app');
  if (!app.querySelector('.topbar')) {
    app.textContent = '';
    app.append(
      h('header', { class: 'topbar' },
        h('img', { src: 'icon-192.png', alt: '', class: 'logo' }),
        h('button', { class: 'profile grow', id: 'profileBtn', title: 'Имя этого компьютера в сетях', onclick: profileDialog },
          icon('user'), h('span', { id: 'profileName', class: 'ellipsis' })),
        h('button', { class: 'icon-btn', title: 'Настройки', onclick: () => openWindow('settings') }, icon('gear'))),
      h('div', { class: 'toolbar' },
        h('button', { class: 'btn primary', onclick: createDialog }, icon('plus'), 'Создать сеть'),
        h('button', { class: 'btn', onclick: () => joinDialog('') }, icon('link'), 'Присоединиться')),
      h('div', { class: 'net-list', id: 'netList' }));
  }
  $('#profileName').textContent = S.st.settings.profile;
  const box = $('#netList');
  const scroll = box.scrollTop;
  box.textContent = '';
  const list = nets();
  if (!list.length) {
    box.append(h('div', { class: 'empty' },
      h('img', { src: 'icon-192.png', class: 'big-logo', alt: '' }),
      h('h3', null, 'Сетей пока нет'),
      h('p', null, 'Создайте виртуальную локальную сеть или присоединитесь к сети друга по ссылке-приглашению. Телефоны подключаются по QR-коду через приложение AmneziaWG.')));
    return;
  }
  for (const n of list) box.append(netCard(n));
  box.scrollTop = scroll;
}

function netCard(n) {
  const hub = n.role === 'hub';
  const open = !S.closed[n.id];
  const online = n.members.filter((m) => m.online || m.self).length;
  const toggle = () => {
    S.closed[n.id] = open;
    localStorage.setItem('beamwg.closed', JSON.stringify(S.closed));
    render();
  };
  const unread = S.unread[n.id] || 0;
  const head = h('div', { class: 'net-head', onclick: toggle },
    icon('chevron', 'chev'),
    dot(n.state),
    h('div', { class: 'grow' },
      h('div', { class: 'net-name ellipsis' }, n.name, hub ? h('span', { class: 'star', title: 'Вы создатель сети' }, icon('star')) : null),
      h('div', { class: 'net-sub ellipsis' }, (STATE[n.state] || n.state) + (n.address ? ' · ' + n.address : ''))),
    h('span', { class: 'badge', title: 'В сети / всего' }, `${online}/${n.members.length}`),
    h('button', {
      class: 'icon-btn chat-btn', title: 'Чат сети',
      onclick: (e) => { e.stopPropagation(); openChat(n); },
    }, icon('chat'), unread ? h('span', { class: 'unread' }, unread > 99 ? '99+' : unread) : null),
    h('button', { class: 'icon-btn', title: 'Действия', onclick: (e) => { e.stopPropagation(); netMenu(n, e); } }, icon('more')));
  const card = h('div', { class: 'net' + (open ? ' open' : '') }, head);
  if (!open) return card;

  const body = h('div', { class: 'net-body' });
  if (n.state === 'error' && n.error) body.append(h('div', { class: 'banner err' }, n.error));
  if (n.state === 'joining') body.append(h('div', { class: 'banner info' }, 'Связываемся с компьютером создателя сети. Если он выключен, подключение завершится, когда он появится.'));
  if (n.state === 'waiting_approval') body.append(h('div', { class: 'banner info' }, 'Ждём, когда создатель сети примет заявку.'));
  if (hub && n.endpoint_warning && n.state !== 'stopped') {
    // Short line here, the full explanation in the network settings.
    body.append(h('div', { class: 'banner warn', title: n.endpoint_warning },
      h('span', { class: 'grow' }, 'Телефоны из интернета могут не подключиться.'),
      h('button', { class: 'btn small', onclick: () => openWindow('settings', n.id) }, 'Подробнее')));
  }
  for (const p of n.pending || []) {
    body.append(h('div', { class: 'banner info' },
      h('div', { class: 'grow' }, h('b', null, p.name), ' просит доступ'),
      h('button', { class: 'btn small primary', onclick: () => pendingAction(n, p, 'approve') }, 'Принять'),
      h('button', { class: 'btn small', onclick: () => pendingAction(n, p, 'reject') }, 'Нет')));
  }
  if (n.state === 'stopped') {
    body.append(h('div', { class: 'row gap stopped-row' }, h('span', { class: 'muted grow' }, 'Сеть отключена'),
      h('button', { class: 'btn small primary', onclick: () => netAction(n, 'connect') }, icon('power'), 'Подключить')));
  }
  for (const m of n.members) body.append(memberRow(n, m));
  card.append(body);
  return card;
}

function memberRow(n, m) {
  const on = m.online || m.self;
  const title = [m.name, pathLabel(n, m), m.endpoint && !m.self ? m.endpoint : '',
    m.rx || m.tx ? `↓ ${fmtBytes(m.rx)} ↑ ${fmtBytes(m.tx)}` : ''].filter(Boolean).join('\n');
  return h('div', { class: 'member' + (on ? '' : ' off'), title, oncontextmenu: (e) => { e.preventDefault(); memberMenu(n, m, e); } },
    dot(m.self ? n.state : (m.online ? 'online' : 'stopped')),
    memberIcon(m),
    h('span', { class: 'm-name ellipsis' }, m.name, m.self ? h('span', { class: 'muted' }, ' (вы)') : null),
    m.hub ? h('span', { class: 'star', title: 'Создатель сети' }, icon('star')) : null,
    pathBadge(n, m),
    m.rtt_ms && !m.self ? h('span', { class: 'rtt' }, Math.round(m.rtt_ms) + ' мс') : null,
    m.ip ? h('span', { class: 'ip mono copyable', title: 'Копировать адрес', onclick: () => copy(m.ip, 'Адрес') }, m.ip) : null,
    (n.role === 'hub' && !m.self) || (!m.self && m.ip)
      ? h('button', { class: 'icon-btn tiny', title: 'Действия', onclick: (e) => memberMenu(n, m, e) }, icon('more'))
      : h('span', { class: 'tiny-spacer' }));
}

function memberMenu(n, m, ev) {
  const hub = n.role === 'hub';
  popupMenu(ev, [
    m.ip ? ['Копировать адрес ' + m.ip, () => copy(m.ip, 'Адрес')] : null,
    hub && m.kind === 'phone' ? ['Показать QR-код', () => showPhone(n, m.key)] : null,
    hub && !m.self ? '-' : null,
    hub && !m.self ? ['Удалить из сети', () => kickDialog(n, m), true] : null,
  ]);
}

function netMenu(n, ev) {
  const hub = n.role === 'hub';
  const running = n.state !== 'stopped';
  const joined = n.state !== 'joining' && n.state !== 'waiting_approval';
  popupMenu(ev, [
    running && joined ? ['Пригласить компьютер', () => inviteDialog(n)] : null,
    hub && running ? ['Подключить телефон', () => phoneDialog(n)] : null,
    ['Чат', () => openChat(n)],
    ['Настройки сети', () => openWindow('settings', n.id)],
    running ? ['Отключить', () => netAction(n, 'disconnect')] : ['Подключить', () => netAction(n, 'connect')],
    '-',
    hub
      ? ['Удалить сеть', () => confirmDialog('Удалить сеть?', `Сеть «${n.name}» будет удалена на этом компьютере. Участники больше не смогут подключиться, телефоны нужно будет удалить из AmneziaWG.`, 'Удалить', () => removeNetwork(n)), true]
      : ['Покинуть сеть', () => confirmDialog('Покинуть сеть?', `Вы выйдете из сети «${n.name}». Вернуться можно по новой ссылке-приглашению.`, 'Покинуть', () => removeNetwork(n)), true],
  ]);
}

// ------------------------------------------------------------ chat window

function renderChatWindow() {
  const n = netById(S.net);
  const app = $('#app');
  if (!n) {
    app.textContent = '';
    app.append(h('div', { class: 'empty' }, 'Сеть не найдена — возможно, она удалена.'));
    return;
  }
  document.title = `Чат «${n.name}» — BeamWG`;
  if (!app.querySelector('.chat-window')) {
    app.textContent = '';
    const ta = h('textarea', { id: 'chatInput', rows: 1, placeholder: 'Сообщение… (Enter — отправить)', maxlength: 500 });
    ta.addEventListener('input', () => {
      ta.style.height = 'auto';
      ta.style.height = Math.min(ta.scrollHeight, 110) + 'px';
    });
    ta.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); sendChat(); }
    });
    const to = h('select', { id: 'chatTo', title: 'Кому' });
    to.addEventListener('change', () => { S.chatTo[n.id] = to.value; });
    app.append(h('div', { class: 'chat-window' },
      h('header', { class: 'topbar' },
        icon('chat'),
        h('div', { class: 'grow' },
          h('div', { class: 'net-name ellipsis', id: 'chatTitle' }),
          h('div', { class: 'net-sub ellipsis', id: 'chatSub' }))),
      h('div', { class: 'online-list', id: 'onlineList' }),
      h('div', { class: 'chat-log', id: 'chatLog' }),
      h('div', { class: 'chat-input' },
        h('div', { class: 'row gap' }, h('span', { class: 'small muted' }, 'Кому:'), to),
        h('div', { class: 'row gap' }, ta,
          h('button', { class: 'btn primary', title: 'Отправить', onclick: sendChat }, icon('send'))))));
    setTimeout(() => ta.focus(), 0);
    loadChat(n.id);
  }
  $('#chatTitle').textContent = n.name;
  $('#chatSub').textContent = (STATE[n.state] || n.state) + (n.address ? ' · ' + n.address : '');
  renderOnline(n);
  renderChatLog(false);
}

function renderOnline(n) {
  const box = $('#onlineList');
  const to = $('#chatTo');
  if (!box || !to) return;
  box.textContent = '';
  const peers = n.members.filter((m) => !m.self && m.kind !== 'phone');
  const on = peers.filter((m) => m.chat_online);
  box.append(h('span', { class: 'small muted' }, on.length ? 'В чате:' : 'Сейчас в чате никого нет.'));
  for (const m of on) box.append(h('span', { class: 'badge p2p' }, m.name));
  const cur = S.chatTo[n.id] || '';
  to.textContent = '';
  to.append(h('option', { value: '' }, 'Всем'));
  for (const m of on) to.append(h('option', { value: m.ip }, m.name));
  to.value = on.some((m) => m.ip === cur) ? cur : '';
}

function renderChatLog(scroll) {
  const log = $('#chatLog');
  if (!log) return;
  const atBottom = log.scrollHeight - log.scrollTop - log.clientHeight < 40;
  log.textContent = '';
  const msgs = S.chat[S.net] || [];
  if (!msgs.length) log.append(h('div', { class: 'empty small' }, 'Сообщений пока нет. Чат работает напрямую внутри туннеля, без серверов.'));
  for (const m of msgs) {
    const delivered = m.mine && m.targets ? ` · доставлено ${m.delivered || 0}/${m.targets}` : '';
    log.append(h('div', { class: 'msg' + (m.mine ? ' mine' : '') + (m.to ? ' private' : '') },
      m.mine ? null : h('div', { class: 'from' }, m.name + (m.to ? ' (лично)' : '')),
      h('div', { class: 'text' }, m.text),
      h('div', { class: 'time' }, fmtTime(m.ts) + delivered)));
  }
  if (scroll || atBottom) log.scrollTop = log.scrollHeight;
}

async function sendChat() {
  const ta = $('#chatInput');
  const text = ta.value.trim();
  if (!text) return;
  try {
    await api('POST', `/api/networks/${S.net}/chat`, { text, to: S.chatTo[S.net] || '' });
    ta.value = '';
    ta.style.height = 'auto';
  } catch (e) { toast(e.message, 'err'); }
}

// -------------------------------------------------------- settings window

function renderSettingsWindow() {
  const app = $('#app');
  // Do not rebuild the form while the user is typing in it.
  if (app.querySelector('.settings-window') && app.contains(document.activeElement) &&
      document.activeElement.matches('input[type=text], input[type=number], textarea, select')) return;
  const list = nets();
  if (S.settingsTab === 'net' && !netById(S.net)) S.net = list.length ? list[0].id : '';
  const tab = (id, label) => h('button', {
    class: 'tab' + (S.settingsTab === id ? ' active' : ''),
    onclick: () => { S.settingsTab = id; render(); },
  }, label);
  const body = h('div', { class: 'settings-body' });
  if (S.settingsTab === 'app') body.append(appSettings());
  else if (S.settingsTab === 'net') body.append(netSettings());
  else body.append(logsView());
  app.textContent = '';
  app.append(h('div', { class: 'settings-window' },
    h('div', { class: 'tabs' }, tab('app', 'Программа'), tab('net', 'Сети'), tab('logs', 'Журнал')),
    body));
}

function sw(label, hint, checked, onchange) {
  const input = h('input', { type: 'checkbox', checked });
  if (onchange) input.addEventListener('change', () => onchange(input.checked));
  return [input, h('label', { class: 'switch' }, input, h('span', null, h('b', null, label), hint ? h('small', null, hint) : null))];
}

function appSettings() {
  const s = S.st.settings;
  const [game, gameEl] = sw('Игровой режим', 'Самая низкая метрика у виртуальных адаптеров, чтобы игры рассылали broadcast через BeamWG. Применяется при подключении сети.', s.game_mode);
  const [priv, privEl] = sw('Частная сеть Windows', 'Помечать виртуальные сети как «Частные», чтобы работали правила брандмауэра для локальных сетей.', s.private_profile);
  const [keep, keepEl] = sw('Не отключать сети при выходе', 'Сети остаются подключёнными после закрытия программы.', s.keep_running);
  const [auto, autoEl] = sw('Запускать BeamWG при входе в Windows', 'Значок в трее, окно не открывается.', S.info.autostart);
  const profile = h('input', { type: 'text', value: s.profile, maxlength: 48 });
  const signal = h('input', { type: 'text', value: s.signal || '', placeholder: 'https://ntfy.sh (по умолчанию)' });
  const stun = h('input', { type: 'text', value: (s.stun || []).join(', '), placeholder: 'stun.l.google.com:19302' });
  const save = async () => {
    try {
      await api('POST', '/api/settings', {
        profile: profile.value, game_mode: game.checked, private_profile: priv.checked,
        keep_running: keep.checked, signal: signal.value,
        stun: stun.value.split(',').map((x) => x.trim()).filter(Boolean),
      });
      if (S.info.autostart_supported && auto.checked !== !!S.info.autostart) {
        await fetch('/ui/autostart', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ enabled: auto.checked }) });
        S.info.autostart = auto.checked;
      }
      toast('Настройки сохранены', 'ok');
      refresh();
    } catch (e) { toast(e.message, 'err'); }
  };
  return h('div', null,
    h('label', { class: 'field' }, h('span', null, 'Имя этого компьютера'), profile),
    gameEl, S.st.os === 'windows' ? privEl : null, keepEl,
    S.info.autostart_supported ? autoEl : null,
    h('details', null, h('summary', null, 'Сигналинг и STUN'),
      h('label', { class: 'field' }, h('span', null, 'Сервис сигналинга (для новых сетей)'), signal,
        h('small', null, 'Нужен, когда компьютеры не могут связаться напрямую. Варианты: https://ntfy.sh, свой сервер (ntfy+http://адрес:8080), firebase+https://…, supabase+https://…?key=…, none.')),
      h('label', { class: 'field' }, h('span', null, 'STUN-серверы'), stun, h('small', null, 'Через запятую, host:port. Пусто — встроенный список.'))),
    h('div', { class: 'row gap form-foot' },
      h('span', { class: 'small muted grow' }, `BeamWG ${S.st.version} · ${S.st.os}`),
      S.info.can_quit ? h('button', {
        class: 'btn danger', onclick: () => confirmDialog('Выйти из BeamWG?',
          s.keep_running ? 'Окна и значок в трее закроются, сети продолжат работать в фоне.' : 'Все сети будут отключены, открытые на роутере порты — закрыты.',
          'Выйти', () => fetch('/ui/quit', { method: 'POST' })),
      }, 'Выйти из BeamWG') : null,
      h('button', { class: 'btn primary', onclick: save }, 'Сохранить')));
}

function netSettings() {
  const list = nets();
  if (!list.length) return h('div', { class: 'empty' }, 'Сетей пока нет.');
  const n = netById(S.net);
  const pick = h('select', null, list.map((x) => h('option', { value: x.id }, x.name + (x.role === 'hub' ? ' ★' : ''))));
  pick.value = n.id;
  pick.addEventListener('change', () => { S.net = pick.value; pick.blur(); render(); });
  const hub = n.role === 'hub';
  const o = n.obfuscation || {};
  const patch = async (p) => {
    try { await api('PATCH', `/api/networks/${n.id}`, p); toast('Сохранено', 'ok'); refresh(); } catch (e) { toast(e.message, 'err'); }
  };
  const form = h('div', null);
  if (hub) {
    const name = h('input', { type: 'text', value: n.name, maxlength: 48 });
    form.append(h('label', { class: 'field' }, h('span', null, 'Название сети'),
      h('div', { class: 'row gap' }, name, h('button', { class: 'btn', onclick: () => patch({ name: name.value }) }, 'Сохранить'))));
  }
  form.append(sw('Ретрансляция broadcast', 'Поиск игр по локальной сети (Minecraft, CS 1.6, Warcraft III, Terraria…).', n.relay, (v) => patch({ relay: v }))[1]);
  form.append(sw('Подключать автоматически', 'Подключать сеть при запуске компьютера.', n.enabled, (v) => patch({ enabled: v }))[1]);
  if (hub) {
    form.append(sw('Подтверждать новых участников', 'Каждый новый компьютер нужно будет принять вручную.', n.require_approval, (v) => patch({ require_approval: v }))[1]);
    form.append(sw('Открывать порт на роутере (UPnP / NAT-PMP)', 'Нужно для телефонов и входа из интернета. Порт закрывается при отключении сети.', !n.port_mapping_off, (v) => patch({ port_mapping: v }))[1]);
    const override = h('input', { type: 'text', value: n.endpoint_override || '', placeholder: 'например myhome.keenetic.pro' });
    form.append(h('label', { class: 'field' }, h('span', null, 'Внешний адрес (DNS-имя или IP)'),
      h('div', { class: 'row gap' }, override, h('button', { class: 'btn', onclick: () => patch({ endpoint_override: override.value }) }, 'Сохранить')),
      h('small', null, 'Имя KeenDNS, DuckDNS, No-IP и т. п. Используется в ссылках-приглашениях вместо вашего IP и в QR-кодах телефонов. Порт подставится сам. После изменения выдайте новые приглашения и QR-коды.')));
  }
  const kv = (k, v) => [h('dt', null, k), h('dd', null, v)];
  const facts = h('dl', { class: 'kv' },
    kv('ID сети', h('span', { class: 'mono' }, n.id)),
    kv('Подсеть', h('span', { class: 'mono' }, n.prefix || '—')),
    kv('Ваш адрес', h('span', { class: 'mono' }, n.address || '—')),
    kv('Роль', hub ? 'создатель сети' : 'участник'),
    n.port ? kv('UDP-порт', h('span', { class: 'mono' }, n.port)) : null,
    hub && n.public_endpoint ? kv('Адрес для телефонов', h('span', null, h('span', { class: 'mono' }, n.public_endpoint), ` (${endpointSource(n.endpoint_source)})`)) : null,
    hub ? kv('Проброс порта', n.port_mapping_off ? 'выключен' : (n.port_mapping
      ? `${n.port_mapping.method}: ${n.port_mapping.external}`
      : (n.port_mapping_error ? 'не удалось: ' + mappingError(n.port_mapping_error) : 'поиск роутера…'))) : null,
    kv('Тип NAT', NAT[n.nat] || n.nat || '—'),
    kv('Кандидаты', h('span', { class: 'mono small' }, (n.candidates || []).join(', ') || '—')),
    kv('Обфускация', h('span', { class: 'mono small' }, `Jc=${o.jc} Jmin=${o.jmin} Jmax=${o.jmax} S1=${o.s1} S2=${o.s2} H1=${o.h1} H2=${o.h2} H3=${o.h3} H4=${o.h4}`)),
    kv('MTU', n.mtu),
    kv('Broadcast', n.stats ? `отправлено ${n.stats.broadcasts_relayed}, получено ${n.stats.relay_received}` + (hub ? `, через хаб ${n.stats.forwarded}` : '') : '—'),
    kv('Сигналинг', n.signal || 'https://ntfy.sh (по умолчанию)'));
  return h('div', null,
    h('label', { class: 'field' }, h('span', null, 'Сеть'), pick),
    hub && n.endpoint_warning ? h('div', { class: 'banner warn' }, n.endpoint_warning) : null,
    form,
    h('details', null, h('summary', null, 'Сведения о сети'), h('div', { class: 'card' }, facts)));
}

function logsView() {
  const pre = h('pre', { class: 'logs mono' }, 'Загрузка…');
  const load = async () => {
    try {
      const r = await api('GET', '/api/logs');
      pre.textContent = (r.lines || []).join('\n');
      pre.scrollTop = pre.scrollHeight;
    } catch (e) { pre.textContent = e.message; }
  };
  load();
  return h('div', { class: 'logs-view' }, pre,
    h('div', { class: 'row gap form-foot' },
      h('span', { class: 'grow' }),
      h('button', { class: 'btn', onclick: () => copy(pre.textContent, 'Журнал') }, icon('copy'), 'Копировать'),
      h('button', { class: 'btn', onclick: load }, 'Обновить')));
}

function mappingError(e) {
  const out = [];
  if (/no Internet gateway|no services found|UPnP: .*(timeout|refused)/i.test(e)) out.push('роутер с UPnP не найден (включите UPnP в настройках роутера)');
  else if (/UPnP/.test(e)) out.push('роутер отклонил запрос UPnP');
  if (/NAT-PMP/.test(e)) out.push('NAT-PMP не поддерживается');
  return out.length ? out.join('; ') : e.split('\n')[0];
}

function endpointSource(s) {
  return {
    manual: 'задан вручную', UPnP: 'порт открыт через UPnP', 'NAT-PMP': 'порт открыт через NAT-PMP',
    'public IP': 'белый IP', STUN: 'определён через STUN, порт не открыт', LAN: 'только локальная сеть',
  }[s] || s || '';
}

// ---------------------------------------------------------------- actions

async function netAction(n, action) {
  try { await api('POST', `/api/networks/${n.id}/${action}`); refresh(); } catch (e) { toast(e.message, 'err'); }
}

async function pendingAction(n, p, action) {
  try { await api('POST', `/api/networks/${n.id}/pending/${encodeURIComponent(p.key)}/${action}`); refresh(); } catch (e) { toast(e.message, 'err'); }
}

async function removeNetwork(n) {
  try { await api('DELETE', `/api/networks/${n.id}`); refresh(); } catch (e) { toast(e.message, 'err'); }
}

function popupMenu(ev, items) {
  closeMenus();
  const m = h('div', { class: 'card menu' });
  for (const it of items) {
    if (!it) continue;
    if (it === '-') { m.append(h('hr')); continue; }
    m.append(h('button', { class: it[2] ? 'danger' : '', onclick: () => { closeMenus(); it[1](); } }, it[0]));
  }
  document.body.append(m);
  const r = (ev.currentTarget || ev.target).getBoundingClientRect();
  const x = ev.type === 'contextmenu' ? ev.clientX : r.right - m.offsetWidth;
  const y = ev.type === 'contextmenu' ? ev.clientY : r.bottom + 4;
  m.style.top = Math.max(8, Math.min(y, innerHeight - m.offsetHeight - 8)) + 'px';
  m.style.left = Math.max(8, Math.min(x, innerWidth - m.offsetWidth - 8)) + 'px';
  setTimeout(() => document.addEventListener('click', closeMenus, { once: true }), 0);
}

function closeMenus() { document.querySelectorAll('.menu').forEach((m) => m.remove()); }

// ---------------------------------------------------------------- dialogs

function modal(title, body, buttons, wide) {
  const root = $('#modalRoot');
  const close = () => { ov.remove(); document.removeEventListener('keydown', esc); };
  const esc = (e) => { if (e.key === 'Escape') close(); };
  const foot = h('div', { class: 'modal-foot' });
  for (const b of buttons || []) {
    const btn = h('button', { class: 'btn ' + (b.cls || '') }, b.label);
    btn.addEventListener('click', async () => {
      if (!b.action) { close(); return; }
      btn.disabled = true;
      try { if ((await b.action(close)) !== false) close(); } catch (err) { toast(err.message, 'err'); }
      finally { btn.disabled = false; }
    });
    foot.append(btn);
  }
  const ov = h('div', { class: 'overlay', onmousedown: (e) => { if (e.target === ov) close(); } },
    h('div', { class: 'card modal' + (wide ? ' wide' : '') },
      h('div', { class: 'modal-head' }, h('h2', null, title), h('button', { class: 'icon-btn', onclick: close }, icon('x'))),
      h('div', { class: 'modal-body' }, body),
      buttons && buttons.length ? foot : null));
  root.append(ov);
  document.addEventListener('keydown', esc);
  setTimeout(() => { const f = ov.querySelector('input,textarea'); if (f) f.focus(); }, 30);
  return { close, el: ov };
}

function confirmDialog(title, text, ok, fn) {
  modal(title, h('p', null, text), [{ label: 'Отмена' }, { label: ok, cls: 'danger', action: fn }]);
}

function confirmDialog(title, text, ok, fn) {
  modal(title, h('p', null, text), [{ label: 'Отмена' }, { label: ok, cls: 'danger', action: fn }]);
}

function createDialog() {
  const name = h('input', { type: 'text', maxlength: 48, placeholder: 'Например: Друзья, Minecraft' });
  const subnet = h('input', { type: 'text', placeholder: 'автоматически (10.144.x.0/24)' });
  const port = h('input', { type: 'number', min: 1024, max: 65535, placeholder: 'случайный' });
  const body = h('div', null,
    h('label', { class: 'field' }, h('span', null, 'Название сети'), name),
    h('p', { class: 'small muted' }, 'Ваш компьютер станет создателем сети (адрес .1). Через него подключаются телефоны и идёт трафик, если прямое соединение невозможно.'),
    h('details', null, h('summary', null, 'Дополнительно'),
      h('label', { class: 'field' }, h('span', null, 'Подсеть'), subnet, h('small', null, 'Частный диапазон /16–/29.')),
      h('label', { class: 'field' }, h('span', null, 'UDP-порт'), port, h('small', null, 'Будет открыт на роутере для телефонов.'))));
  const submit = async () => {
    const st = await api('POST', '/api/networks', { name: name.value, subnet: subnet.value, port: parseInt(port.value || '0', 10) });
    toast(`Сеть «${st.name}» создана`, 'ok');
    await refresh();
  };
  name.addEventListener('keydown', (e) => { if (e.key === 'Enter') { m.close(); submit().catch((err) => toast(err.message, 'err')); } });
  const m = modal('Создать сеть', body, [{ label: 'Отмена' }, { label: 'Создать', cls: 'primary', action: submit }]);
}

function parseLink(link) {
  try {
    const q = link.includes('?') ? link.slice(link.indexOf('?') + 1) : link;
    const p = new URLSearchParams(q.trim());
    if (!p.get('net') || !p.get('pubkey') || !p.get('key')) return null;
    return { net: p.get('net'), name: p.get('name') || p.get('net') };
  } catch { return null; }
}

function joinDialog(prefill) {
  const ta = h('textarea', { rows: 4, placeholder: 'beamwg://join?net=…', class: 'mono' });
  ta.value = prefill || '';
  const preview = h('div', { class: 'small muted' });
  const upd = () => {
    const p = parseLink(ta.value);
    preview.textContent = ta.value.trim() === '' ? '' : (p ? `Сеть «${p.name}»` : 'Это не похоже на ссылку-приглашение BeamWG.');
  };
  ta.addEventListener('input', upd);
  upd();
  modal(prefill ? 'Приглашение в сеть' : 'Присоединиться к сети', h('div', null,
    h('label', { class: 'field' }, h('span', null, 'Ссылка-приглашение'), ta, h('small', null, 'Ссылку даёт создатель сети (меню сети → «Пригласить компьютер»).')),
    preview), [{ label: 'Отмена' }, {
    label: 'Присоединиться', cls: 'primary', action: async () => {
      const r = await api('POST', '/api/join', { link: ta.value });
      S.closed[r.id] = false;
      toast('Подключаемся к сети…', 'ok');
      await refresh();
    },
  }]);
}

async function inviteDialog(n) {
  let link;
  try { link = (await api('GET', `/api/networks/${n.id}/invite`)).link; } catch (e) { toast(e.message, 'err'); return; }
  const input = h('input', { type: 'text', value: link, readonly: true });
  const byName = /[?&]host=/.test(link);
  modal('Пригласить компьютер', h('div', null,
    h('p', null, 'Отправьте ссылку другу с установленным BeamWG — она откроется в программе, и его компьютер войдёт в сеть «', n.name, '».'),
    h('div', { class: 'copy-field' }, input, h('button', { class: 'btn primary', onclick: () => copy(link, 'Ссылка') }, icon('copy'))),
    h('p', { class: 'small muted' }, 'Если мессенджер не сделал ссылку кликабельной — «Присоединиться» и вставить её. Ссылка содержит ключ сети: передавайте её только тем, кого приглашаете.',
      byName ? ' Вместо вашего IP в ссылке указано DNS-имя.' : '')),
  [{ label: 'Готово', cls: 'primary' }]);
  input.addEventListener('focus', () => input.select());
}

function phoneDialog(n) {
  const name = h('input', { type: 'text', maxlength: 48, placeholder: 'Например: Телефон Андрея' });
  const go = async () => {
    const pc = await api('POST', `/api/networks/${n.id}/phones`, { name: name.value || 'Телефон' });
    phoneQR(n, pc);
    refresh();
  };
  const m = modal('Подключить телефон', h('div', null,
    h('label', { class: 'field' }, h('span', null, 'Название устройства'), name),
    h('p', { class: 'small muted' }, 'Телефон получит свой адрес в сети и подключится к этому компьютеру — он должен быть включён.'),
    n.endpoint_warning ? h('div', { class: 'banner warn' }, n.endpoint_warning) : null),
  [{ label: 'Отмена' }, { label: 'Создать QR-код', cls: 'primary', action: go }]);
  name.addEventListener('keydown', (e) => { if (e.key === 'Enter') { m.close(); go().catch((err) => toast(err.message, 'err')); } });
}

async function showPhone(n, key) {
  try { phoneQR(n, await api('GET', `/api/networks/${n.id}/phones/${encodeURIComponent(key)}`)); } catch (e) { toast(e.message, 'err'); }
}

function phoneQR(n, pc) {
  const conf = h('pre', { class: 'conf mono hidden' }, pc.config);
  const fname = (n.name + '-' + pc.name).replace(/[^\p{L}\p{N}_-]+/gu, '_').slice(0, 40) + '.conf';
  modal('QR-код для AmneziaWG', h('div', null,
    h('div', { class: 'qr-wrap' },
      h('img', { class: 'qr', src: 'data:image/png;base64,' + pc.qr, alt: 'QR-код конфигурации' }),
      h('div', { class: 'grow' },
        h('ol', { class: 'steps' },
          h('li', null, 'Установите бесплатное приложение ', h('b', null, 'AmneziaWG'), ' из Google Play или App Store.'),
          h('li', null, 'Нажмите «+» → «Сканировать QR-код» (Android: «Создать из QR-кода»).'),
          h('li', null, 'Отсканируйте код и включите туннель.'),
          h('li', null, 'В сети телефон виден как ', h('b', { class: 'mono' }, pc.ip), '.')),
        h('p', { class: 'small muted' }, 'Сервер: ', h('span', { class: 'mono' }, pc.endpoint), ` (${endpointSource(pc.source)})`),
        pc.warning ? h('div', { class: 'banner warn' }, pc.warning) : null)),
    conf),
  [
    { label: 'Показать текст', action: () => { conf.classList.toggle('hidden'); return false; } },
    { label: 'Скачать .conf', action: () => { download(fname, pc.config); return false; } },
    { label: 'Готово', cls: 'primary' },
  ]);
}

function kickDialog(n, m) {
  const ban = h('input', { type: 'checkbox' });
  modal('Удалить участника?', h('div', null,
    h('p', null, `«${m.name}» (${m.ip}) будет удалён из сети «${n.name}».`),
    m.kind === 'phone'
      ? h('p', { class: 'small muted' }, 'Конфигурация этого телефона перестанет работать.')
      : h('label', { class: 'switch' }, ban, h('span', null, h('b', null, 'Заблокировать'), h('small', null, 'Не пускать обратно даже по ссылке-приглашению.')))),
  [{ label: 'Отмена' }, {
    label: 'Удалить', cls: 'danger', action: async () => {
      await api('DELETE', `/api/networks/${n.id}/members/${encodeURIComponent(m.key)}${ban.checked ? '?ban=1' : ''}`);
      refresh();
    },
  }]);
}

function profileDialog() {
  const input = h('input', { type: 'text', value: S.st.settings.profile, maxlength: 48 });
  modal('Имя компьютера', h('div', null,
    h('label', { class: 'field' }, h('span', null, 'Как вас видят другие участники'), input)),
  [{ label: 'Отмена' }, {
    label: 'Сохранить', cls: 'primary', action: async () => {
      await api('POST', '/api/settings', { profile: input.value });
      refresh();
    },
  }]);
}

// ------------------------------------------------------------ invitations

let polling = false;
async function pollLinks() {
  if (polling) return;
  polling = true;
  try {
    const r = await (await fetch('/ui/poll')).json();
    for (const link of r.links || []) {
      const p = parseLink(link);
      if (p && netById(p.net)) {
        toast(`Вы уже в сети «${p.name}»`);
        continue;
      }
      joinDialog(link);
    }
  } catch { /* UI server gone */ } finally { polling = false; }
}

// ------------------------------------------------------------------- init

document.body.classList.add('view-' + VIEW);
$('#retryBtn').addEventListener('click', refresh);
$('#startServiceBtn').addEventListener('click', async () => {
  try { await fetch('/ui/start-service', { method: 'POST' }); setTimeout(refresh, 2500); } catch (e) { toast(e.message, 'err'); }
});
// The unread counters are shared between windows through localStorage.
window.addEventListener('focus', markRead);
window.addEventListener('storage', (e) => {
  if (e.key === 'beamwg.unread') { S.unread = JSON.parse(e.newValue || '{}'); render(); }
});

(async () => {
  try { S.info = await (await fetch('/ui/info')).json(); } catch { /* ignore */ }
  await refresh();
  connectEvents();
  setInterval(refresh, 5000);
  if (VIEW === 'main') {
    setInterval(pollLinks, 1500);
    pollLinks();
  }
})();
