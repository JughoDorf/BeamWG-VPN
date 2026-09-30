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

const S = {
  st: null,
  info: {},
  sel: localStorage.getItem('beamwg.sel') || '',
  closed: JSON.parse(localStorage.getItem('beamwg.closed') || '{}'),
  tab: 'members',
  chat: {},
  chatLoaded: {},
  unread: {},
  drafts: {},
  chatTo: {},
  down: false,
  mainKey: '',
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
  const opt = { method, headers: {} };
  if (body !== undefined) {
    opt.headers['Content-Type'] = 'application/json';
    opt.body = JSON.stringify(body);
  }
  const r = await fetch(path, opt);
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
function current() { return nets().find((n) => n.id === S.sel) || null; }

async function refresh() {
  try {
    S.st = await api('GET', '/api/state');
    setDown(false);
    if (!current() && nets().length) S.sel = nets()[0].id;
    render();
  } catch (e) {
    if (!S.down) console.warn(e);
  }
}

function upsertNetwork(st) {
  if (!S.st) return;
  const list = S.st.networks || (S.st.networks = []);
  const i = list.findIndex((n) => n.id === st.id);
  if (i >= 0) list[i] = st; else list.push(st);
}

function select(id) {
  S.sel = id;
  localStorage.setItem('beamwg.sel', id);
  render();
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
    toast(`«${ev.data.name}» просит доступ к сети`, 'ok');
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
  const list = S.chat[id] || (S.chat[id] = []);
  const i = list.findIndex((x) => x.id === m.id);
  if (i >= 0) list[i] = m; else {
    list.push(m);
    if (!m.mine && !(S.sel === id && S.tab === 'chat' && document.hasFocus())) {
      S.unread[id] = (S.unread[id] || 0) + 1;
      if (S.sel !== id || S.tab !== 'chat') toast(`${m.name}: ${m.text.slice(0, 80)}`);
    }
  }
  if (list.length > 300) list.splice(0, list.length - 300);
  if (S.sel === id && S.tab === 'chat') renderChatLog(true); else render();
}

async function loadChat(id) {
  if (S.chatLoaded[id]) return;
  S.chatLoaded[id] = true;
  try {
    const r = await api('GET', `/api/networks/${id}/chat`);
    const history = r.messages || [];
    const seen = new Set(history.map((m) => m.id));
    S.chat[id] = history.concat((S.chat[id] || []).filter((m) => !seen.has(m.id)));
    if (S.sel === id && S.tab === 'chat') renderChatLog(true);
  } catch { S.chatLoaded[id] = false; }
}

// ---------------------------------------------------------------- render

function render() {
  if (!S.st) return;
  $('#profileName').textContent = S.st.settings.profile;
  renderSidebar();
  renderMain();
}

function dot(state) { return h('span', { class: 'dot ' + state, title: STATE[state] || state }); }

function memberIcon(m) { return icon(m.kind === 'phone' ? 'phone' : 'pc'); }

function renderSidebar() {
  const box = $('#networks');
  box.textContent = '';
  const list = nets();
  $('#netCount').textContent = list.length ? `(${list.length})` : '';
  if (!list.length) {
    box.append(h('div', { class: 'empty small' }, 'Сетей пока нет'));
    return;
  }
  for (const n of list) {
    const open = !S.closed[n.id];
    const others = n.members.filter((m) => !m.self);
    const online = n.members.filter((m) => m.online || m.self).length;
    const head = h('div', { class: 'net-head', onclick: () => select(n.id) },
      h('span', {
        onclick: (e) => {
          e.stopPropagation();
          S.closed[n.id] = open;
          localStorage.setItem('beamwg.closed', JSON.stringify(S.closed));
          renderSidebar();
        },
      }, icon('chevron', 'chev')),
      dot(n.state),
      h('div', { class: 'grow' },
        h('div', { class: 'net-name ellipsis' }, n.name),
        h('div', { class: 'net-sub ellipsis' }, (STATE[n.state] || n.state) + (n.address ? ' · ' + n.address : ''))),
      n.role === 'hub' ? h('span', { class: 'badge owner', title: 'Вы создатель сети' }, icon('star')) : null,
      S.unread[n.id] ? h('span', { class: 'badge relay', title: 'Новые сообщения' }, S.unread[n.id]) : null,
      h('span', { class: 'badge', title: 'В сети / всего' }, `${online}/${n.members.length}`));
    const item = h('div', { class: 'net' + (n.id === S.sel ? ' selected' : '') + (open ? ' open' : '') }, head);
    if (open && others.length) {
      const mini = h('div', { class: 'members-mini' });
      for (const m of n.members) {
        mini.append(h('div', { class: 'm-mini' + (m.online || m.self ? '' : ' off'), title: pathLabel(n, m) },
          dot(m.self ? n.state : (m.online ? 'online' : 'stopped')),
          memberIcon(m),
          h('span', { class: 'ellipsis' }, m.name + (m.self ? ' (вы)' : '')),
          m.hub ? icon('star') : null,
          h('span', { class: 'ip mono' }, m.ip || '')));
      }
      item.append(mini);
    }
    box.append(item);
  }
}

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
      : h('span', { class: 'badge relay', title: 'Трафик идёт через компьютер создателя сети' }, 'через хаб');
  }
  return null;
}

function renderMain() {
  const main = $('#main');
  const n = current();
  const key = n ? n.id + ':' + S.tab : 'none';
  if (!n) {
    S.mainKey = key;
    main.textContent = '';
    main.append(welcome());
    return;
  }
  // Keep the chat composer and settings inputs alive across updates.
  const keep = key === S.mainKey && main.querySelector('#tabBody') &&
    (S.tab === 'chat' || (S.tab === 'info' && main.querySelector('#tabBody').contains(document.activeElement)));
  S.mainKey = key;
  let head = main.querySelector('#netHead');
  if (!keep) {
    main.textContent = '';
    head = h('div', { id: 'netHead' });
    main.append(head, h('div', { id: 'tabBody' }));
  }
  head.textContent = '';
  head.append(netHeader(n));
  if (keep) {
    if (S.tab === 'chat') { renderOnline(n); renderChatLog(false); }
    return;
  }
  const body = main.querySelector('#tabBody');
  if (S.tab === 'members') body.append(membersTab(n));
  else if (S.tab === 'chat') { body.append(chatTab(n)); loadChat(n.id); renderChatLog(true); }
  else body.append(infoTab(n));
}

function welcome() {
  return h('div', { class: 'empty' },
    h('img', { src: 'icon-192.png', class: 'big-logo', alt: '' }),
    h('h3', null, 'Добро пожаловать в BeamWG'),
    h('p', null, 'Создайте виртуальную локальную сеть для игр и удалённой работы или присоединитесь к сети друга по ссылке-приглашению. Телефоны подключаются по QR-коду через приложение AmneziaWG.'),
    h('div', { class: 'row gap center' },
      h('button', { class: 'btn primary', onclick: createDialog }, icon('plus'), 'Создать сеть'),
      h('button', { class: 'btn', onclick: () => joinDialog('') }, icon('link'), 'Присоединиться')));
}

function netHeader(n) {
  const hub = n.role === 'hub';
  const running = n.state !== 'stopped';
  const online = n.members.filter((m) => m.online || m.self).length;
  const frag = document.createDocumentFragment();
  frag.append(h('div', { class: 'net-title' },
    h('h1', null, n.name),
    h('span', { class: 'badge' }, dot(n.state), ' ', STATE[n.state] || n.state),
    hub ? h('span', { class: 'badge owner' }, icon('star'), 'вы создатель') : null));
  frag.append(h('div', { class: 'net-meta' },
    n.address ? h('span', null, 'Ваш адрес: ', h('b', { class: 'copyable mono', title: 'Копировать', onclick: () => copy(n.address, 'Адрес') }, n.address)) : null,
    n.prefix ? h('span', null, 'Подсеть: ', h('b', { class: 'mono' }, n.prefix)) : null,
    h('span', null, 'Участники: ', h('b', null, `${online} из ${n.members.length}`)),
    hub && n.port ? h('span', null, 'UDP-порт: ', h('b', { class: 'mono' }, n.port)) : null));

  const actions = h('div', { class: 'actions' });
  if (running && n.state !== 'joining' && n.state !== 'waiting_approval') {
    actions.append(h('button', { class: 'btn primary', onclick: () => inviteDialog(n) }, icon('link'), 'Пригласить ПК'));
  }
  if (hub && running) actions.append(h('button', { class: 'btn', onclick: () => phoneDialog(n) }, icon('qr'), 'Подключить телефон'));
  actions.append(running
    ? h('button', { class: 'btn', onclick: () => netAction(n, 'disconnect') }, icon('power'), 'Отключить')
    : h('button', { class: 'btn primary', onclick: () => netAction(n, 'connect') }, icon('power'), 'Подключить'));
  actions.append(h('button', { class: 'btn', onclick: (e) => netMenu(n, e) }, icon('more')));
  frag.append(actions);

  if (n.state === 'error' && n.error) frag.append(h('div', { class: 'banner err' }, n.error));
  if (n.state === 'joining') frag.append(h('div', { class: 'banner info' }, 'Связываемся с компьютером создателя сети. Если он выключен или BeamWG на нём не запущен, подключение завершится, когда он появится в сети.'));
  if (n.state === 'waiting_approval') frag.append(h('div', { class: 'banner info' }, 'Создатель сети включил подтверждение новых участников. Попросите его принять заявку.'));
  if (hub && n.endpoint_warning && running) frag.append(h('div', { class: 'banner warn' }, n.endpoint_warning));
  for (const p of n.pending || []) {
    frag.append(h('div', { class: 'banner info' },
      h('div', { class: 'grow' }, h('b', null, p.name), ` (${p.os || 'ПК'}) просит доступ к сети.`),
      h('button', { class: 'btn small primary', onclick: () => pendingAction(n, p, 'approve') }, 'Принять'),
      h('button', { class: 'btn small', onclick: () => pendingAction(n, p, 'reject') }, 'Отклонить')));
  }

  const tab = (id, label, extra) => h('button', {
    class: 'tab' + (S.tab === id ? ' active' : ''),
    onclick: () => { S.tab = id; if (id === 'chat') S.unread[n.id] = 0; render(); },
  }, label, extra);
  frag.append(h('div', { class: 'tabs' },
    tab('members', 'Участники', h('span', { class: 'count' }, n.members.length)),
    tab('chat', 'Чат', S.unread[n.id] ? h('span', { class: 'count' }, S.unread[n.id]) : null),
    tab('info', 'Сведения и настройки')));
  return frag;
}

function membersTab(n) {
  const hub = n.role === 'hub';
  const rows = n.members.map((m) => {
    const acts = h('div', { class: 'row-actions' });
    if (!m.self && m.ip) acts.append(h('button', { class: 'icon-btn', title: 'Копировать адрес', onclick: () => copy(m.ip, 'Адрес') }, icon('copy')));
    if (hub && m.kind === 'phone') acts.append(h('button', { class: 'icon-btn', title: 'Показать QR-код', onclick: () => showPhone(n, m.key) }, icon('qr')));
    if (hub && !m.self) acts.append(h('button', { class: 'icon-btn', title: 'Удалить из сети', onclick: () => kickDialog(n, m) }, icon('x')));
    return h('tr', { class: m.online || m.self ? '' : 'off' },
      h('td', null, dot(m.self ? n.state : (m.online ? 'online' : 'stopped'))),
      h('td', null, h('div', { class: 'who' }, memberIcon(m),
        h('div', null,
          h('div', { class: 'name' }, m.name, m.self ? h('span', { class: 'muted' }, ' (вы)') : null),
          h('div', { class: 'small muted' }, m.kind === 'phone' ? 'телефон · AmneziaWG' : (m.os ? 'ПК · ' + m.os : 'ПК'))),
        m.hub ? h('span', { class: 'badge owner', title: 'Создатель сети' }, icon('star')) : null)),
      h('td', null, m.ip ? h('span', { class: 'mono copyable', onclick: () => copy(m.ip, 'Адрес') }, m.ip) : '—'),
      h('td', null, h('div', { class: 'row gap' }, h('span', null, pathLabel(n, m)), pathBadge(n, m)),
        m.endpoint && !m.self ? h('div', { class: 'small muted mono' }, m.endpoint) : null),
      h('td', { class: 'mono' }, m.rtt_ms ? m.rtt_ms.toFixed(1) + ' мс' : '—'),
      h('td', { class: 'small muted' }, m.self ? '' : (m.rx || m.tx ? `↓ ${fmtBytes(m.rx)} ↑ ${fmtBytes(m.tx)}` : '')),
      h('td', null, acts));
  });
  const wrap = h('div', { class: 'card' }, h('table', { class: 'members' },
    h('thead', null, h('tr', null, h('th', { style: 'width:28px' }), h('th', null, 'Участник'), h('th', null, 'Адрес'),
      h('th', null, 'Соединение'), h('th', null, 'Пинг'), h('th', null, 'Трафик'), h('th'))),
    h('tbody', null, rows)));
  const tips = h('p', { class: 'small muted' },
    'Подключайтесь к играм и сервисам по адресам из этого списка: например, сервер Minecraft у участника 10.144.x.2 доступен как 10.144.x.2:25565, удалённый рабочий стол — mstsc /v:10.144.x.2. ',
    'Поиск игр в «локальной сети» работает через ретрансляцию широковещательных пакетов.');
  return h('div', null, wrap, tips);
}

// ------------------------------------------------------------------- chat

function chatTab(n) {
  const log = h('div', { class: 'chat-log', id: 'chatLog' });
  const ta = h('textarea', { id: 'chatInput', rows: 1, placeholder: 'Сообщение… (Enter — отправить, Shift+Enter — новая строка)', maxlength: 500 });
  ta.value = S.drafts[n.id] || '';
  ta.addEventListener('input', () => {
    S.drafts[n.id] = ta.value;
    ta.style.height = 'auto';
    ta.style.height = Math.min(ta.scrollHeight, 120) + 'px';
  });
  ta.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); sendChat(n); }
  });
  const to = h('select', { id: 'chatTo', style: 'width:auto;min-width:130px', title: 'Кому' });
  to.addEventListener('change', () => { S.chatTo[n.id] = to.value; });
  const box = h('div', { class: 'card chat' },
    h('div', { class: 'online-list', id: 'onlineList' }),
    log,
    h('div', { class: 'chat-input' }, to, ta,
      h('button', { class: 'btn primary', onclick: () => sendChat(n) }, icon('send'), 'Отправить')));
  setTimeout(() => { renderOnline(n); ta.focus(); }, 0);
  return box;
}

function renderOnline(n) {
  const box = document.getElementById('onlineList');
  const to = document.getElementById('chatTo');
  if (!box || !to) return;
  box.textContent = '';
  const peers = n.members.filter((m) => !m.self && m.kind !== 'phone');
  const on = peers.filter((m) => m.chat_online);
  box.append(h('span', { class: 'small muted' }, on.length ? 'В чате:' : 'Сейчас в чате никого нет — сообщения получат только компьютеры в сети.'));
  for (const m of on) box.append(h('span', { class: 'badge p2p' }, m.name));
  const cur = S.chatTo[n.id] || '';
  to.textContent = '';
  to.append(h('option', { value: '' }, 'Всем'));
  for (const m of on) to.append(h('option', { value: m.ip }, m.name));
  to.value = on.some((m) => m.ip === cur) ? cur : '';
}

function renderChatLog(scroll) {
  const log = document.getElementById('chatLog');
  const n = current();
  if (!log || !n) return;
  const atBottom = log.scrollHeight - log.scrollTop - log.clientHeight < 40;
  log.textContent = '';
  const msgs = S.chat[n.id] || [];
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

async function sendChat(n) {
  const ta = document.getElementById('chatInput');
  const text = ta.value.trim();
  if (!text) return;
  try {
    await api('POST', `/api/networks/${n.id}/chat`, { text, to: S.chatTo[n.id] || '' });
    ta.value = '';
    S.drafts[n.id] = '';
    ta.style.height = 'auto';
  } catch (e) { toast(e.message, 'err'); }
}

// ------------------------------------------------------------------- info

function infoTab(n) {
  const hub = n.role === 'hub';
  const o = n.obfuscation || {};
  const kv = (k, v) => [h('dt', null, k), h('dd', null, v)];
  const facts = h('dl', { class: 'kv' },
    kv('Идентификатор сети', h('span', { class: 'mono' }, n.id)),
    kv('Подсеть / ваш адрес', h('span', { class: 'mono' }, (n.prefix || '—') + ' / ' + (n.address || '—'))),
    kv('Роль', hub ? 'создатель сети (хаб): через этот компьютер подключаются телефоны и идёт резервный трафик' : 'участник'),
    n.port ? kv('Локальный UDP-порт', h('span', { class: 'mono' }, n.port)) : null,
    hub && n.public_endpoint ? kv('Адрес для телефонов', h('span', null, h('span', { class: 'mono' }, n.public_endpoint), ` (${endpointSource(n.endpoint_source)})`)) : null,
    hub ? kv('Проброс порта (UPnP/NAT-PMP)', n.port_mapping_off ? 'выключен' : (n.port_mapping
      ? `${n.port_mapping.method}: ${n.port_mapping.external}`
      : (n.port_mapping_error ? 'не удалось: ' + mappingError(n.port_mapping_error) : 'поиск роутера…'))) : null,
    kv('Тип NAT', NAT[n.nat] || n.nat || '—'),
    kv('Внешние адреса (кандидаты)', h('span', { class: 'mono small' }, (n.candidates || []).join(', ') || '—')),
    kv('Обфускация AmneziaWG', h('span', { class: 'mono small' }, `Jc=${o.jc} Jmin=${o.jmin} Jmax=${o.jmax} S1=${o.s1} S2=${o.s2} H1=${o.h1} H2=${o.h2} H3=${o.h3} H4=${o.h4}`)),
    kv('MTU', n.mtu),
    kv('Ретрансляция broadcast', n.stats ? `отправлено ${n.stats.broadcasts_relayed}, получено ${n.stats.relay_received}` + (hub ? `, маршрутизировано хабом ${n.stats.forwarded}` : '') : '—'),
    kv('Сигналинг', n.signal || 'по умолчанию (настройки программы)'));

  const form = h('div', { class: 'card', style: 'padding:14px 16px' });
  const name = h('input', { type: 'text', value: n.name, maxlength: 48 });
  const override = h('input', { type: 'text', value: n.endpoint_override || '', placeholder: 'например my.ddns.net или 203.0.113.5:41000' });
  const sw = (label, hint, checked, onchange, disabled) => {
    const input = h('input', { type: 'checkbox', checked, disabled });
    input.addEventListener('change', () => onchange(input.checked));
    return h('label', { class: 'switch' }, input, h('span', null, h('b', null, label), h('small', null, hint)));
  };
  const patch = async (p) => {
    try { await api('PATCH', `/api/networks/${n.id}`, p); toast('Сохранено', 'ok'); refresh(); } catch (e) { toast(e.message, 'err'); }
  };
  if (hub) {
    form.append(h('label', { class: 'field' }, h('span', null, 'Название сети'),
      h('div', { class: 'row gap' }, name, h('button', { class: 'btn', onclick: () => patch({ name: name.value }) }, 'Сохранить'))));
  }
  form.append(sw('Ретрансляция широковещательных пакетов', 'Поиск игр по локальной сети (Minecraft, CS 1.6, Warcraft III, Terraria…) и обнаружение устройств.', n.relay, (v) => patch({ relay: v })));
  form.append(sw('Подключать автоматически', 'Подключать сеть при запуске компьютера.', n.enabled, (v) => patch({ enabled: v })));
  if (hub) {
    form.append(sw('Подтверждать новых участников', 'Каждый новый компьютер нужно будет принять вручную.', n.require_approval, (v) => patch({ require_approval: v })));
    form.append(sw('Открывать порт на роутере (UPnP / NAT-PMP)', 'Нужно для подключения телефонов из интернета. Порт закрывается при отключении сети.', !n.port_mapping_off, (v) => patch({ port_mapping: v })));
    form.append(h('label', { class: 'field' }, h('span', null, 'Внешний адрес для телефонов (необязательно)'),
      h('div', { class: 'row gap' }, override, h('button', { class: 'btn', onclick: () => patch({ endpoint_override: override.value }) }, 'Сохранить')),
      h('small', null, 'Укажите доменное имя DDNS или белый IP, если определённый автоматически адрес не подходит. QR-коды телефонов нужно будет показать заново.')));
  }
  return h('div', { class: 'grid2' },
    h('div', null, h('div', { class: 'section-title' }, 'Сведения'), h('div', { class: 'card' }, facts)),
    h('div', null, h('div', { class: 'section-title' }, 'Настройки сети'), form));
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

function netMenu(n, ev) {
  const items = [
    ['Пригласить ПК', () => inviteDialog(n)],
    n.role === 'hub' ? ['Подключить телефон', () => phoneDialog(n)] : null,
    ['Сведения и настройки', () => { S.tab = 'info'; render(); }],
    '-',
    n.role === 'hub'
      ? ['Удалить сеть', () => confirmDialog('Удалить сеть?', `Сеть «${n.name}» будет удалена на этом компьютере. Участники больше не смогут подключиться, телефоны нужно будет удалить из AmneziaWG.`, 'Удалить', () => removeNetwork(n)), true]
      : ['Покинуть сеть', () => confirmDialog('Покинуть сеть?', `Вы выйдете из сети «${n.name}». Вернуться можно по новой ссылке-приглашению.`, 'Покинуть', () => removeNetwork(n)), true],
  ];
  popupMenu(ev, items);
}

async function removeNetwork(n) {
  try {
    await api('DELETE', `/api/networks/${n.id}`);
    if (S.sel === n.id) S.sel = '';
    refresh();
  } catch (e) { toast(e.message, 'err'); }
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
  const r = ev.currentTarget.getBoundingClientRect();
  m.style.top = Math.min(r.bottom + 4, innerHeight - m.offsetHeight - 8) + 'px';
  m.style.left = Math.min(r.left, innerWidth - m.offsetWidth - 8) + 'px';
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

function createDialog() {
  const name = h('input', { type: 'text', maxlength: 48, placeholder: 'Например: Друзья, Minecraft, Офис' });
  const subnet = h('input', { type: 'text', placeholder: 'автоматически (10.144.x.0/24)' });
  const port = h('input', { type: 'number', min: 1024, max: 65535, placeholder: 'случайный' });
  const body = h('div', null,
    h('label', { class: 'field' }, h('span', null, 'Название сети'), name),
    h('p', { class: 'small muted' }, 'Ваш компьютер станет создателем (хабом) сети и получит адрес .1. Через него подключаются телефоны, и через него идёт трафик, если прямое соединение между компьютерами невозможно.'),
    h('details', null, h('summary', null, 'Дополнительно'),
      h('label', { class: 'field' }, h('span', null, 'Подсеть'), subnet, h('small', null, 'Частный диапазон от /16 до /29, не пересекающийся с вашей домашней сетью.')),
      h('label', { class: 'field' }, h('span', null, 'UDP-порт'), port, h('small', null, 'Этот порт программа попытается открыть на роутере для телефонов.'))));
  const submit = async () => {
    const st = await api('POST', '/api/networks', { name: name.value, subnet: subnet.value, port: parseInt(port.value || '0', 10) });
    toast(`Сеть «${st.name}» создана`, 'ok');
    S.sel = st.id;
    S.tab = 'members';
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
    return { net: p.get('net'), name: p.get('name') || p.get('net'), eps: (p.get('ep') || '').split(',').filter(Boolean) };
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
    h('label', { class: 'field' }, h('span', null, 'Ссылка-приглашение'), ta, h('small', null, 'Попросите ссылку у создателя сети (кнопка «Пригласить ПК»).')),
    preview), [{ label: 'Отмена' }, {
    label: 'Присоединиться', cls: 'primary', action: async () => {
      const r = await api('POST', '/api/join', { link: ta.value });
      S.sel = r.id;
      S.tab = 'members';
      toast('Подключаемся к сети…', 'ok');
      await refresh();
    },
  }]);
}

async function inviteDialog(n) {
  let link;
  try { link = (await api('GET', `/api/networks/${n.id}/invite`)).link; } catch (e) { toast(e.message, 'err'); return; }
  const input = h('input', { type: 'text', value: link, readonly: true });
  modal('Пригласить компьютер', h('div', null,
    h('p', null, 'Отправьте эту ссылку другу. На его компьютере должен быть установлен BeamWG — ссылка откроется в программе, и после подтверждения его компьютер войдёт в сеть «', n.name, '».'),
    h('div', { class: 'copy-field' }, input, h('button', { class: 'btn primary', onclick: () => copy(link, 'Ссылка') }, icon('copy'), 'Копировать')),
    h('p', { class: 'small muted' }, 'Мессенджеры иногда не делают такие ссылки кликабельными — тогда её можно вставить вручную: «Присоединиться» → поле для ссылки. Ссылка содержит ключ сети: передавайте её только тем, кого хотите пригласить.'),
    n.role === 'hub' && n.endpoint_warning ? h('div', { class: 'banner warn' }, 'Компьютеры за NAT подключатся через пробитие NAT и сервис сигналинга, даже если порт не открыт.') : null),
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
    h('p', { class: 'small muted' }, 'Телефон получит собственный адрес в сети и ключи. Он подключается к этому компьютеру, поэтому компьютер создателя должен быть включён.'),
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
  ], true);
}

function kickDialog(n, m) {
  const ban = h('input', { type: 'checkbox' });
  modal('Удалить участника?', h('div', null,
    h('p', null, `«${m.name}» (${m.ip}) будет удалён из сети «${n.name}».`),
    m.kind === 'phone'
      ? h('p', { class: 'small muted' }, 'Конфигурация этого телефона перестанет работать.')
      : h('label', { class: 'switch' }, ban, h('span', null, h('b', null, 'Заблокировать'), h('small', null, 'Не пускать этот компьютер обратно даже по ссылке-приглашению.')))),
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

async function settingsDialog() {
  try { S.info = await (await fetch('/ui/info')).json(); } catch { /* keep */ }
  const s = S.st.settings;
  const sw = (label, hint, checked) => {
    const input = h('input', { type: 'checkbox', checked });
    return [input, h('label', { class: 'switch' }, input, h('span', null, h('b', null, label), h('small', null, hint)))];
  };
  const [game, gameEl] = sw('Игровой режим', 'Самый низкий приоритет (метрика) у виртуальных адаптеров, чтобы игры рассылали broadcast через BeamWG. Применяется при подключении сети.', s.game_mode);
  const [priv, privEl] = sw('Частная сеть Windows', 'Помечать виртуальные сети как «Частные», чтобы работали общий доступ и правила брандмауэра для локальных сетей.', s.private_profile);
  const [keep, keepEl] = sw('Не отключать сети при выходе', 'Сети остаются подключёнными после закрытия программы (служба работает в фоне).', s.keep_running);
  const [auto, autoEl] = sw('Запускать BeamWG при входе в Windows', 'Значок в трее, окно не открывается.', S.info.autostart);
  const profile = h('input', { type: 'text', value: s.profile, maxlength: 48 });
  const signal = h('input', { type: 'text', value: s.signal || '', placeholder: 'https://ntfy.sh (по умолчанию)' });
  const stun = h('input', { type: 'text', value: (s.stun || []).join(', '), placeholder: 'stun.l.google.com:19302, stun.cloudflare.com:3478' });
  const body = h('div', null,
    h('label', { class: 'field' }, h('span', null, 'Имя этого компьютера'), profile),
    gameEl, S.st.os === 'windows' ? privEl : null, keepEl,
    S.info.autostart_supported ? autoEl : null,
    h('details', null, h('summary', null, 'Сеть и сигналинг'),
      h('label', { class: 'field' }, h('span', null, 'Сервис сигналинга (для новых сетей)'), signal,
        h('small', null, 'Нужен, когда компьютеры не могут связаться напрямую (оба за NAT). Варианты: https://ntfy.sh, свой сервер ntfy/beamwg signal-server, firebase+https://<проект>.firebaseio.com, supabase+https://<ref>.supabase.co?key=<anon key>, none.')),
      h('label', { class: 'field' }, h('span', null, 'STUN-серверы'), stun, h('small', null, 'Через запятую, host:port. Пусто — встроенный список.'))),
    h('p', { class: 'small muted' }, `BeamWG ${S.st.version} · ${S.st.os}`));
  const buttons = [];
  if (S.info.can_quit) {
    buttons.push({
      label: 'Выйти из BeamWG', cls: 'danger', action: () => confirmDialog('Выйти из BeamWG?',
        s.keep_running ? 'Окно и значок в трее закроются, сети продолжат работать в фоне.' : 'Все сети будут отключены, открытые на роутере порты — закрыты.',
        'Выйти', () => fetch('/ui/quit', { method: 'POST' })),
    });
  }
  buttons.push({ label: 'Отмена' }, {
    label: 'Сохранить', cls: 'primary', action: async () => {
      await api('POST', '/api/settings', {
        profile: profile.value, game_mode: game.checked, private_profile: priv.checked,
        keep_running: keep.checked, signal: signal.value,
        stun: stun.value.split(',').map((x) => x.trim()).filter(Boolean),
      });
      if (S.info.autostart_supported && auto.checked !== !!S.info.autostart) {
        await fetch('/ui/autostart', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ enabled: auto.checked }) });
      }
      toast('Настройки сохранены', 'ok');
      refresh();
    },
  });
  modal('Настройки', body, buttons, true);
}

async function logsDialog() {
  const pre = h('pre', { class: 'logs mono' }, 'Загрузка…');
  const load = async () => {
    try {
      const r = await api('GET', '/api/logs');
      pre.textContent = (r.lines || []).join('\n');
      pre.scrollTop = pre.scrollHeight;
    } catch (e) { pre.textContent = e.message; }
  };
  modal('Журнал службы', pre, [
    { label: 'Копировать', action: () => { copy(pre.textContent, 'Журнал'); return false; } },
    { label: 'Обновить', action: () => { load(); return false; } },
    { label: 'Закрыть', cls: 'primary' },
  ], true);
  load();
}

// ------------------------------------------------------------ invitations

async function pollLinks() {
  try {
    const r = await (await fetch('/ui/poll')).json();
    for (const link of r.links || []) {
      const p = parseLink(link);
      if (p && nets().some((n) => n.id === p.net)) {
        select(p.net);
        toast(`Вы уже в сети «${p.name}»`);
        continue;
      }
      joinDialog(link);
    }
  } catch { /* UI server gone */ }
}

// ------------------------------------------------------------------- init

$('#createBtn').addEventListener('click', createDialog);
$('#joinBtn').addEventListener('click', () => joinDialog(''));
$('#settingsBtn').addEventListener('click', settingsDialog);
$('#logsBtn').addEventListener('click', logsDialog);
$('#profileBtn').addEventListener('click', profileDialog);
$('#retryBtn').addEventListener('click', refresh);
$('#startServiceBtn').addEventListener('click', async () => {
  try { await fetch('/ui/start-service', { method: 'POST' }); setTimeout(refresh, 2500); } catch (e) { toast(e.message, 'err'); }
});
window.addEventListener('focus', () => { const n = current(); if (n && S.tab === 'chat') { S.unread[n.id] = 0; renderSidebar(); } });

(async () => {
  try { S.info = await (await fetch('/ui/info')).json(); } catch { /* ignore */ }
  await refresh();
  connectEvents();
  setInterval(refresh, 5000);
  setInterval(pollLinks, 1500);
  pollLinks();
})();
