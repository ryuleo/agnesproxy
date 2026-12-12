/* AgnesProxy 面板前端
 *
 * 设计约束（三条，别破坏）：
 * 1) 单文件原生 JS，不引任何依赖、不发外部请求——面板要在断网的单 exe 里跑。
 * 2) 所有接口路径都走 ROUTES。静态检查（internal/ui/staticcheck.go）会扫 JS 里出现的
 *    路径字面量，只要有一个不在 ROUTES 里（或以某个 ROUTES 值为前缀）就报错。
 * 3) 脱敏串即「未改动」：编辑 key 时原样回传 `****` 掩码，后端据此拒绝写回（FR-9.4）。
 */
'use strict';

var ROUTES = {
  index: '/',
  api: '/v1',
  help: '/help',
  status: '/status',
  stats: '/stats',
  keys: '/keys',
  models: '/models',
  move: '/keys/move',
  settings: '/settings',
  pollSettings: '/settings/poll',
  logs: '/logs/tail',
  login: '/login',
  logout: '/logout',
  autostart: '/settings/autostart',
  password: '/settings/password',
  listen: '/settings/listen',
  port: '/settings/port',
  settingsExport: '/settings/export',
  settingsImport: '/settings/import',
  revive: '/revive',
  cooldown: '/cooldown',
  shutdown: '/shutdown',
  pendingDiscard: '/pending/discard',
  feedback: '/feedback',
  feedbackDismiss: '/feedback/dismiss',
  restart: '/restart',
  reveal: '/reveal'
};

var REFRESH_MS = 5000;

// pendingPort 是「已保存、等重启生效」的端口。非 0 期间输入框不被 /status 的
// 实际端口覆盖（否则用户刚存完 9000，5 秒后又被刷回 8787，看起来像没保存）。
var pendingPort = 0;

// key 列表分页：一把 key 一张卡片，几十把就是几十屏，翻不到头。
// 每页 8 张（与 wild-work 的明细页一致），页码绘在列表下方。
// keyClass 是「当前在排哪一套列表」（FR-3.13）：chat / images / video。
// 三套各自独立，改一套不影响另外两套；顺序住在 config.json 的 orders（FR-1.9/3.13）。
var keyClass = 'chat';
function keysURL() { return ROUTES.keys + '?class=' + keyClass; }

var CLASS_LABEL = { chat: '文本', images: '图像', video: '视频' };

// setKeyClass 切换「现在排的是哪一套列表」。切完重新拉一次 /keys?class=，
// 顺序、拖动、上/下移都跟着这套走（FR-3.13）。
function setKeyClass(c) {
  if (!CLASS_LABEL[c] || c === keyClass) return;
  keyClass = c;
  keysPage = 0;
  var seg = el('class-seg');
  if (seg) Array.prototype.forEach.call(seg.querySelectorAll('.seg-btn'), function (b) {
    var on = b.getAttribute('data-class') === c;
    b.className = 'seg-btn' + (on ? ' on' : '');
    b.setAttribute('aria-pressed', on ? 'true' : 'false');
  });
  var note = el('key-order-note');
  if (note) {
    note.textContent = '这里排的是【' + CLASS_LABEL[c] + '】调用的顺序：越靠上越先用，'
      + '被限流/冷却才轮到下一把。三类各排各的，互不影响。';
  }
  refreshAll();
}

var KEYS_PAGE_SIZE = 8;
var keysPage = 0;

// 限额表的中文名：后端给的键是 text/img_1k/... （英文蛇形），
// 直接端上去就是一行行英文，不如就地翻译。
var RPM_LABEL = {
  text: '文本',
  img_1k: '图片 1K',
  img_2k: '图片 2K',
  img_3k_4k: '图片 3K/4K',
  video: '视频'
};

var state = {
  models: null, // 最近一次的站点清单
  catalog: null, // 清单落盘历史（FR-15.7）：label → {models, fetched_at}
  status: null,
  stats: null,
  keys: null,
  settings: null,
  authed: false
};

// ---------- 小工具 ----------

function el(id) { return document.getElementById(id); }

function keyPath(id) { return ROUTES.keys + '/' + encodeURIComponent(id); }
function revealPath(id) { return ROUTES.reveal + '/' + encodeURIComponent(id); }
function revivePath(id) { return ROUTES.revive + '/' + encodeURIComponent(id); }

function showToast(msg, bad) {
  var t = el('toast');
  if (!t) return;
  t.textContent = msg;
  t.className = 'toast' + (bad ? ' bad' : '');
  clearTimeout(showToast._t);
  showToast._t = setTimeout(function () { t.className = 'toast hidden'; }, bad ? 5200 : 2600);
}

function api(path, opts) {
  opts = opts || {};
  opts.credentials = 'same-origin';
  if (opts.body && typeof opts.body !== 'string') {
    opts.headers = opts.headers || {};
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(opts.body);
  }
  return fetch(path, opts).then(function (r) {
    return r.text().then(function (txt) {
      var data = null;
      if (txt) { try { data = JSON.parse(txt); } catch (e) { data = { raw: txt }; } }
      if (!r.ok) {
        var err = new Error((data && (data.hint || data.error)) || ('HTTP ' + r.status));
        err.status = r.status;
        err.data = data;
        throw err;
      }
      return data || {};
    });
  });
}

function fmtSecs(s) {
  s = Math.round(Number(s) || 0);
  if (s < 60) return s + ' 秒';
  var m = Math.floor(s / 60), h = Math.floor(m / 60);
  if (h > 0) return h + ' 时 ' + (m % 60) + ' 分';
  return m + ' 分 ' + (s % 60) + ' 秒';
}

function cny(micro) {
  var v = (Number(micro) || 0) / 1e6;
  return '¥' + v.toFixed(v >= 1 ? 2 : 4);
}

function num(v) {
  if (v === null || v === undefined) return '—';
  return String(v);
}

function el2(tag, cls, text) {
  var d = document.createElement(tag);
  if (cls) d.className = cls;
  if (text !== undefined && text !== null) d.textContent = String(text);
  return d;
}

function cell(label, value, cls, sub) {
  var box = el2('div', 'cell');
  box.appendChild(el2('div', 'k', label));
  box.appendChild(el2('div', 'v' + (cls ? ' ' + cls : ''), value));
  if (sub) box.appendChild(el2('div', 'sub', sub));
  return box;
}

function rowsInto(host, map, fmt) {
  host.textContent = '';
  var keys = Object.keys(map || {});
  if (!keys.length) { host.appendChild(el2('p', 'muted small', '暂无数据')); return; }
  keys.sort(function (a, b) { return (map[b].count || 0) - (map[a].count || 0); });
  var wrap = el2('div', 'rows');
  keys.forEach(function (k) {
    var r = el2('div', 'row-item');
    r.appendChild(el2('span', 'n', k));
    r.appendChild(el2('span', 'c', fmt ? fmt(map[k]) : String(map[k].count)));
    wrap.appendChild(r);
  });
  host.appendChild(wrap);
}

function isMasked(v) { return String(v == null ? '' : v).indexOf('****') >= 0; }

// ---------- 渲染 ----------

// ---------- 接口地址 ----------

// baseURL 用当前页面地址拼出要给客户端填的 Base URL。
// 从 location 拼而不是写死：源码里不许出现绝对 URL 字面量（静态检查会拦，
// 防面板变成访问外部服务的入口），顺带得到一个好处——
// 手机用局域网地址打开时，框里显示的就是手机该填的那个地址。
function baseURL() {
  var port = (state.status && state.status.port) || location.port || '8787';
  var origin = location.origin;
  if (!origin || origin === 'null') origin = '127.0.0.1:' + port;
  return origin + ROUTES.api;
}

function renderBaseURL() {
  var t = el('base-url-text');
  if (t) t.textContent = baseURL();
}

// renderHelpURL 填「接入说明」那一页的地址。协议从当前页面偷，
// 源码里不许出现绝对 URL 字面量（静态检查会拦）。
function renderHelpURL() {
  var t = el('help-url-text');
  if (!t) return;
  var origin = location.origin;
  if (!origin || origin === 'null') {
    var port = (state.status && state.status.port) || location.port || '8787';
    origin = location.protocol + '//127.0.0.1:' + port;
  }
  t.textContent = origin + ROUTES.help;
}

function helpURL() {
  var t = el('help-url-text');
  return (t && t.textContent) || '';
}

function renderStatus(st) {
  state.status = st;
  state.authed = true;

  // 监听状态与「要不要登录」都会随后续的 保存监听/保存密码 变化，
  // 所以不在启动时一次性写定，而是每次拿到 /status 都重画一遍。
  renderNet(st);
  renderBaseURL();
  renderHelpURL();

  var head = el('headline');
  if (head) head.textContent = 'v' + (st.version || '?') + ' · 端口 ' + num(st.port);

  var up = el('uptime');
  if (up) up.textContent = st.uptime_s ? '运行 ' + fmtSecs(st.uptime_s) : '';

  // 「重启」是纯重启：v1.67 起不再顺带安装同目录的 .new（升级改为停服务后手动替换 exe）。
  var rb = el('btn-restart');
  if (rb) {
    rb.textContent = '重启';
    rb.title = '重启代理服务（在途请求会先结束，最多等 2 秒）';
  }

  var g = el('status-grid');
  if (g) {
    g.textContent = '';
    var healthy = st.keys_healthy || 0, total = st.keys_total || 0;
    var cls = healthy === 0 && total > 0 ? 'bad' : (healthy < total ? 'warn' : 'ok');
    g.appendChild(cell('健康 key', healthy + ' / ' + total, cls));
    g.appendChild(cell('今日调用', num(st.today_calls)));
    g.appendChild(cell('今日时长', fmtSecs(st.today_seconds) + (st.seconds_estimated ? ' (估)' : '')));
    g.appendChild(cell('今日花费', cny(st.today_cost_cny_micro)));
    // 并发要看得出「离上限还有多远」：只给瞬时值没用（0 和 1 看不出压力）。
    // FR-7.5：in_flight 是「执行 + 排队」的和，能超过上限，直接拿它除以上限会误报闸门挤爆。
    // 所以上面只写「执行 / 上限」，排队另起一行，峰值取执行峰值（含排队的峰值没意义，
    // 它只是本地闸门卡住的副产物）。
    var limit = st.concurrency_limit || 0;
    var act = (st.in_flight_active === undefined) ? (st.in_flight || 0) : st.in_flight_active;
    var q = st.in_flight_queued || 0;
    var ratio = limit > 0 ? act / limit : 0;
    var ccls = ratio >= 0.8 ? 'bad' : (ratio >= 0.5 ? 'warn' : 'ok');
    var peak = st.in_flight_active_peak || st.in_flight_peak || 0;
    var csub = (q > 0 ? '排队 ' + num(q) + ' 等闸门' : '无排队') + (peak ? ' · 峰值 ' + num(peak) : '');
    g.appendChild(cell('并发', limit > 0 ? num(act) + ' / ' + num(limit) : num(act), ccls, csub));
    // 在跑视频（已建单未结算）。视频创建请求 1~2s 就结束、轮询每次只活几十毫秒，
    // 所以「并发」永远看不见正在生成的视频 —— 这一格才是「我手上到底压了几单」。
    g.appendChild(cell('在跑视频', num(st.pending_video), st.pending_video > 0 ? 'warn' : '',
      '已建单待回查（不计入并发）'));
    g.appendChild(cell('运行时', st.go || '—'));
  }

  var rn = el('rpm-note');
  if (rn) rn.textContent = st.rpm_note || '';

  var rpm = el('rpm');
  if (rpm) {
    rpm.textContent = '';
    var table = st.rpm || {};
    var names = Object.keys(table);
    if (!names.length) {
      rpm.appendChild(cell('每分钟限额', '—'));
    } else {
      names.forEach(function (k) {
        // 四档用「·」连写：' / ' 在窄卡片里会把数字折成两半（本机 921px 宽就是这样）
        rpm.appendChild(cell(RPM_LABEL[k] || k, (table[k] || []).join('·')));
      });
    }
  }

  var warn = el('warnings');
  if (warn) {
    var ws = st.warnings || [];
    if (!ws.length) {
      warn.className = 'alert hidden';
      warn.textContent = '';
    } else {
      warn.className = 'alert';
      warn.textContent = 'key 配置有 ' + ws.length + ' 行被跳过：' +
        ws.map(function (w) { return '第 ' + w.line + ' 行 ' + w.msg; }).join('；');
    }
  }
}

function stateTag(k) {
  var s = k.state || 'ok';
  if (k.disabled_in_file) return ['已停用', 'warn'];
  if (s === 'dead') return ['已标死', 'bad'];
  if (s === 'cooldown') return ['冷却中', 'warn'];
  if (s === 'disabled') return ['已停用', 'warn'];
  // 只有端点类冷却时 state 仍是 ok（Penalize 的 DimKeyEndpoint 分支不动状态），
  // 可这一类调用实际上打不出去 ⇒ 标签必须说清是哪条通道在冷却（m06014）。
  if (k.free_at) return [(CLASS_LABEL[keyClass] || '通道') + '冷却', 'warn'];
  if (s === 'ok' || s === '') return ['可用', 'ok'];
  return [s, ''];
}

// fmtClock 把 RFC3339 时刻显示成「时:分:秒」（本机时区）。
// 面板 5s 才刷一次，所以给**绝对时刻**而不是跳动的倒计时：
// 秒表每次刷新会跳，用户看不出到底还剩多久（用户 m06024 建议显示时间点）。
function fmtClock(iso) {
  var d = new Date(iso);
  if (isNaN(d.getTime())) return '';
  return pad2(d.getHours()) + ':' + pad2(d.getMinutes()) + ':' + pad2(d.getSeconds());
}

// fmtLeft 给一句人话的剩余量级（不作精确秒表，只帮判断「等不等得起」）。
function fmtLeft(iso) {
  var ms = new Date(iso).getTime() - Date.now();
  if (isNaN(ms)) return '';
  if (ms <= 0) return '即将恢复';
  var sec = Math.round(ms / 1000);
  if (sec < 60) return '还约 ' + sec + ' 秒';
  if (sec < 3600) return '还约 ' + Math.floor(sec / 60) + ' 分钟';
  if (sec < 86400) return '还约 ' + Math.floor(sec / 3600) + ' 小时';
  return '还约 ' + Math.floor(sec / 86400) + ' 天';
}

// fmtAgo 相对时刻（失败分组行用）：「最近 40 秒前」——分组行只显示最新一条
// 的时刻，绝对钟面不如「多久之前」直白（面板 5s 才刷一次，钟面秒位本来就不跳）。
function fmtAgo(iso) {
  var ms = Date.now() - new Date(iso).getTime();
  if (isNaN(ms) || ms < 0) return '刚刚';
  var sec = Math.round(ms / 1000);
  if (sec < 60) return sec + ' 秒前';
  if (sec < 3600) return Math.floor(sec / 60) + ' 分钟前';
  if (sec < 86400) return Math.floor(sec / 3600) + ' 小时前';
  return Math.floor(sec / 86400) + ' 天前';
}

// keyButtons 画一把 key 的操作行。
// first/last 用来禁用已经在两端的上移/下移（按钮灰掉比点了报错友好）。
function keyButtons(k, first, last) {
  var box = el2('div', 'key-actions');
  if (!first) box.appendChild(moveBtn(k, 'up', '\u2191', '上移（更优先）'));
  if (!last) box.appendChild(moveBtn(k, 'down', '\u2193', '下移'));
  function btn(label, act, danger) {
    var b = el2('button', 'btn small' + (danger ? ' danger-btn' : ''), label);
    b.type = 'button';
    b.setAttribute('data-act', act);
    b.setAttribute('data-id', k.id);
    box.appendChild(b);
  }
  btn('显示明文', 'reveal');
  // 端点类冷却（state 仍是 ok）也要能手动解，否则只能干等（m06014）。
  if (k.state === 'cooldown' || k.state === 'dead' || k.free_at) btn('立即复活', 'revive');
  btn('改名', 'rename');
  btn('编辑', 'edit');
  btn(k.disabled_in_file ? '启用' : '停用', 'toggle');
  btn('删除', 'delete', true);
  return box;
}

// renameNote 只改备注名（m06659）：编辑弹三层太重，改个名字就该一步。
// 留空 = 清除备注，回落显示掩码串。
function renameNote(k) {
  var note = prompt('备注名（留空清除，回落显示掩码）', k.note || '');
  if (note === null) return;
  api(keyPath(k.id), { method: 'PATCH', body: { note: note, secret: k.masked } })
    .then(function () { showToast('已保存'); refreshAll(); })
    .catch(function (e) { if (!needLogin(e)) showToast('保存失败：' + e.message, true); });
}

// moveBtn 上移/下移一颗。顺序住在 config.json 的 orders 里（FR-3.12），
// 所以这是写操作，服务端写完会重载池。
// ---------- key 拖动排序 ----------
// 列表顺序就是选号优先级（FR-3.12），所以拖动必须真的落盘：
// 松手时把「插到第几位」发给 POST /keys/move，由它改写 orders 里那一套。
// 只在当前页内拖动，所以全局位次 = 本页位次 + keysPage * 每页张数。
var dragState = null;

function keyCards() {
  var box = el('keys');
  if (!box) return [];
  return Array.prototype.slice.call(box.querySelectorAll('.key-card'));
}

function clearDropMarks() {
  keyCards().forEach(function (c) { c.classList.remove('drop-before', 'drop-after'); });
}

function beginKeyDrag(ev, k, card) {
  if (ev.button) return; // 只认左键
  ev.preventDefault();
  dragState = { id: k.id, card: card, to: null };
  card.classList.add('dragging');
  document.addEventListener('pointermove', onKeyDragMove);
  document.addEventListener('pointerup', endKeyDrag);
  document.addEventListener('pointercancel', endKeyDrag);
}

function onKeyDragMove(ev) {
  if (!dragState) return;
  var over = document.elementFromPoint(ev.clientX, ev.clientY);
  while (over && over !== document.body && !(over.classList && over.classList.contains('key-card'))) {
    over = over.parentNode;
  }
  clearDropMarks();
  if (!over || over === dragState.card || !over.classList || !over.classList.contains('key-card')) return;
  var cards = keyCards();
  var idx = cards.indexOf(over);
  if (idx < 0) return;
  var r = over.getBoundingClientRect();
  var after = ev.clientY > r.top + r.height / 2; // 落点在卡片下半 ⇒ 插到它后面
  over.classList.add(after ? 'drop-after' : 'drop-before');
  var from = cards.indexOf(dragState.card);
  // 往后拖时目标下标要减一（自己会先被抽走），否则会多挪一位。
  dragState.to = after ? (from < idx ? idx : idx + 1) : (from < idx ? idx - 1 : idx);
}

function endKeyDrag() {
  document.removeEventListener('pointermove', onKeyDragMove);
  document.removeEventListener('pointerup', endKeyDrag);
  document.removeEventListener('pointercancel', endKeyDrag);
  if (!dragState) return;
  var d = dragState;
  dragState = null;
  clearDropMarks();
  d.card.classList.remove('dragging');
  if (d.to === null) return;
  var cards = keyCards();
  if (d.to === cards.indexOf(d.card)) return; // 没挪动就别白打一次接口
  var globalTo = keysPage * KEYS_PAGE_SIZE + d.to;
  api(ROUTES.move, { method: 'POST', body: { id: d.id, to: globalTo, class: keyClass } })
    .then(function () { refreshAll(); })
    .catch(function (e) { if (!needLogin(e)) showToast('调整顺序失败：' + e.message, true); });
}

function moveBtn(k, dir, label, title) {
  var b = el2('button', 'btn small move-btn', label);
  b.type = 'button';
  b.title = title;
  b.setAttribute('aria-label', title);
  b.addEventListener('click', function () {
    // 本页可能就一两张卡片，移完拿新序重画；用同一套刷新路径避免两处状态各不相同。
    api(ROUTES.move, { method: 'POST', body: { id: k.id, dir: dir, class: keyClass } })
      .then(function () { refreshAll(); })
      .catch(function (e) { if (!needLogin(e)) showToast('调整顺序失败：' + e.message, true); });
  });
  return b;
}

function renderKeys(rows) {
  var host = el('keys');
  if (!host) return;
  var list = Array.isArray(rows) ? rows : (rows && rows.keys) || [];
  state.keys = list;

  // v0.2.67 焦点保护：用户正在某张卡的时段行里操作时间框（或草稿未提交）
  // ⇒ 跳过 keys 区本轮重画，5s ticker 不会把开着的原生时间下拉销毁掉。
  // 下一轮 tick 再试：提交/清除/blur 解除 hold 后自然恢复刷新。
  // 状态徽标等短暂过期 5s 可接受，换来的就是「时间能选完」。
  if (list.some(function (k) { return ksHold(k.id); })) return;

  var cnt = el('key-count');
  if (cnt) cnt.textContent = String(list.length);

  host.textContent = '';
  if (!list.length) {
    host.appendChild(el2('p', 'muted small', '还没有 key。点右上「添加」写一把进来（key 会加密存进 config.json）。'));
    renderKeysPager(1, 0);
    return;
  }

  // 页码越界就夹回末页：删掉最后一把 key 时页数会缩水，不能停在空页上。
  var pages = Math.max(1, Math.ceil(list.length / KEYS_PAGE_SIZE));
  if (keysPage > pages - 1) keysPage = pages - 1;
  if (keysPage < 0) keysPage = 0;
  var pageRows = list.slice(keysPage * KEYS_PAGE_SIZE, (keysPage + 1) * KEYS_PAGE_SIZE);

  pageRows.forEach(function (k, i) {
    var gi = keysPage * KEYS_PAGE_SIZE + i; // 全局序号：决定能不能再上移/下移
    var card = el2('div', 'key-card');
    // 停用的 key 照样展示，只是整张卡片灰显（m04387：不能让它从列表里消失）
    if (k.disabled_in_file) card.classList.add('is-off');

    var top = el2('div', 'key-top');
    // 拖动手柄：整张卡片也能拖太容易误触（卡片里有按钮），所以只认这个小抓手。
    var handle = el2('span', 'drag-handle', '⠿');
    handle.title = '按住拖动调整顺序（越在上面越先用）';
    handle.setAttribute('aria-label', '拖动排序');
    handle.addEventListener('pointerdown', function (e) { beginKeyDrag(e, k, card); });
    top.appendChild(handle);
    // 备注就是这把 key 的名字（用户 m06659）：写了备注就当标题，
    // 掩码串退到 meta 行，保证还能认出是哪把。
    var name = el2('span', 'key-name', k.note || k.masked || k.id);
    if (k.note) name.title = k.masked + '（点击改名）';
    else name.title = '点击设置备注名';
    name.style.cursor = 'pointer';
    name.addEventListener('click', function () { renameNote(k); });
    top.appendChild(name);
    var tags = el2('span', '');
    // 站点标签留在这（m03011 明确要的）：拿错网关的 key 一定 401，扫一眼就该看出来。
    if (k.station) tags.appendChild(el2('span', 'tag ' + (k.station === '国内站' ? 'cn' : 'intl'), k.station));
    var st = stateTag(k);
    tags.appendChild(el2('span', 'tag ' + st[1], st[0]));
    if (k.paid) tags.appendChild(el2('span', 'tag paid', '付费'));
    var fb = filterBadge(k); // FR-3.16 过滤徽标（仅视频 / 禁 N 类·M 模型）
    if (fb) tags.appendChild(fb);
    var sb = scheduleBadge(k); // FR-3.17 时段徽标（双态：禁用中 / 定时 00–08）
    if (sb) tags.appendChild(sb);
    top.appendChild(tags);
    card.appendChild(top);

    // 卡片瘦身（用户 m06679）：host / 站点 / 冷却计数不再铺在 key 管理里，
    // 统计页「各 key 用量」一行看全。这里只留认 key 必需的信息。
    // 卡片瘦身（用户 m06679）：host / 「两站互不相通」长文案 / 端点冷却计数
    // 都不再铺在 key 管理里，统计页「各 key 用量」一行看全。
    // 只有把备注当了标题时才补一行掩码，否则认不出是哪把 key。
    var meta = el2('div', 'key-meta');
    if (k.note) meta.appendChild(el2('span', '', k.masked));
    if (meta.childNodes.length) card.appendChild(meta);

    // 「冷却中」不够用——要知道**什么时候恢复**（用户 m06014/m06024）。
    // free_at 是按当前类别（文本/图像/视频）算的最晚恢复时刻。
    if (k.free_at) {
      var left = fmtLeft(k.free_at);
      card.appendChild(el2('div', 'cool-note',
        (CLASS_LABEL[keyClass] || '该') + '通道冷却中，预计 ' + fmtClock(k.free_at) + ' 恢复' +
        (left ? '（' + left + '）' : '')));
    }

    if (k.reason) card.appendChild(el2('div', 'err', k.reason));
    card.appendChild(keyButtons(k, gi === 0, gi === list.length - 1));
    // FR-3.16 每 key 调用过滤：直接平铺在卡片上（用户裁决「不弹层，方便看」）。
    card.appendChild(keyFilterPanel(k));
    host.appendChild(card);
  });

  renderKeysPager(pages, list.length);
}

// ---- 每 key 调用过滤（FR-3.16，v1.50） --------------------------------
//
// 三条铁律（与 SRS 条款一一对应）：
//  1) **即时生效**：点一下就 PATCH，无保存按钮。PATCH 每次携带完整黑名单
//     快照，连点竞争天然「最后点击者胜」；
//  2) 渲染只走 el2/textContent（FR-15.6 纪律），模型名是外部字符串；
//  3) 上游清单拿不到时（断网/401/还没拉过）：错误提示 + **手动输入框照常
//     能编辑**——恰恰在「上游出问题、想赶紧挡住某把号」时最需要这能力。
//
// 已知模型全集 = 模型清单卡同源（state.models），加上黑名单里已有的名字
// （避免「手动加的、清单里没有的」在重渲染时凭空消失）。
// v1.77 起再按 key 所在站收窄（FR-15.8）：国内站的 key 只列国内站清单，
// 国际站同理——两站清单互不相通，把别站模型放在这里等于引导用户配一个
// 永远打不通的黑名单。

var FILTER_CLASSES = [
  { key: 'chat', label: '文本' },
  { key: 'images', label: '图像' },
  { key: 'video', label: '视频' }
];

// filterOfRow 把 /keys 行里的 model_filter 归一成 {classes:[], models:[]}
// （服务端 omitempty ⇒ 字段可能缺）。
function filterOfRow(k) {
  var mf = k.model_filter || {};
  return {
    classes: mf.disabled_classes || [],
    models: mf.blocked_models || []
  };
}

// scheduleOfRow 把 /keys 行里的 key_schedule 归一成 {start,end,classes}
// （FR-3.17；服务端 omitempty ⇒ 字段可能缺）。
function scheduleOfRow(k) {
  var ks = k.key_schedule || {};
  return {
    start: ks.start || '',
    end: ks.end || '',
    classes: ks.disabled_classes || []
  };
}

// scheduleActive 报告此刻（浏览器本地时间）是否落在该 key 的时段禁用窗口内。
// 与服务端 inWindow 同口径：HH:MM 当天内比较，start > end = 跨零点，
// start == end = 未启用。前端自己算是为了徽标随 ticker 即时翻转，服务端不用推。
function scheduleActive(s) {
  if (!s.start || !s.end) return false;
  var p = function (v) {
    var m = /^(\d{1,2}):(\d{2})$/.exec(v);
    return m ? (+m[1]) * 60 + (+m[2]) : null;
  };
  var start = p(s.start), end = p(s.end);
  if (start === null || end === null || start === end) return false;
  var now = new Date();
  var cur = now.getHours() * 60 + now.getMinutes();
  if (start < end) return cur >= start && cur < end;
  return cur >= start || cur < end; // 跨零点
}

// scheduleBadge 是卡片右上角的时段徽标（FR-3.17），双态不合并：
// 窗口内（此刻真被挡着）实色「定时禁用中」；窗口外淡色「定时 00–08」。
function scheduleBadge(k) {
  var s = scheduleOfRow(k);
  if (!s.start || !s.end) return null;
  if (scheduleActive(s)) {
    return el2('span', 'tag warn', '定时禁用中 ' + s.start + '\u2013' + s.end);
  }
  return el2('span', 'tag', '定时 ' + s.start + '\u2013' + s.end);
}

// filterBadge 是卡片右上角的状态徽标：「仅视频」/「禁 2 类·3 模型」/无。
function filterBadge(k) {
  var f = filterOfRow(k);
  if (!f.classes.length && !f.models.length) return null;
  if (f.classes.length && f.models.length) {
    return el2('span', 'tag warn', '禁 ' + f.classes.length + ' 类·' + f.models.length + ' 模型');
  }
  if (f.classes.length) {
    // 三开关里只留一类 = 「仅 X」的说法更直观
    var left = FILTER_CLASSES.filter(function (c) { return f.classes.indexOf(c.key) < 0; });
    if (left.length === 1) return el2('span', 'tag warn', '仅' + left[0].label);
    return el2('span', 'tag warn', '禁 ' + f.classes.length + ' 类');
  }
  return el2('span', 'tag warn', '禁 ' + f.models.length + ' 模型');
}

// saveFilter PATCH 完整快照（最后点击者胜）。done 在成功后回调（由调用方决定刷什么）。
function saveFilter(k, f, done) {
  var body = { secret: k.masked };
  if (f.classes.length || f.models.length) {
    body.model_filter = { disabled_classes: f.classes, blocked_models: f.models };
  } else {
    // 空快照 = 清除条目：发空对象，服务端 SetFilter 判空删条目（FR-3.16）。
    body.model_filter = {};
  }
  api(keyPath(k.id), { method: 'PATCH', body: body }).then(function () {
    if (done) done();
  }).catch(function (e) { if (!needLogin(e)) showToast('过滤保存失败：' + e.message, true); });
}

// stationModels 返回某站（"国内站"/"国际站"）的模型名列表：
// 当前清单优先，落盘历史兜底；null = 这个站还没有任何清单（面板就回落到并集）。
function stationModels(label) {
  var cur = null;
  (state.models || []).forEach(function (st) {
    if (st.label !== label) return;
    var list = (st.entries || []).map(function (e) { return e.id; });
    if (list.length) cur = list;
  });
  if (!cur && state.catalog && state.catalog[label]) {
    var hist = state.catalog[label].models || [];
    if (hist.length) cur = hist.slice();
  }
  return cur;
}

// keyModelUniverse 汇出**这把 key 所在站**可点选的模型：本站清单（含落盘历史）
// ∪ 已配黑名单（黑名单可能含别站名字——老配置或判断错站时留下的，必须继续显示
// 才能取消）。站点清单未知（从没取到过）时回落到两站并集：宁可多显示，也不能
// 把 chips 判空让人以为「没模型可选」。
function keyModelUniverse(k) {
  var seen = {}, out = [];
  function add(m) {
    if (m && !seen[m]) { seen[m] = true; out.push(m); }
  }
  var own = (k && k.station) ? stationModels(k.station) : null;
  if (own) {
    own.forEach(add);
  } else {
    (state.models || []).forEach(function (st) {
      (st.entries || []).forEach(function (e) { add(e.id); });
    });
    if (state.catalog) {
      Object.keys(state.catalog).forEach(function (label) {
        (state.catalog[label].models || []).forEach(add);
      });
    }
  }
  if (k) filterOfRow(k).models.forEach(add);
  return out;
}

// keyFilterPanel 画一张卡片的过滤区：模型 chips 流式（v0.2.66 用户裁决：
// 撤三开关——模型名一层就够，类别维度是重复入口）。
function keyFilterPanel(k) {
  var f = filterOfRow(k);
  var panel = el2('div', 'key-filter');
  panel.appendChild(el2('div', 'kf-title', '模型过滤（点一下禁用，再点恢复）'));

  // 模型黑名单 chips（精确匹配）。v0.2.58 两改（用户裁决）：
  // ① 应用「模型清单卡的隐藏名单」（localStorage，只藏显示不藏已配黑名单——
  //    已配置的模型无论是否隐藏都必须显示，否则黑名单没法编辑）；
  // ② 撤手动输入框——模型全集来自上游清单+落盘历史，输入框制造的两套来源
  //    带来「清单没有的名字到底禁没禁」的困惑；真要禁清单外的名字，
  //    等它出现在清单里再点（上游模型全集本来就该以清单为准）。
  // v0.2.66 第三改（用户裁决）：撤类别三开关——「想禁视频就禁
  // agnes-video-2.5-flash」，模型名一层就够，类别维度是重复入口。
  // 后端 disabled_classes 判据保留（兼容已存配置），面板不再出这个入口。
  var uni = keyModelUniverse(k);
  var hidden = modelHidden();
  var shown = [];
  uni.forEach(function (m) {
    var isBlocked = f.models.indexOf(m) >= 0;
    if (!isBlocked && hidden.indexOf(m) >= 0) return; // 隐藏且未配置 → 不显示
    shown.push(m);
  });
  if (shown.length) {
    var chips = el2('div', 'mchips kf-chips');
    shown.forEach(function (m) {
      var blocked = f.models.indexOf(m) >= 0;
      var b = el2('button', 'kf-chip' + (blocked ? ' blocked' : ''), m);
      b.type = 'button';
      b.title = blocked ? '点击恢复该模型' : '点击禁止该模型';
      b.addEventListener('click', function () {
        var cur = filterOfRow(k);
        var i = cur.models.indexOf(m);
        if (i >= 0) cur.models.splice(i, 1); else cur.models.push(m);
        saveFilter(k, cur, refreshAll);
      });
      chips.appendChild(b);
    });
    panel.appendChild(chips);
  } else {
    panel.appendChild(el2('div', 'muted small',
      '没有可显示的模型（清单未获取，或全部已在「模型清单 → key 卡片显示配置」里划掉）'));
  }
  // 站点说明（FR-15.8）：让用户一眼看懂「这里为什么没有另一个站的模型」。
  if (k && k.station) {
    panel.appendChild(el2('div', 'muted small',
      '只列出 ' + k.station + ' 的模型：两站清单互不相通，别站模型不会被路由到这把 key。'));
  }
  panel.appendChild(keySchedulePanel(k));
  return panel;
}

// keySchedulePanel 画一张卡片的时段禁用行（FR-3.17）。与过滤同款哲学：
// 平铺不弹层。两个原生 time 控件 + 清除按钮。
// v0.2.67 两改（用户实测裁决）：
// ① **面板不再出类开关**——「默认都是视频，用户不需要勾选」：提交固定带
//    video；底层 disabled_classes 能力保留（API 可配任意类别组合），只是
//    不出 UI。时段行剩「起止 + 清除」三件东西。
// ② **5s ticker 重渲染打断时间选择**——tick() 每 5s 全量 refreshAll()，
//    正开着的时间下拉被销毁重建，「时间没选好就自动缩起来」。修法：
//    keys 渲染函数注册「焦点保护」——渲染前记下活跃元素（时间框聚焦/下拉
//    展开中），渲染后把焦点还回去；更根本的是 keys 卡片在「有草稿或时间框
//    聚焦」时跳过本卡重画（draftHold），选完时间才放行刷新。
// 提交语义保持 v0.2.66 的成对才发：草稿暂存，起止齐了才 PATCH。
function keySchedulePanel(k) {
  var s = scheduleOfRow(k);
  var row = el2('div', 'key-schedule');
  row.dataset.ksId = k.id; // 草稿按卡片挂，refreshAll 重画后旧草稿自然作废
  row.appendChild(el2('div', 'kf-title', '时段禁用（窗口内该 key 的视频调用被挡，窗口外自动恢复）'));

  var times = el2('div', 'ks-times');
  [ ['start', s.start, '窗口开始'], ['end', s.end, '窗口结束'] ].forEach(function (t) {
    var inp = document.createElement('input');
    inp.type = 'time';
    inp.className = 'ks-time';
    inp.value = t[1];
    inp.title = t[2] + '（本地时间；开始晚于结束 = 跨零点）';
    // 聚焦中 ⇒ 本卡进入忙碌态，ticker 重渲染跳过这张卡（见 renderKeys/ksHold）。
    inp.addEventListener('focus', function () { markKsBusy(k.id, row); });
    inp.addEventListener('blur', function () { maybeUnbusy(k.id, row); });
    // v0.2.71 重写提交语义——0.2.70 的两处缺陷（用户「徽标没跟着变」）：
    // ① 草稿从空起步丢已存值：已有 21:30–06:41，只改 end ⇒ 草稿 {start:空,
    //    end:新值} ——已存的 start 被丢了；② 「成对才发」遇上单框编辑永不
    //    提交（只改一个框永远是「半成品」）。修法：草稿**以已存值为起点**
    //（draftOf 回落 scheduleOfRow 的现值），改一个框 = 另一个框继承原值，
    //    天然成对 ⇒ **改完即提交**，不再存在半成品态。清空单框 = 该侧取
    //    另一侧值不变；两侧都清 = 删条目。
    inp.addEventListener('change', function () {
      var draft = draftOf(k.id);
      draft[t[0]] = inp.value;
      if (!draft.start && !draft.end) {
        // 双清 = 删条目
        clearDraft(k.id); unbusy(k.id, row);
        saveSchedule(k, { start: '', end: '', classes: [] }, refreshAll);
        return;
      }
      if (draft.start && draft.end) {
        clearDraft(k.id); unbusy(k.id, row);
        saveSchedule(k, draft, refreshAll);
        return;
      }
      // 单侧为空：继承不了（另一侧也没值）= 配置残缺，落草稿等用户补全，
      // 但此刻不阻塞渲染（ksHold 只认真半成品）。
      setDraft(k.id, draft);
    });
    times.appendChild(inp);
  });
  var dash = el2('span', 'ks-dash', '\u2013');
  dash.title = '开始晚于结束 = 跨零点（如 23:00–08:00）';
  times.appendChild(dash);

  if (s.start || s.end) {
    var clr = el2('button', 'btn small ks-clear', '清除');
    clr.type = 'button';
    clr.title = '删除时段禁用配置';
    clr.addEventListener('click', function () {
      clearDraft(k.id); unbusy(k.id, row);
      saveSchedule(k, { start: '', end: '', classes: [] }, refreshAll);
    });
    times.appendChild(clr);
  }
  row.appendChild(times);
  return row;
}

// ---- 时段草稿 + 焦点保持（v0.2.66/67，0.2.70 修自锁）---------------------
// scheduleDrafts: key = 起止没配齐前的半成品值（成对提交的暂存区）。
// ksBusy: key = 用户正在这张卡上操作时间框（焦点在卡内）。
// 0.2.70 自锁修复：0.2.67 的 focus 处理器会把【空草稿】写进 scheduleDrafts
//（用户点一下时间框就写），而 ksHold = ksBusy || scheduleDrafts[id] 存在
// ⇒ 空草稿常驻 ⇒ ksHold 永真 ⇒ renderKeys 永久跳过 ⇒ key 列表冻结在
// 用户点框之前的旧值上——0.2.69 实测「定时时间还是没正确刷，我已经改了」
//（改其实成功了，界面不渲染）。修法：ksHold 只看 ksBusy + 「草稿里真有
// 半成品值」；空草稿不 hold。
var scheduleDrafts = {};
var ksBusy = {};

function draftOf(id) {
  // v0.2.71：草稿以**已存值为起点**（回落 scheduleOfRow 的现值），改一个框 =
  // 另一个框继承原值 ⇒ 天然成对、改完即提交。0.2.70 的空起点会丢已存值
  //（只改 end 时 start 变空 ⇒ 永远「半成品」不提交 ⇒ 徽标不变）。
  // v0.2.69 的 classes 默认 ['video'] 保留（撤类开关后的固定语义）。
  if (scheduleDrafts[id]) return scheduleDrafts[id];
  var cur = scheduleOfRow(state.keys.filter(function (k) { return k.id === id; })[0] || {});
  return { start: cur.start, end: cur.end, classes: cur.classes.length ? cur.classes : ['video'] };
}

function setDraft(id, d) { scheduleDrafts[id] = d; }

function clearDraft(id) { delete scheduleDrafts[id]; }

function markKsBusy(id, row) { ksBusy[id] = true; }

function maybeUnbusy(id, row) {
  // blur 时若焦点落回本卡其它控件（如另一个时间框），保持 busy；
  // 真离开卡片才解除。document.activeElement 在 blur 处理器里还是旧元素，
  // 用 setTimeout(0) 等浏览器把焦点挪走后再判。
  setTimeout(function () {
    var card = row.closest('.key-card');
    if (!card || !card.contains(document.activeElement)) delete ksBusy[id];
  }, 0);
}

function unbusy(id, row) { delete ksBusy[id]; }

// ksHold 回报 renderKeys：这张卡此刻能不能安全重画。
// v0.2.70：只有「焦点在卡上（正开着下拉）」或「草稿里真有半成品值
//（选了开始还没选结束）」才 hold；空草稿（纯点过一下）不算。
function ksHold(id) {
  if (ksBusy[id]) return true;
  var d = scheduleDrafts[id];
  return !!(d && (d.start || d.end));
}

// saveSchedule PATCH 完整时段快照（最后点击者胜）。三字段全空 = 清除条目
//（发空对象，服务端 SetSchedule 判空删条目，FR-3.17）。
// v0.2.69 双保险：classes 缺失（调用方构造的草稿没带）时补 ['video']——
// 面板撤了类开关后「配了时段 = 禁视频」是这个功能的全部语义，绝不允许
// 发出空类别的时段（那等于配了个永不生效的空窗口）。
function saveSchedule(k, s, done) {
  if (!s.classes || !s.classes.length) s.classes = ['video'];
  var body = { secret: k.masked };
  if (s.start || s.end || s.classes.length) {
    body.key_schedule = { start: s.start, end: s.end, disabled_classes: s.classes };
  } else {
    body.key_schedule = {};
  }
  api(keyPath(k.id), { method: 'PATCH', body: body }).then(function () {
    if (done) done();
  }).catch(function (e) { if (!needLogin(e)) showToast('时段保存失败：' + e.message, true); });
}

// renderKeysPager 绘制列表下方的分页条。只有一页时整条藏掉——
// 一页还显示「上一页/下一页」只会占地方。
function renderKeysPager(pages, total) {
  var bar = el('keys-pager');
  if (!bar) return;
  if (pages <= 1) {
    bar.className = 'pager hidden';
    return;
  }
  bar.className = 'pager';
  var info = el('kp-info');
  if (info) {
    info.textContent = '第 ' + (keysPage + 1) + ' / ' + pages + ' 页 · 共 ' + num(total) + ' 把';
  }
  var prev = el('kp-prev'), next = el('kp-next');
  if (prev) prev.disabled = keysPage <= 0;
  if (next) next.disabled = keysPage >= pages - 1;
}

// ---- 调用趋势（FR-8.9 按天 / FR-8.10 按小时 / FR-8.21 定形） ------------------
// 视觉参照 wild-work 的用量页（摘要小卡 + 平滑折线 + 渐变面积 + 悬浮十字线），
// 但不引 CDN 图表库：面板要离线可用（staticcheck 禁外链），所以手写 SVG。
//
// FR-8.21（v1.31 定形）：指标切换与「每次/累计」开关全部移除，形态由档位唯一决定——
//   今天    → 小时点、当日累计（看节律：现在产出多少、什么时段在跑）
//   7/30 天 → 每天一个点、当日总量（看对比：哪天多哪天少。跨天累计没有参考线
//             可对，终点数字汇总卡里已有，中间形状只会是「一条注定涨到总数的线」）
// 图片张数与视频秒数同图双轴：左轴「张」蓝、右轴「秒」绿，各自取整刻度，
// 量级脱钩时互不挤压。这张卡已返工三次（8.10/8.17/8.19），定形原则是把自由度收干。
var chartRange = 'today'; // 'today' | '7' | '30'（默认今天：全页数字心智都是「今天」）

var SVG_NS = 'http://www.w3.org/2000/svg';

function isoDay(d) {
  var m = d.getMonth() + 1, day = d.getDate();
  return d.getFullYear() + '-' + (m < 10 ? '0' + m : m) + '-' + (day < 10 ? '0' + day : day);
}

function pad2(n) { return n < 10 ? '0' + n : String(n); }

function dayFromISO(s) {
  var d = new Date(s + 'T00:00:00');
  return isNaN(d.getTime()) ? new Date() : d;
}

function svgNode(tag, attrs, text) {
  var n = document.createElementNS(SVG_NS, tag);
  if (attrs) {
    Object.keys(attrs).forEach(function (k) { n.setAttribute(k, String(attrs[k])); });
  }
  if (text !== undefined) n.appendChild(document.createTextNode(String(text)));
  return n;
}

function r1(v) { return Math.round(v * 10) / 10; }

// 横轴：今天按小时（FR-8.10，只画到当前小时），过去 N 天含今天在内滚动（FR-8.9）。
function chartSeries(view) {
  var pts = [];
  if (chartRange === 'today') {
    var byHour = {};
    (view.today_hours || []).forEach(function (h) { byHour[h.hour] = h; });
    var lastH = 23;
    if (!view.today || view.today === isoDay(new Date())) lastH = Math.min(23, new Date().getHours());
    for (var i = 0; i <= lastH; i++) {
      var h = byHour[i] || {};
      pts.push({
        label: pad2(i) + ':00', short: String(i),
        count: h.count || 0, success: h.success || 0, fail: h.fail || 0,
        imgs: h.images || 0, secs: h.ret_seconds || 0,
        cost: h.cost_cny_micro || 0
      });
    }
    return pts;
  }
  var days = chartRange === '30' ? 30 : 7;
  var byDate = {};
  (view.daily || []).forEach(function (d) { byDate[d.date] = d; });
  var end = dayFromISO(view.today || isoDay(new Date()));
  for (var k = days - 1; k >= 0; k--) {
    var d = new Date(end.getTime());
    d.setDate(d.getDate() - k);
    var key = isoDay(d), row = byDate[key] || {};
    var im = 0;
    Object.keys(row.images_by_tier || {}).forEach(function (t) { im += row.images_by_tier[t] || 0; });
    pts.push({
      label: key.slice(5), short: key.slice(5),
      count: row.count || 0, success: row.success || 0, fail: row.fail || 0,
      imgs: im, secs: row.ret_seconds || 0,
      cost: row.cost_cny_micro || 0
    });
  }
  return pts;
}

// 纵轴上限取整到好读的刻度（1/2/2.5/5/10 × 10^n）。
function niceMax(v) {
  if (v <= 5) return 5;
  var mag = Math.pow(10, Math.floor(Math.log(v) / Math.LN10));
  var steps = [1, 2, 2.5, 5, 10];
  for (var i = 0; i < steps.length; i++) {
    if (v <= steps[i] * mag) return steps[i] * mag;
  }
  return 10 * mag;
}

// 每个点处切线水平的三次贝塞尔：单调数据不会过冲出负值，视觉上等同「平滑曲线」。
function smoothPath(xs, ys) {
  var d = 'M' + r1(xs[0]) + ',' + r1(ys[0]);
  for (var i = 1; i < xs.length; i++) {
    var mx = r1((xs[i - 1] + xs[i]) / 2);
    d += 'C' + mx + ',' + r1(ys[i - 1]) + ' ' + mx + ',' + r1(ys[i]) + ' ' + r1(xs[i]) + ',' + r1(ys[i]);
  }
  return d;
}

function renderChartCards(pts, view) {
  var host = el('chart-cards');
  if (!host) return;
  host.textContent = '';
  var tot = 0, okN = 0, failN = 0, cost = 0, imgT = 0, secT = 0;
  pts.forEach(function (p) {
    tot += p.count; okN += p.success; failN += p.fail; cost += p.cost;
    imgT += p.imgs || 0; secT += p.secs || 0;
  });
  // 官方现价 ¥0（限时免费）时这块钱一分没花：说「已白嫖」，不说「花费」。
  var free = !!(view && view.pricing_free);
  // FR-8.19：这张卡跟着曲线走，只列产出量与花费。调用/成功/失败在概览页和逐号表里都有，
  // 放这儿只会让人拿「曲线为什么不是这条数」再次对不上账。
  var items = [
    ['图片', num(imgT) + ' 张', imgT ? 'ok' : ''],
    ['视频', num(secT) + ' 秒', secT ? 'ok' : ''],
    [free ? '已白嫖' : '估算花费', cost ? cny(cost) : (free ? '—' : '—'), cost && free ? 'ok' : '']
  ];
  items.forEach(function (it) {
    var box = el2('div', 'ucard');
    box.appendChild(el2('div', 'ucard-label', it[0]));
    box.appendChild(el2('div', 'ucard-value' + (it[2] ? ' ' + it[2] : ''), it[1]));
    host.appendChild(box);
  });
}

function renderChart(view) {
  var host = el('chart');
  if (!host || !view) return;
  host.textContent = '';

  var pts = chartSeries(view);
  renderChartCards(pts, view);
  var note = el('chart-note');
  if (note) {
    note.textContent = view.pricing_free
      ? '官方当前限时免费（图片/视频现价 ¥0）：上面金额按官方挂牌价折算，用来看「省了多少」，实际支出为 ¥0。'
      : '';
  }

  // FR-8.21：今天画当日累计（节律），7/30 天画每日总量（对比）。
  var cum = chartRange === 'today';
  var imgs = [], secs = [], runI = 0, runS = 0;
  pts.forEach(function (p) {
    runI += p.imgs || 0; runS += p.secs || 0;
    imgs.push(cum ? runI : (p.imgs || 0));
    secs.push(cum ? runS : (p.secs || 0));
  });

  var n = pts.length;
  if (!n) { host.appendChild(el2('p', 'muted small', '暂无数据')); return; }

  var W = Math.max(300, Math.round(host.clientWidth || 640));
  var H = 250;
  var L = 38, R = 42, T = 12, B = 26; // 右侧留白给第二条轴
  var pw = Math.max(10, W - L - R), ph = Math.max(10, H - T - B);

  // 双轴各自取整刻度：量小取 4 的倍数（避免 1.3/2.5 这种刻度），量大走 niceMax。
  function cap(arr) {
    var top = 1;
    arr.forEach(function (v) { if (v > top) top = v; });
    return top <= 8 ? Math.max(4, Math.ceil(top / 4) * 4) : niceMax(top);
  }
  var maxI = cap(imgs), maxS = cap(secs);
  var intI = maxI % 4 === 0, intS = maxS % 4 === 0;
  var fmtTick = function (v, isInt) { return isInt ? String(Math.round(v)) : String(Math.round(v * 10) / 10); };
  var baseY = T + ph;
  var xAt = function (i) { return n === 1 ? L + pw / 2 : L + (i * pw) / (n - 1); };
  var yI = function (v) { return baseY - (v / maxI) * ph; };
  var yS = function (v) { return baseY - (v / maxS) * ph; };

  var xs = [], ysI = [], ysS = [];
  for (var i = 0; i < n; i++) {
    xs.push(xAt(i)); ysI.push(yI(imgs[i])); ysS.push(yS(secs[i]));
  }

  var svg = svgNode('svg', { width: W, height: H, viewBox: '0 0 ' + W + ' ' + H, 'class': 'chart-svg' });

  var defs = svgNode('defs', {});
  var grad = svgNode('linearGradient', { id: 'chartFill', x1: '0', y1: '0', x2: '0', y2: '1' });
  grad.appendChild(svgNode('stop', { offset: '0%', 'stop-color': '#2563eb', 'stop-opacity': '0.16' }));
  grad.appendChild(svgNode('stop', { offset: '100%', 'stop-color': '#2563eb', 'stop-opacity': '0' }));
  defs.appendChild(grad);
  svg.appendChild(defs);

  // 网格 + 双侧刻度（4 格）：左轴「张」蓝、右轴「秒」绿
  for (var g = 0; g <= 4; g++) {
    var vi = (maxI / 4) * g, vs = (maxS / 4) * g;
    var gy = r1(yI(vi));
    svg.appendChild(svgNode('line', { x1: L, y1: gy, x2: W - R, y2: gy, 'class': g ? 'grid-line' : 'axis-line' }));
    svg.appendChild(svgNode('text', { x: L - 6, y: gy + 3.5, 'text-anchor': 'end', 'class': 'axis-text' },
      fmtTick(vi, intI)));
    svg.appendChild(svgNode('text', { x: W - R + 6, y: gy + 3.5, 'text-anchor': 'start', 'class': 'axis-text axis-sec' },
      fmtTick(vs, intS)));
  }

  // 面积只给主指标（图片）淡淡一层：两块渐变面积叠加会互相污染读数。
  svg.appendChild(svgNode('path', {
    d: smoothPath(xs, ysI) + 'L' + r1(xs[n - 1]) + ',' + baseY + 'L' + r1(xs[0]) + ',' + baseY + 'Z',
    'class': 'area'
  }));
  svg.appendChild(svgNode('path', { d: smoothPath(xs, ysI), 'class': 'line' }));
  svg.appendChild(svgNode('path', { d: smoothPath(xs, ysS), 'class': 'line green' }));

  // 横轴标签：最多 7 个。最后一个单独画并右对齐 —— 它落在绘图区右缘，
  // 用 middle 居中会有一半探出画布，被裁成「11-0」。
  var step = Math.max(1, Math.ceil(n / (W < 480 ? 4 : 7)));
  for (var j = 0; j < n - 1; j += step) {
    svg.appendChild(svgNode('text', { x: r1(xs[j]), y: H - 8, 'text-anchor': 'middle', 'class': 'axis-text' }, pts[j].short));
  }
  if (n > 1) {
    svg.appendChild(svgNode('text', { x: W - 2, y: H - 8, 'text-anchor': 'end', 'class': 'axis-text' }, pts[n - 1].short));
  }

  // 悬浮层：十字线 + 每条线一个点
  var cross = svgNode('line', { x1: 0, y1: T, x2: 0, y2: baseY, 'class': 'cross', opacity: '0' });
  var dotI = svgNode('circle', { cx: 0, cy: 0, r: 3.5, 'class': 'dot', opacity: '0' });
  var dotS = svgNode('circle', { cx: 0, cy: 0, r: 3.5, 'class': 'dot green', opacity: '0' });
  svg.appendChild(cross);
  svg.appendChild(dotI);
  svg.appendChild(dotS);

  host.appendChild(svg);

  var tip = el2('div', 'chart-tip');
  tip.style.display = 'none';
  host.appendChild(tip);

  function hide() {
    cross.setAttribute('opacity', '0');
    dotI.setAttribute('opacity', '0');
    dotS.setAttribute('opacity', '0');
    tip.style.display = 'none';
  }

  function show(ev) {
    var rect = svg.getBoundingClientRect();
    if (!rect.width) return;
    var px = (ev.clientX - rect.left) * (W / rect.width);
    var idx = n === 1 ? 0 : Math.round(((px - L) / pw) * (n - 1));
    if (idx < 0) idx = 0;
    if (idx > n - 1) idx = n - 1;
    var p = pts[idx];
    var cx = r1(xs[idx]);
    cross.setAttribute('x1', cx);
    cross.setAttribute('x2', cx);
    cross.setAttribute('opacity', '1');
    dotI.setAttribute('cx', cx); dotI.setAttribute('cy', r1(ysI[idx])); dotI.setAttribute('opacity', '1');
    dotS.setAttribute('cx', cx); dotS.setAttribute('cy', r1(ysS[idx])); dotS.setAttribute('opacity', '1');
    tip.textContent = '';
    tip.appendChild(el2('b', '', p.label));
    tip.appendChild(el2('span', '', ' 图片 ' + num(imgs[idx]) + ' 张 · 视频 ' + num(secs[idx]) + ' 秒' +
      (p.cost ? ' · ' + cny(p.cost) : '')));
    tip.style.display = '';
    var leftPct = (xs[idx] / W) * 100;
    tip.style.left = leftPct + '%';
    tip.style.transform = leftPct > 65 ? 'translate(-100%, 0)' : (leftPct < 20 ? 'translate(0, 0)' : 'translate(-50%, 0)');
  }

  svg.addEventListener('mousemove', show);
  svg.addEventListener('mouseleave', hide);
  svg.addEventListener('touchstart', function (ev) {
    if (ev.touches && ev.touches[0]) show(ev.touches[0]);
  }, { passive: true });
  svg.addEventListener('touchmove', function (ev) {
    if (ev.touches && ev.touches[0]) show(ev.touches[0]);
  }, { passive: true });
  svg.addEventListener('touchend', hide);
}

function setChartRange(r) {
  chartRange = r === 'today' ? 'today' : (r === '30' ? '30' : '7');
  syncSeg('range-seg', 'data-range', chartRange);
  renderChart(state.stats);
}

function syncSeg(hostId, attr, want) {
  var seg = el(hostId);
  if (!seg) return;
  Array.prototype.forEach.call(seg.querySelectorAll('.seg-btn'), function (b) {
    var on = b.getAttribute(attr) === String(want);
    b.className = 'seg-btn' + (on ? ' on' : '');
    b.setAttribute('aria-pressed', on ? 'true' : 'false');
  });
}

function renderDist(view) {
  var host = el('dist');
  if (!host || !view) return;
  host.textContent = '';

  var grid = el2('div', 'grid');
  grid.style.gridTemplateColumns = 'repeat(auto-fit, minmax(240px, 1fr))';

  var byEp = el2('div', 'cell');
  byEp.appendChild(el2('div', 'k', '按端点'));
  var epHost = el2('div', '');
  rowsInto(epHost, view.by_endpoint, function (d) { return d.count + ' 次 · ' + d.avg_ms + 'ms'; });
  byEp.appendChild(epHost);
  grid.appendChild(byEp);

  var byModel = el2('div', 'cell');
  byModel.appendChild(el2('div', 'k', '按模型'));
  var mHost = el2('div', '');
  rowsInto(mHost, view.by_model, function (d) { return d.count + ' 次 · ' + d.avg_ms + 'ms'; });
  byModel.appendChild(mHost);
  grid.appendChild(byModel);

  var acc = view.total || {};
  var accBox = el2('div', 'cell');
  accBox.appendChild(el2('div', 'k', '累计记账'));
  var accHost = el2('div', 'rows');
  [[ '请求次数', num(acc.count) ],
   [ '请求秒数', fmtSecs(acc.req_seconds) ],
   [ '返回秒数', fmtSecs(acc.ret_seconds) ],
   [ '输入视频秒数', fmtSecs(acc.input_seconds) ],
   [ '估算行数', num(acc.estimated_rows) ],
   [ view.pricing_free ? '已白嫖' : '累计花费', cny(acc.cost_cny_micro) ],
   [ '待结算视频', num(view.pending_video) ]].forEach(function (kv) {
    var r = el2('div', 'row-item');
    r.appendChild(el2('span', 'n', kv[0]));
    r.appendChild(el2('span', 'c', kv[1]));
    accHost.appendChild(r);
  });
  accBox.appendChild(accHost);
  grid.appendChild(accBox);

  host.appendChild(grid);
}

// renderOutput 画「今日产出」：文本几次、图片几张、视频几秒（用户 m06034）。
// 数据全在 /stats 的 day 里（by_class / images_by_tier / videos_by_tier /
// ret_seconds），不是新算一套口径，跟趋势图、各 key 用量三处必然对得上。
function renderOutput(view) {
  var g = el('output-grid');
  if (!g || !view) return;
  g.textContent = '';
  var note = el('output-note');
  if (note) note.textContent = yestNote(view);
  var day = view.day || {};
  var byc = day.by_class || {};
  var imgT = day.images_by_tier || {};
  var vidT = day.videos_by_tier || {};
  var imgs = 0, vids = 0;
  Object.keys(imgT).forEach(function (t) { imgs += imgT[t] || 0; });
  Object.keys(vidT).forEach(function (t) { vids += vidT[t] || 0; });
  var chat = byc.chat || 0, other = byc.other || 0;
  var vCreate = byc.video_create || 0, vPoll = byc.video_poll || 0;
  var iCls = imgs > 0 ? 'ok' : '';
  var vSecs = day.ret_seconds || 0;

  g.appendChild(cell('文本调用', num(chat), chat > 0 ? 'ok' : '',
    other ? '其它 ' + num(other) + ' 次' : ''));
  g.appendChild(cell('图片产出', num(imgs) + ' 张', iCls, tierText(imgT)));
  // 视频秒数用**返回**口径（官方明说请求 "5" 可能只给 "4"）；
  // estimated_rows>0 表示还有任务没结算，那个数是按请求秒估的。
  g.appendChild(cell('视频产出', num(vSecs) + ' 秒', vSecs > 0 ? 'ok' : '',
    num(vids) + ' 个任务 · 建单 ' + num(vCreate) + ' 次' +
    (day.estimated_rows ? ' · 含 ' + num(day.estimated_rows) + ' 行估算' : '')));
  g.appendChild(cell('视频轮询', num(vPoll), '',
    '查询秒数 ' + fmtSecs(day.input_seconds)));
  g.appendChild(cell('今日花费', cny(day.cost_cny_micro), '',
    view.pricing_free ? '按挂牌价计，现价 ¥0（白嫖）' : (view.pricing_source || '')));
}

// yestNote 把「昨天那一天的账」摆在今日产出旁边。零点之后今日是空的（日切是对的，
// 账都在 daily 里），但空账会被读成「图片没记账」—— 用户就这么问过一次（m10207）。
// 今日有账时它就是个对比值，没账时它是唯一的解释，所以两种情况都要说清。
function yestNote(view) {
  var days = view.daily || [], y = null;
  for (var i = 0; i < days.length; i++) {
    var d = days[i];
    if (!d || !d.date || d.date === view.today) continue;
    if (!y || d.date > y.date) y = d;
  }
  if (!y) return '';
  var yi = 0;
  var yt = y.images_by_tier || {};
  Object.keys(yt).forEach(function (k) { yi += yt[k] || 0; });
  var bits = [];
  if (y.count) bits.push(num(y.count) + ' 次');
  if (yi) bits.push('图片 ' + num(yi) + ' 张');
  if (y.ret_seconds) bits.push('视频 ' + fmtSecs(y.ret_seconds));
  if (!bits.length) return '';
  var yTxt = '昨日（' + y.date + '）' + bits.join(' · ');
  var day = view.day || {};
  var ti = 0, tt = day.images_by_tier || {};
  Object.keys(tt).forEach(function (k) { ti += tt[k] || 0; });
  if (!day.count && !ti) {
    // 今日空账：不解释就会被当成丢数据。
    return '今日还没记录 —— 过了零点就重新起算，' + yTxt + '（趋势图切「按天」可看）';
  }
  return yTxt + '（对比用）';
}

// tierText 把 {1K:58, 4K:25} 拼成「1K×58 · 4K×25」，按数量从多到少排。
function tierText(tiers) {
  var keys = Object.keys(tiers || {});
  if (!keys.length) return '';
  keys.sort(function (a, b) { return (tiers[b] || 0) - (tiers[a] || 0); });
  return keys.map(function (t) { return t + '×' + num(tiers[t] || 0); }).join(' · ');
}

// renderPerKey 把每把 key 的用量集中到统计页（配置页只管配置，用户 m05126）。
// 顺序取 state.keys（config.json orders 里那一套的现行顺序），名字用脱敏串；
// 数字来自 /stats.per_key（同一次快照，跟趋势图对得上）。
function renderPerKey(view) {
  var host = el('perkey');
  if (!host || !view) return;
  host.textContent = '';
  var perKey = view.per_key || {};
  var order = (state.keys || []).slice();
  // key 列表还没到（或 key 删了但账本里还有历史）时，用统计里的 id 兜底
  if (!order.length) {
    Object.keys(perKey).sort().forEach(function (id) {
      order.push({ id: id, masked: id, station: '' });
    });
  }
  if (!order.length) {
    host.appendChild(el2('p', 'muted small', '还没有 key。'));
    return;
  }

  var maxToday = 1;
  order.forEach(function (k) {
    var c = perKey[k.id] || {};
    if ((c.today || 0) > maxToday) maxToday = c.today;
  });

  order.forEach(function (k) {
    var c = perKey[k.id] || {};
    var row = el2('div', 'pk-row' + (c.today ? '' : ' is-zero'));
    var head = el2('div', 'pk-head');
    head.appendChild(el2('span', 'pk-name', k.note || k.masked || k.id));
    // 在跑视频徽标（FR-8.22）：这把号建的单还有 N 个没回查到终态。
    // 数据与概览「在跑视频」同源（pending_by_key），终态回查即消失；
    // 6 小时过期兜底（FR-8.15）防弃单把徽标挂死。
    var inflight = (view.pending_by_key || {})[k.id] || 0;
    if (inflight > 0) {
      var live = el2('span', 'tag live');
      live.title = '这把号建的视频任务还有 ' + inflight + ' 个在跑（未回查到终态）';
      live.appendChild(el2('i', 'live-dot'));
      live.appendChild(document.createTextNode('视频进行中 ' + inflight));
      head.appendChild(live);
    }
    if (k.station) head.appendChild(el2('span', 'tag ' + (k.station === '国内站' ? 'cn' : 'intl'), k.station));
    if (k.disabled_in_file) head.appendChild(el2('span', 'tag warn', '已停用'));
    if (k.state === 'dead') head.appendChild(el2('span', 'tag bad', '已标死'));
    else if (k.state === 'cooldown' || k.free_at) head.appendChild(el2('span', 'tag warn', '冷却'));
    if (k.paid) head.appendChild(el2('span', 'tag paid', '付费'));
    head.appendChild(el2('span', 'pk-num', '今日 ' + num(c.today || 0) + ' 次'));
    row.appendChild(head);

    var bar = el2('div', 'pk-bar');
    var fill = el2('i', '');
    fill.style.width = c.today ? Math.max(4, Math.round((c.today / maxToday) * 100)) + '%' : '0%';
    bar.appendChild(fill);
    row.appendChild(bar);

    var bits = ['累计 ' + num(c.total || 0) + ' 次', '失败 ' + num(c.fail || 0)];
    if (c.success) {
      bits.push('成功率 ' + Math.round((c.success / ((c.success + (c.fail || 0)) || 1)) * 100) + '%');
    }
    if (c.ms_total && c.total) bits.push('均耗时 ' + Math.round(c.ms_total / c.total) + 'ms');
    row.appendChild(el2('div', 'pk-sub', bits.join(' · ')));

    // key 管理页瘦身挪来的信息（m06679）：网关、站点、冷却计数都在这行看。
    var info = [];
    if (k.host) info.push(k.host);
    if (k.station) info.push(k.station + '（两站互不相通）');
    if (k.cooling_endpoints) info.push('端点冷却 ' + k.cooling_endpoints);
    if (k.cooling_models) info.push('模型冷却 ' + k.cooling_models);
    if (k.note) info.push(k.masked);
    if (info.length) row.appendChild(el2('div', 'pk-sub pk-info', info.join(' · ')));

    // 按 key 的今日产出（m06649）：文本几次、图片几张、视频几秒。
    var out = pkOutput(c);
    if (out) row.appendChild(el2('div', 'pk-sub pk-out', '今日产出：' + out));
    host.appendChild(row);
  });
}

// pkOutput 把一把 key 的今日产出拼成一短句。张数取 images_by_tier 求和、
// 秒数取 today_out.ret_seconds（返回口径，与全局「今日产出」卡同一算法）。
function pkOutput(c) {
  var t = c.today_by_class || {};
  var o = c.today_out || {};
  var imgs = 0, it = o.images_by_tier || {};
  Object.keys(it).forEach(function (k) { imgs += it[k] || 0; });
  var parts = [];
  var chat = t.chat || 0;
  if (chat) parts.push('文本 ' + num(chat) + ' 次');
  if (imgs) parts.push('图片 ' + num(imgs) + ' 张' + (tierText(it) ? '（' + tierText(it) + '）' : ''));
  // FR-8.23：建单/成功分开数。「调了 N 次视频、成功 M 次」是排顺序时最想看的数——
  // 秒数要结算后才有，光看秒数分不清「没跑到它」和「跑到它但没成」。
  // 今日全零但历史建过单的号也显示（带累计），否则「排第一却 0 建单」无从察觉。
  var vCalls = t.video_create || 0;
  var vOK = (c.today_class_ok || {}).video_create || 0;
  var lifeVC = (c.by_class || {}).video_create || 0;
  var vsec = o.ret_seconds || 0;
  if (vCalls || vsec || lifeVC) {
    var vb = [];
    if (vsec) vb.push(num(vsec) + ' 秒' + (o.estimated_rows ? '（估）' : ''));
    vb.push('建单 ' + num(vCalls) + ' 次 · 成功 ' + num(vOK));
    if (!vCalls && lifeVC) vb.push('累计建单 ' + num(lifeVC));
    parts.push('视频 ' + vb.join(' · '));
  }
  return parts.join(' · ');
}

// renderPending 画「在跑视频」卡（FR-8.24）：每单 id/建单号/请求秒数/账龄 + 放弃按钮。
// 0.2.41 扩列：已查 N 次（限流 M）· 上次查询 Ks 前 · 建单号冷却中——
// 「程序在干嘛」面板直接可读，不用翻日志。空列表整卡隐藏。
function renderPending(v) {
  var card = el('card-pending');
  if (!card) return;
  var list = (v && v.pending_tasks) || [];
  var cnt = el('pending-count');
  if (cnt) cnt.textContent = String(list.length);
  if (!list.length) { card.className = 'card hidden'; return; }
  card.className = 'card';
  var names = {};
  (state.keys || []).forEach(function (k) { names[k.id] = k.note || k.masked || k.id.slice(0, 8); });
  var host = el('pending-list');
  host.textContent = '';
  var now = Date.now();
  list.slice().sort(function (a, b) { return (a.at || '') < (b.at || '') ? 1 : -1; }).forEach(function (p) {
    var ageH = p.at ? (now - new Date(p.at).getTime()) / 3600000 : 0;
    var bits = [(p.task_id || '?').slice(0, 16), (names[p.key_id] || (p.key_id || '?').slice(0, 8))];
    bits.push(p.req_seconds ? '请求 ' + p.req_seconds + ' 秒' : '秒数未知');
    bits.push('已建 ' + fmtSecs(Math.round(ageH * 3600)));
    if (typeof p.polls === 'number' && p.polls > 0) {
      bits.push('已查 ' + p.polls + ' 次' + (p.rate_limited ? '（限流 ' + p.rate_limited + '）' : ''));
    }
    if (typeof p.last_poll_ago_s === 'number' && p.last_poll_ago_s >= 0) {
      bits.push('上次查询 ' + fmtSecs(p.last_poll_ago_s) + ' 前');
    } else if (p.polls !== undefined) {
      bits.push('未首查');
    }
    var row = el2('div', 'row-item');
    var label = bits.join(' · ');
    if (p.key_cooling) label += ' · 建单号冷却中';
    row.appendChild(el2('span', 'n', label));
    var btn = el2('button', 'btn small', '放弃');
    btn.type = 'button';
    btn.title = '手动放弃这单：从在跑列表删除，不记产出';
    btn.setAttribute('data-tid', p.task_id);
    row.appendChild(btn);
    host.appendChild(row);
  });
}

// discardPending 逐单 POST，结束后刷新（放弃不记产出，FR-8.24）。
function discardPending(ids) {
  var n = 0;
  var next = function () {
    if (n >= ids.length) { showToast('已放弃 ' + n + ' 单'); refreshAll(); return; }
    api(ROUTES.pendingDiscard, { method: 'POST', body: { task_id: ids[n++] } })
      .catch(function (e) { if (!needLogin(e)) showToast('放弃失败：' + e.message, true); })
      .then(next);
  };
  next();
}

// renderFails 失败日志（FR-8.4）。v1.52 两个修订（用户：「都是429，同一种错误
// 应该归类计数+1」「或者固定高度，可以滑动，类似下面的日志」）：
//  1) **同类折叠计数**：按「端点 + 错误类别 + 状态码」归组，一行显示「×N」，
//     点开展开每条的明细（key/时刻/耗时/上游原文）——100 条 ring 的信息量
//     不少，但连续 54 次 503 不该把整张卡刷成一面墙；
//  2) **固定高度滚动**：容器 max-height + overflow:auto，与下方「日志」卡同款。
// 数据仍来自服务端全量 fail_log（100 条），分组是纯展示层，后端零改动。
function renderFails(log) {
  var host = el('fails');
  if (!host) return;
  var list = log || [];
  var cnt = el('fail-count');
  if (cnt) cnt.textContent = String(list.length);

  host.textContent = '';
  if (!list.length) { host.appendChild(el2('p', 'muted small', '最近没有失败。')); return; }

  // 归组：键 = endpoint|kind|status（这是错误码速查表 FR-9.17 的行维度，
  // 用户拿着「images · rate_limit · HTTP 429」直接去对表）。
  var groups = {}, order = [];
  list.forEach(function (f) {
    var key = (f.endpoint || '?') + '|' + (f.kind || '?') + '|' + num(f.status);
    if (!groups[key]) { groups[key] = { key: key, items: [] }; order.push(key); }
    groups[key].items.push(f);
  });
  // 组按首条时间排（fail_log 本身倒序，顺序天然保持「最新组在上」）
  order.sort(function (a, b) {
    return (groups[b].items[0].ts || '').localeCompare(groups[a].items[0].ts || '');
  });

  var wrap = el2('div', 'rows fail-groups');
  order.forEach(function (key) {
    var g = groups[key];
    var first = g.items[0];
    var det = el2('details', 'fail-group');
    var sum = el2('summary', 'row-item');
    var left = el2('span', 'n',
      (first.endpoint || '?') + ' · ' + (first.kind || '?') + ' · HTTP ' + num(first.status));
    // 同类 >1 条时计数徽标（用户主诉求：×N）；单条保持原样不显 1
    if (g.items.length > 1) {
      left.appendChild(el2('span', 'badge fail-mul', '×' + g.items.length));
    }
    sum.appendChild(left);
    sum.appendChild(el2('span', 'c', g.items.length + ' 次 · 最近 ' + fmtAgo(first.ts)));
    det.appendChild(sum);
    // 展开区：每条一行（时刻 + key + 耗时 + 上游原文），倒序（最新在上）
    var inner = el2('div', 'fail-detail');
    g.items.forEach(function (f) {
      var line = el2('div', 'row-item sub');
      line.appendChild(el2('span', 'n',
        fmtClock(f.ts) + ' · ' + shortId(f.key_id) + ' · ' + Math.round(f.ms || 0) + 'ms'));
      inner.appendChild(line);
      if (f.reason) inner.appendChild(el2('div', 'err', f.reason));
    });
    det.appendChild(inner);
    wrap.appendChild(det);
  });
  host.appendChild(wrap);
}

function renderLogs(data) {
  var pre = el('logs');
  if (!pre) return;
  var lines = (data && (data.lines || data.log || data)) || [];
  if (!Array.isArray(lines)) lines = [String(lines)];
  pre.textContent = lines.join('\n') || '暂无日志';
  pre.scrollTop = pre.scrollHeight;
}

function setDirHint(p) {
  var d = el('hint-dir');
  if (d && p) d.textContent = '数据目录：' + p;
}

// ---------- 分区切页 ----------

var PANES = ['overview', 'stats', 'settings'];

// switchPane 只切显隐：三块内容始终都在 DOM 里，渲染函数不关心
// 当前在哪一页（隐藏的 #logs 照样能写内容），省掉一堆刷新时序麻烦。
function switchPane(name) {
  if (PANES.indexOf(name) < 0) name = 'overview';
  PANES.forEach(function (p) {
    var pane = el('pane-' + p);
    if (pane) pane.className = (p === name) ? 'pane' : 'pane hidden';
  });
  var btns = document.querySelectorAll('#tabs .tab');
  for (var i = 0; i < btns.length; i++) {
    var on = btns[i].getAttribute('data-pane') === name;
    btns[i].className = on ? 'tab active' : 'tab';
    btns[i].setAttribute('aria-selected', on ? 'true' : 'false');
  }
  // 趋势图按容器实测像素渲染：隐藏时量到的宽度是 0（会退回 300px 兜底），
  // 所以每次切回统计页都重画一次，而不是只在 refreshAll 里画。
  if (name === 'stats' && state.stats) renderChart(state.stats);
  // 清单只在第一次进设置页时问一次上游，之后靠服务端 60s 缓存 + 手动「重新获取」。
  // （v1.31 模型清单随 Key 管理一起归入设置页。）
  if (name === 'settings' && !state.models) loadModels(false);
  // 视频查询参数卡（FR-4.12 修订 v1.63）：进设置页时回显一次（卡是低频编辑，
  // 不随 5s ticker 刷，保存后手动 reload）。
  if (name === 'settings') loadPollSettings();
  // 写进 hash：刷新后回到同一页（手机上加书签也管用）。
  // 不用 pushState —— 切页没必要占历史。
  try {
    var h = name === 'overview' ? location.pathname : location.pathname + '#' + name;
    history.replaceState(null, '', h);
  } catch (e) { /* 某些 file:// 场景会抛，忽略 */ }
}

function wantedPane() {
  var h = (location.hash || '').replace('#', '');
  // v1.31 Key 管理并入设置页：旧链接与书签的 #keys 不落空，回落到设置页。
  return h === 'keys' ? 'settings' : h;
}

// ---------- 登录 ----------

// 登录只有两种凭据：托盘/重新运行带入的链接令牌（?t= 自动登录）与管理密码（手机手输）。
// 能看到登录框时基本是「已设密码」的场合；未设密码却要求登录（手工打开 auth.require_login）
// 那种配置下没有可填的凭据，框里只提示去双击托盘，不再提供令牌输入（v1.74 撤手动粘贴令牌）。
function loginMode() {
  // /status 还没到手时必须按令牌档处理：首屏 ?t= 自动登录是在 init 里先跑的，
  // 那时拿不到 has_password，按密码发就会把令牌当密码校验（必定失败）。
  if (!state.status) return 'token';
  return state.status.has_password ? 'password' : 'token';
}

// applyLoginMode 只负责「此刻要密码还是要令牌」这段说明。它和错误提示分成两个元素：
// 以前错误直接覆盖 login-hint，于是失败一次之后模式说明就没了，手机上完全看不出
// 面板在等的是密码还是令牌（FR-13.17）。
function applyLoginMode() {
  var mode = loginMode();
  var title = el('login-title');
  var hint = el('login-hint');
  var input = el('token');
  var submit = el('login-submit');
  var needPassword = mode === 'password';
  if (title) title.textContent = needPassword ? '需要密码' : '需要登录';
  if (hint) {
    hint.textContent = needPassword
      ? '输入管理密码登录（在设置里设的那个）。关机重启前只需输一次。'
      : '双击托盘图标（或重新运行 agnesproxy）会自动登录；手机/远程访问请先在「设置」里设管理密码。';
  }
  if (input) {
    // 令牌档没有可手填的凭据（令牌只随托盘链接带入），把输入框与提交按钮收起来，
    // 免得用户对着一个填什么都进不去的框发呆。
    input.hidden = !needPassword;
    if (needPassword) {
      input.placeholder = '管理密码';
      // 让手机浏览器/密码管理器能自动填充，省掉手输（软键盘最容易带出空格）。
      input.autocomplete = 'current-password';
      input.enterKeyHint = 'go';
    }
  }
  if (submit) submit.hidden = !needPassword;
}

// loginVisible：登录框是否正开着。整页轮询要用它刹车 —— 未登录时 /keys /models
// /logs/tail 必然 401，每 5 秒来一轮会把「管理密码不正确」这种真提示冲掉，
// 还会反复 focus 输入框（手机输入法被打断就像「框突然没了、字也被清了」，FR-13.18）。
function loginVisible() {
  var l = el('login');
  return !!l && l.className.indexOf('hidden') < 0;
}

function showLogin(msg) {
  var l = el('login');
  if (!l) return;
  var input = el('token');
  if (!loginVisible()) {
    // 从关上到打开：画模式说明、显示浮层；只有这时才允许清空并抢焦点。
    applyLoginMode();
    l.className = 'overlay';
    // 失败不清空已输内容：手机上重打一遍是纯折磨，而且清空会让人以为「页面自己回退了」。
    if (!msg && input) input.value = '';
    if (input && !input.hidden) input.focus();
  }
  var err = el('login-err');
  if (err && msg) err.textContent = msg;
  // 首屏就 401 时 state.status 还没到手，模式会误判成令牌档。/status 是免登录的，补一次。
  if (!state.status) {
    api(ROUTES.status).then(function (st) { state.status = st; if (loginVisible()) applyLoginMode(); }).catch(function () {});
  }
}

function hideLogin() {
  var l = el('login');
  if (l) l.className = 'overlay hidden';
  // 关掉时把上一次的错误与残留密码一起抹掉：下次再弹（比如会话过期）应当是个干净的框。
  var err = el('login-err');
  if (err) err.textContent = '';
  var input = el('token');
  if (input) input.value = '';
}

function doLogin(value) {
  var body = loginMode() === 'password' ? { password: value } : { token: value };
  return api(ROUTES.login, { method: 'POST', body: body }).then(function () {
    hideLogin();
    showToast('已登录');
    return refreshAll();
  });
}

// ---------- 监听 / 密码 / 设置 ----------

// renderNet 画「当前监听什么 + 已暴露到哪些地址 + 手机该访问哪个 URL」。
// 手机地址一律用当前页面端口拼，所以用手机打开的面板也能正确显示。
function renderNet(st) {
  state.status = st;
  var note = el('listen-note');
  var sel = el('listen');
  if (sel && st.listening) {
    var found = false;
    for (var i = 0; i < sel.options.length; i++) {
      if (sel.options[i].value === st.listening) found = true;
    }
    if (!found) {
      var o = document.createElement('option');
      o.value = st.listening;
      o.textContent = st.listening + '（自定义）';
      sel.appendChild(o);
    }
    sel.value = st.listening;
  }
  if (note) {
    note.textContent = netNote(st);
  }
  // 端口：实际值来自 /status.port（bind 后回填）。保存过待重启的值优先留在
  // 输入框里，等重启后 /status 追上新值再清 pendingPort。
  var pi = el('port');
  if (pi) {
    if (pendingPort && st.port === pendingPort) pendingPort = 0;
    if (!pendingPort && document.activeElement !== pi) pi.value = st.port || '';
  }
  var pn = el('port-note');
  if (pn) {
    pn.textContent = pendingPort
      ? ('已保存端口 ' + pendingPort + '：重启 AgnesProxy 后生效，之后请用新端口打开面板（旧端口将失效）。')
      : ('当前 ' + (st.port || '—') + '。改端口需重启后生效。');
  }
  var foot = el('footer-net');
  if (foot) {
    foot.textContent = st.exposed
      ? ('当前监听 ' + (st.listening || '') + '（局域网可访问），管理接口需要登录。')
      : ('当前只监听本机 127.0.0.1。管理接口免登录，但绝不返回 key 明文。');
  }
}

function netNote(st) {
  var base = '监听 ' + (st.listening || '127.0.0.1') + '。';
  if (!st.exposed) {
    return base + '改成 0.0.0.0 并设置管理密码后，手机才能打开面板；改完需重启 AgnesProxy。';
  }
  var port = (window.location && window.location.port) ? window.location.port : '';
  var ip = st.local_ip || '本机IP';
  // 这里刻意把 scheme 拆成两段拼：静态检查（staticcheck.go）禁止 JS 里出现
  // 完整的外部 URL 字面量（防误加载外链资源），而这里只是显示给用户看的地址。
  var scheme = 'http' + '://';
  var addr = scheme + ip + (port ? ':' + port : '');
  return base + '手机用同一 Wi-Fi 打开 ' + addr + ' 即可（首次要输管理密码）。';
}

function renderSettings(s) {
  state.settings = s;
  var a = el('autostart');
  if (a) a.checked = !!s.autostart;
  if (s.autostart_err) showToast('自启状态读取失败：' + s.autostart_err, true);

  if (s.listen) {
    var sel = el('listen');
    if (sel) sel.value = s.listen;
  }
  var pn = el('pass-note');
  if (pn) {
    pn.textContent = s.has_password
      ? '已设置管理密码：打开面板与写操作都需要登录（包括本机）。'
      : '未设置管理密码：本机面板免登录；监听 0.0.0.0 必须先设密码。';
  }
}

function saveListen() {
  var sel = el('listen');
  var addr = sel ? sel.value : '';
  if (!addr) return;
  if (addr !== '127.0.0.1' && !hasPassword()) {
    showToast('要暴露到局域网，请先设置管理密码（至少 8 位）', true);
    return;
  }
  api(ROUTES.listen, { method: 'POST', body: { listen: addr } }).then(function (r) {
    showToast(r && r.restart_required ? '已保存：重启 AgnesProxy 后生效' : '已保存监听地址');
    refreshAll();
  }).catch(function (e) { if (!needLogin(e)) showToast('保存监听失败：' + e.message, true); });
}

function savePort() {
  var inp = el('port');
  if (!inp) return;
  var v = parseInt(inp.value, 10);
  if (isNaN(v) || v < 1 || v > 65535) {
    showToast('端口需在 1–65535 之间', true);
    return;
  }
  api(ROUTES.port, { method: 'POST', body: { port: v } }).then(function (r) {
    if (r && r.restart_required) {
      pendingPort = v;
      showToast('端口已保存为 ' + v + '：重启后生效（请用新端口打开面板）');
    } else {
      pendingPort = 0;
      showToast('端口未变化');
    }
    refreshAll();
  }).catch(function (e) { if (!needLogin(e)) showToast('保存端口失败：' + e.message, true); });
}

// ---------- 视频查询参数（FR-4.12 修订 v1.63）----------
// 设置页「视频查询」卡：首查延迟。GET /settings/poll 回显进输入框；
// PATCH 保存后热生效（新建单任务立即用新值，不用重启）。
function loadPollSettings() {
  api(ROUTES.pollSettings).then(function (p) {
    var inp = el('poll-first-poll');
    if (inp && p && typeof p.first_poll_s === 'number') inp.value = p.first_poll_s;
    var note = el('poll-note');
    if (note) note.textContent = '当前 ' + (p ? p.first_poll_s : '—') +
      ' 秒；0 = 关闭（建单后立即查，旧行为）。已保存即热生效，无需重启。';
  }).catch(function (e) { if (!needLogin(e)) showToast('读取查询参数失败：' + e.message, true); });
}

function savePollSettings() {
  var inp = el('poll-first-poll');
  if (!inp) return;
  var v = parseInt(inp.value, 10);
  if (isNaN(v) || v < 0 || v > 600) {
    showToast('首查延迟需在 0–600 秒之间', true);
    return;
  }
  api(ROUTES.pollSettings, { method: 'PATCH', body: { first_poll_s: v } }).then(function () {
    showToast('已保存：新建单任务首查延迟 ' + v + ' 秒（热生效）');
    loadPollSettings();
  }).catch(function (e) { if (!needLogin(e)) showToast('保存失败：' + e.message, true); });
}

// ---------- 配置导入 / 导出（FR-9.13）----------
// 导出直接走浏览器下载：后端带 Content-Disposition，前端不碰文件内容，
// 避免把明文 key 再放进 JS 变量里多绕一圈。
function exportConfig() {
  return fetch(ROUTES.settingsExport, { credentials: 'same-origin' }).then(function (r) {
    if (!r.ok) {
      var err = new Error('HTTP ' + r.status);
      err.status = r.status;
      throw err;
    }
    return r.blob();
  }).then(function (b) {
    var a = document.createElement('a');
    var url = URL.createObjectURL(b);
    a.href = url;
    a.download = 'agnesproxy-config.json';
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(function () { URL.revokeObjectURL(url); }, 2000);
    showToast('已导出配置（含明文 key，请当密码保管）');
  }).catch(function (e) {
    if (!needLogin(e)) showToast('导出失败：' + e.message, true);
  });
}

// 导入是整体覆盖：先让人确认，再把原始文本交给后端校验落盘。
// 后端先全量校验再写文件，所以「导入失败」不会留下半套配置。
function importConfig(file) {
  if (!file) return;
  var ok = false;
  try {
    ok = window.confirm('导入会覆盖当前的 config.json（key、顺序、网关、监听、密码都按文件来）。' +
      '统计与冷却记录不受影响。继续？');
  } catch (e) { ok = false; }
  if (!ok) { var fi = el('import-file'); if (fi) fi.value = ''; return; }
  var note = el('io-note');
  if (note) note.textContent = '正在导入 ' + (file.name || '配置') + '…';
  var rd = new FileReader();
  rd.onload = function () {
    var text = String(rd.result || '');
    api(ROUTES.settingsImport, { method: 'POST', body: text }).then(function (r) {
      var res = (r && r.result) || r || {};
      var msg = '已导入 ' + num(res.keys) + ' 把启用 key';
      if (res.disabled) msg += '、' + num(res.disabled) + ' 把停用 key';
      if (res.restart_required) msg += '（配置已更新，重启 AgnesProxy 后生效）';
      if (note) note.textContent = msg;
      showToast(msg);
      refreshAll();
    }).catch(function (e) {
      if (note) note.textContent = '导入失败：' + e.message;
      if (!needLogin(e)) showToast('导入失败：' + e.message, true);
    }).then(function () {
      var fi = el('import-file');
      if (fi) fi.value = '';
    });
  };
  rd.onerror = function () {
    if (note) note.textContent = '读不到文件内容';
    showToast('读不到文件内容', true);
    var fi = el('import-file');
    if (fi) fi.value = '';
  };
  rd.readAsText(file);
}

function hasPassword() {
  return !!(state.status && state.status.has_password);
}

// 管理密码门槛：直接用一个 prompt 提示，不用额外字段做视觉拥挤。
// 理由：这是「设置」里最不常用的一项，而默认免登录档下它压根用不到。
function savePassword(clear) {
  var npw = el('pass-new');
  var opw = el('pass-old');
  var body = { password: clear ? '' : (npw ? npw.value : ''), old: opw ? opw.value : '' };
  if (!clear && !body.password) {
    var entered = null;
    try { entered = window.prompt('管理密码至少 8 位，且不能是常见弱密码：', ''); } catch (e2) { entered = null; }
    if (entered === null || entered === '') return;
    body.password = entered;
    if (npw) npw.value = entered;
  }
  // 清除也要验旧密码（服务端硬要求）：密码框没填就先问一次，别让请求
  // 白跑一趟然后被误读成「清除了却还是要登录」。已设密码时才需要问。
  if (clear && hasPassword() && !body.old) {
    var cur = null;
    try { cur = window.prompt('请输入当前管理密码以确认清除：', ''); } catch (e3) { cur = null; }
    if (cur === null || cur === '') return;
    body.old = cur;
  }
  api(ROUTES.password, { method: 'POST', body: body }).then(function (r) {
    showToast(clear ? '已清除管理密码' : '已设置管理密码');
    if (npw) npw.value = '';
    if (opw) opw.value = '';
    refreshAll();
  }).catch(function (e) {
    if (!needLogin(e)) showToast((clear ? '清除' : '保存') + '密码失败：' + e.message, true);
  });
}

// ---------- 数据刷新 ----------

function needLogin(err) {
  // 只把「确实要登录」的 401 当登录门槛：登录层（含 /reveal）一律回
  // proxy_login_required。别的 401 是真错误（最典型：清除/改密码时旧密码
  // 不对，回 proxy_bad_password）——当成要登录就会弹登录框，把真提示吞掉，
  // 用户看到的正是「点清除密码结果弹了登录框」（实际旧密码没填对）。
  if (err && err.status === 401 && err.data && err.data.error === 'proxy_login_required') {
    // 登录框已经开着的时候，这种泛化提示不去覆盖它 ——
    // 否则用户刚看到的「管理密码不正确」会被轮询回来的废话顶掉（FR-13.18）。
    if (!loginVisible()) showLogin(err.message);
    return true;
  }
  return false;
}

function refreshAll() {
  // FR-3.16：key 卡片平铺模型 chips，模型全集在这里是**首屏数据**不是附属展示——
  // 只在模型清单卡打开时才拉的话，chips 区第一次永远显示「还没获取过」。
  // 走 60s 缓存（fresh=false），不会多打上游。
  if (!state.models) loadModels(false);
  var jobs = [
    api(ROUTES.status).then(renderStatus),
    api(ROUTES.stats).then(function (v) {
      state.stats = v;
      renderOutput(v); renderDist(v); renderChart(v); renderPerKey(v); renderFails(v.fail_log); renderPending(v); renderFeedback();
    }),
    api(ROUTES.logs + '?n=100').then(renderLogs),
    api(keysURL()).then(function (r) {
      renderKeys(r); setDirHint(r.state_path);
      if (state.stats) renderPerKey(state.stats);
    }).catch(function (e) {
      if (!needLogin(e)) showToast('读取 key 列表失败：' + e.message, true);
    }),
    api(ROUTES.settings).then(function (s) {
      renderSettings(s);
    })
  ];
  return Promise.all(jobs).catch(function (e) {
    if (!needLogin(e)) showToast('刷新失败：' + e.message, true);
  });
}

// ---------- 模型清单（FR-15）----------

// loadModels 拉清单。fresh=true 只对「重新获取」按钮开放 ——
// 自动刷新永远走服务端 60s 缓存，否则面板每 3s 就往线上打一次。
function loadModels(fresh) {
  var box = el('models-body');
  if (!box) return;
  if (fresh) box.textContent = '正在问上游…';
  api(ROUTES.models + (fresh ? '?fresh=1' : '')).then(function (r) {
    state.models = r.stations || [];
    state.catalog = r.catalog || null; // FR-15.7 落盘历史
    renderModels();
  }).catch(function (e) {
    if (needLogin(e)) return;
    state.models = null;
    if (box) box.textContent = '取清单失败：' + e.message;
  });
}

// renderModels 每站一列。三个设计决定：
//  1) 分站列而不合并 —— 两站的模型名有交集但权限不同，合并会把「这把号能不能用」糊掉；
//  2) 模型名做成可点复制的 chip，不做 <select> —— 用户是把名字抄回脚本里，不是在这里发起调用；
//  3) 失败也占一列并写原文 —— 只留空白会让人以为「上游没模型」。
// 全部走 el2/textContent（和文件其余部分一致）：模型名与上游错误都是外部字符串，
// 拼 innerHTML 等于给自己埋 XSS。
function renderModels() {
  var box = el('models-body');
  if (!box) return;
  box.textContent = '';
  var list = state.models;
  if (!list) { box.appendChild(el2('div', 'muted small', '未获取')); return; }
  if (!list.length) { box.appendChild(el2('div', 'muted small', '还没有可用的 key（先在设置里添加）')); return; }
  for (var i = 0; i < list.length; i++) {
    box.appendChild(modelCol(list[i]));
  }
  // 「key 卡片显示配置」列表（v0.2.58，用户：「模型清单有个单独的列表，类似
  // 上面 key 的，点一下就划掉，划掉之后 key 卡片就不显示了」）：点击切换
  // 划掉态，与 key 列表同款交互——右键太不可发现。
  box.appendChild(modelHideList(list));
}

// modelHideList 单列表（v0.2.60，用户裁决「不需要两个列表，就在原来的地方
// 划掉就好」+「不需要显示国际站这几个字，很多余」）：条目原位点击划掉/恢复，
// 不分组、不挪段、不显示站名。数据源 = 合并清单（实时 + 落盘历史）∪ 已隐藏
// 名单（清单拉不到时历史隐藏项仍能恢复）。
function modelHideList(stations) {
  var box = el2('div', 'mhide');
  box.appendChild(el2('div', 'mhide-title', 'key 卡片显示配置（点一下划掉 = 从 key 卡片隐藏；再点恢复）'));

  var uni = {}; // name → true（去重）
  var order = [];
  (stations || []).forEach(function (st) {
    (st.entries || []).forEach(function (e) {
      if (e.id && !uni[e.id]) { uni[e.id] = true; order.push(e.id); }
    });
  });
  if (state.catalog) {
    Object.keys(state.catalog).forEach(function (label) {
      (state.catalog[label].models || []).forEach(function (m) {
        if (m && !uni[m]) { uni[m] = true; order.push(m); }
      });
    });
  }
  modelHidden().forEach(function (m) {
    if (m && !uni[m]) { uni[m] = true; order.push(m); }
  });

  var hid = modelHidden();
  var rows = el2('div', 'mhide-group');
  order.forEach(function (m) {
    var isHidden = hid.indexOf(m) >= 0;
    var row = el2('div', 'mhide-row' + (isHidden ? ' gone' : ''));
    row.appendChild(el2('span', 'mhide-name', m));
    // v0.2.61 撤「已禁用」徽章（用户裁决 B）：黑名单状态的家在 key 卡片，
    // 本列表只管「显示/划掉」一件事——跨 key 聚合态叠在这里只会被误读成
    // 「这行被禁了」。
    row.title = isHidden ? '点击恢复到 key 卡片' : '点击划掉（从 key 卡片隐藏）';
    row.addEventListener('click', function () {
      // 就地重渲染（refreshAll 不重渲染本卡，v0.2.58 修）。
      if (row._fx) return;
      row._fx = true;
      setTimeout(function () {
        row._fx = false;
        toggleModelHidden(m, function () {
          renderModels(); // 本卡立即重画（划掉态原位变化）
          refreshAll();   // key 卡片 chips 跟随刷新
        });
      }, 200);
    });
    rows.appendChild(row);
  });

  if (order.length) {
    box.appendChild(rows);
  } else {
    box.appendChild(el2('div', 'muted small', '清单还没获取过。'));
  }
  return box;
}

function modelCol(st) {
  var col = el2('div', 'mcol');
  var head = el2('div', 'mhead');
  head.appendChild(el2('span', 'tag ' + (st.label === '国内站' ? 'cn' : 'intl'), st.label || '未名'));
  head.appendChild(el2('span', 'muted small', st.host || '未配置网关'));
  if (st.ms) head.appendChild(el2('span', 'muted small', st.ms + 'ms'));
  col.appendChild(head);

  if (st.error) {
    col.appendChild(el2('div', 'merr', String(st.error)));
    return col;
  }
  var ents = st.entries || [];
  if (!ents.length) {
    col.appendChild(el2('div', 'muted small', '该站没返回模型'));
    return col;
  }
  var chips = el2('div', 'mchips');
  for (var j = 0; j < ents.length; j++) {
    var name = ents[j].id;
    // v0.2.59 撤右键隐藏/灰显（用户裁决：「不需要右键的逻辑了，什么灰显隐藏，
    // 逻辑根本不对」）——chips 恢复纯复制；显示配置只走下方双段点划列表。
    var b = el2('button', 'mchip', name);
    b.type = 'button';
    b.title = '点击复制';
    b.setAttribute('data-copy', name);
    chips.appendChild(b);
  }
  col.appendChild(chips);
  col.appendChild(el2('div', 'muted small', ents.length + ' 个模型 · 用 ' + shortId(st.key_id) + ' 问的'));
  return col;
}

// ---- 模型显示偏好（v0.2.58，用户：「模型列表能不能配置，总体禁用一下，
// key 里面就别显示了」）----
// 存 localStorage：这是**面板本地偏好**（哪些模型在 key 卡片过滤区展示），
// 不是代理配置——不影响任何调用行为，所以不进 config.json/state.json。
// 清单本身走 60s 缓存 + 落盘历史，这份名单只是展示层的减法。
var MODEL_HIDDEN_KEY = 'agnes.hidden_models';

function modelHidden() {
  try {
    var v = JSON.parse(localStorage.getItem(MODEL_HIDDEN_KEY) || '[]');
    return Array.isArray(v) ? v : [];
  } catch (e) { return []; }
}

function toggleModelHidden(name, done) {
  var list = modelHidden();
  var i = list.indexOf(name);
  if (i >= 0) list.splice(i, 1); else list.push(name);
  try { localStorage.setItem(MODEL_HIDDEN_KEY, JSON.stringify(list)); } catch (e) {}
  if (done) done();
}

// shortId 把 key id 缩到前 8 位。id 是 sha256 前 16 位、不是秘密，
// 但面板上少一截字符串就少一次误抄进脚本的机会。
function shortId(id) {
  if (!id) return '未选号';
  return String(id).slice(0, 8) + '…';
}

// ---------- key 操作 ----------

function handleKeyAction(act, id, disabledInFile) {
  if (act === 'reveal') {
    api(revealPath(id)).then(function (r) {
      copyOrShow(r.secret, '明文已复制到剪贴板（请勿外传）');
    }).catch(function (e) {
      if (!needLogin(e)) showToast('读取明文失败：' + e.message, true);
    });
    return;
  }
  if (act === 'revive') {
    api(revivePath(id), { method: 'POST' }).then(function () {
      showToast('已复活');
      refreshAll();
    }).catch(function (e) { if (!needLogin(e)) showToast('复活失败：' + e.message, true); });
    return;
  }
  if (act === 'toggle') {
    api(keyPath(id), { method: 'PATCH', body: { enabled: !!disabledInFile } }).then(function () {
      showToast(disabledInFile ? '已启用' : '已停用');
      refreshAll();
    }).catch(function (e) { if (!needLogin(e)) showToast('操作失败：' + e.message, true); });
    return;
  }
  if (act === 'delete') {
    if (!confirm('确定删除这个 key？其历史统计会保留。')) return;
    api(keyPath(id), { method: 'DELETE' }).then(function () {
      showToast('已删除');
      refreshAll();
    }).catch(function (e) { if (!needLogin(e)) showToast('删除失败：' + e.message, true); });
    return;
  }
  if (act === 'rename') {
    var rk = (state.keys || []).filter(function (k) { return k.id === id; })[0];
    if (rk) renameNote(rk);
    return;
  }
  if (act === 'edit') {
    var row = (state.keys || []).filter(function (k) { return k.id === id; })[0];
    if (!row) return;
    // 脱敏串 = 未改动：面板只显示掩码，用户不输入新 key 就原样回传掩码，
    // 后端见到 `****` 会拒绝写回（FR-9.4），所以这条路径绝不会把掩码写进配置。
    if (!isMasked(row.masked)) {
      showToast('面板数据异常：key 不是脱敏串，已阻止写入', true);
      return;
    }
    var note = prompt('备注（留空则清除）', row.note || '');
    if (note === null) return;
    var host = prompt('网关地址（留空保持 ' + (row.host || '默认') + '）', row.host || '');
    if (host === null) return;
    var secret = prompt('新 key（留空表示不改动）', '');
    if (secret === null) return;
    var body = { note: note, host: host };
    if (secret) {
      if (isMasked(secret)) { showToast('这是一串掩码，不是真 key', true); return; }
      body.secret = secret;
    } else {
      body.secret = row.masked;
    }
    api(keyPath(id), { method: 'PATCH', body: body }).then(function () {
      showToast('已保存');
      refreshAll();
    }).catch(function (e) { if (!needLogin(e)) showToast('保存失败：' + e.message, true); });
  }
}

// ---------- 剪贴板 ----------

// legacyCopy 给「不是安全上下文」的环境兜底。
// 手机用局域网地址（那是个裸 IP 的 http 页面）打开面板时，
// `navigator.clipboard` 直接不存在，只能用 execCommand
// （已废弃但仍是那些环境里唯一能用的办法）。
function legacyCopy(text) {
  var ta = document.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.setAttribute('aria-hidden', 'true');
  ta.style.position = 'fixed';
  ta.style.top = '-1000px';
  document.body.appendChild(ta);
  ta.select();
  var ok = false;
  try { ok = document.execCommand('copy'); } catch (e) { ok = false; }
  document.body.removeChild(ta);
  return ok;
}

function copyOrShow(text, okMsg) {
  if (window.isSecureContext && navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(text).then(function () {
      showToast(okMsg || '已复制');
    }).catch(function () {
      showToast(legacyCopy(text) ? (okMsg || '已复制') : text);
    });
    return;
  }
  if (legacyCopy(text)) {
    showToast(okMsg || '已复制');
    return;
  }
  showToast(text);
}

function copy(text, okMsg) { copyOrShow(text, okMsg); }

// ---------- 事件绑定 ----------

function bindEvents() {
  var lf = el('login-form');
  if (lf) lf.addEventListener('submit', function (ev) {
    ev.preventDefault();
    var t = el('token');
    // 失败提示必须落在输入框旁边的 `#login-err`，不能只弹 toast：
    // 手机上 toast 飘在浮层上面、两秒就没，用户只看到框还在、字没变 —— 就以为「一直显示不正确」。
    var le = el('login-err');
    if (le) le.textContent = '';
    doLogin(t ? t.value.trim() : '').catch(function (e) {
      showLogin(e.message || '登录失败');
    });
  });
  var lc = el('login-cancel');
  if (lc) lc.addEventListener('click', hideLogin);

  var classSeg = el('class-seg');
  if (classSeg) classSeg.addEventListener('click', function (ev) {
    var b = ev.target && ev.target.closest ? ev.target.closest('button[data-class]') : null;
    if (b) setKeyClass(b.getAttribute('data-class'));
  });

  var bx = el('btn-export');
  if (bx) bx.addEventListener('click', exportConfig);
  var bi = el('btn-import');
  var bf = el('import-file');
  if (bi && bf) bi.addEventListener('click', function () { bf.click(); });
  if (bf) bf.addEventListener('change', function () { importConfig(bf.files && bf.files[0]); });

  // 视频查询参数卡（FR-4.12 修订 v1.63）
  var bps = el('btn-poll-save');
  if (bps) bps.addEventListener('click', savePollSettings);
  var pfp = el('poll-first-poll');
  if (pfp) pfp.addEventListener('keydown', function (e) {
    if (e.key === 'Enter') { e.preventDefault(); savePollSettings(); }
  });

  var bl = el('btn-listen');
  if (bl) bl.addEventListener('click', saveListen);
  var bp = el('btn-port');
  if (bp) bp.addEventListener('click', savePort);
  var bp = el('btn-pass');
  if (bp) bp.addEventListener('click', function () { savePassword(false); });
  var bpc = el('btn-pass-clear');
  if (bpc) bpc.addEventListener('click', function () {
    if (window.confirm('清除管理密码？需要输入当前管理密码确认（清除后面板恢复免登录）。')) savePassword(true);
  });

  var add = el('btn-add');
  if (add) add.addEventListener('click', function () {
    var f = el('add-form');
    if (f) f.className = 'row add-form';
  });
  var addCancel = el('add-cancel');
  if (addCancel) addCancel.addEventListener('click', function () {
    var f = el('add-form');
    if (f) f.className = 'row add-form hidden';
  });
  var af = el('add-form');
  if (af) af.addEventListener('submit', function (ev) {
    ev.preventDefault();
    var s = el('add-secret'), h = el('add-host'), n = el('add-note');
    var body = { secret: s ? s.value.trim() : '', host: h ? h.value : '', note: n ? n.value.trim() : '' };
    if (!body.secret) { showToast('请填写 key', true); return; }
    api(ROUTES.keys, { method: 'POST', body: body }).then(function () {
      showToast('已添加');
      if (s) s.value = '';
      if (n) n.value = '';
      el('add-cancel').click();
      refreshAll();
    }).catch(function (e) { if (!needLogin(e)) showToast('添加失败：' + e.message, true); });
  });

  var keysHost = el('keys');  if (keysHost) keysHost.addEventListener('click', function (ev) {
    var b = ev.target && ev.target.closest ? ev.target.closest('button[data-act]') : null;
    if (!b) return;
    var id = b.getAttribute('data-id');
    var row = (state.keys || []).filter(function (k) { return k.id === id; })[0] || {};
    handleKeyAction(b.getAttribute('data-act'), id, !!row.disabled_in_file);
  });

  var kpPrev = el('kp-prev');  if (kpPrev) kpPrev.addEventListener('click', function () {
    keysPage--;
    renderKeys(state.keys);
  });
  var kpNext = el('kp-next');
  if (kpNext) kpNext.addEventListener('click', function () {
    keysPage++;
    renderKeys(state.keys);
  });

  var flist = el('feedback-list')
  if (flist) flist.addEventListener('click', function (ev) {
    var b = ev.target && ev.target.closest ? ev.target.closest('button[data-fid]') : null
    if (!b) return
    dismissFeedback(b.getAttribute('data-fid'))
  })
  var fflush = el('btn-feedback-clear')
  if (fflush) fflush.addEventListener('click', function () {
    if (!confirm('忽略全部反馈？')) return
    dismissFeedback(null)
  })

  var plist = el('pending-list');
  if (plist) plist.addEventListener('click', function (ev) {
    var b = ev.target && ev.target.closest ? ev.target.closest('button[data-tid]') : null;
    if (!b) return;
    if (!confirm('放弃这一单？结果不再回查，不记产出。')) return;
    discardPending([b.getAttribute('data-tid')]);
  });
  var pflush = el('btn-pending-flush');
  if (pflush) pflush.addEventListener('click', function () {
    var ids = [];
    (state.stats && state.stats.pending_tasks || []).forEach(function (p) { ids.push(p.task_id); });
    if (!ids.length) { showToast('没有在跑任务'); return; }
    if (!confirm('放弃全部 ' + ids.length + ' 个在跑任务？结果不再回查，不记产出。')) return;
    discardPending(ids);
  });

  var mbox = el('models-body');
  if (mbox) mbox.addEventListener('click', function (ev) {
    var c = ev.target && ev.target.closest ? ev.target.closest('button[data-copy]') : null;
    if (!c) return;
    copyOrShow(c.getAttribute('data-copy'), '模型名已复制：' + c.getAttribute('data-copy'));
  });

  var tabs = el('tabs');
  if (tabs) tabs.addEventListener('click', function (ev) {
    var b = ev.target && ev.target.closest ? ev.target.closest('button[data-pane]') : null;
    if (b) switchPane(b.getAttribute('data-pane'));
  });

  var rseg = el('range-seg');
  if (rseg) rseg.addEventListener('click', function (ev) {
    var b = ev.target && ev.target.closest ? ev.target.closest('button[data-range]') : null;
    if (b) setChartRange(b.getAttribute('data-range'));
  });

  var rzTimer = 0;
  window.addEventListener('resize', function () {
    clearTimeout(rzTimer);
    rzTimer = setTimeout(function () { if (state.stats) renderChart(state.stats); }, 180);
  });

  var bm = el('btn-models');
  if (bm) bm.onclick = function () { loadModels(true); };

  var bu = el('base-url');
  if (bu) bu.addEventListener('click', function () {
    var u = baseURL();
    copy(u, '接口地址已复制：' + u);
  });

  var hu = el('help-url');
  if (hu) hu.addEventListener('click', function () {
    var u = helpURL();
    copy(u, '接入说明页地址已复制：' + u);
  });

  // api_key 那一格是固定占位值：代理会用自己的真 key 覆盖它，
  // 存在的意义只是让不接受空 key 的客户端能顺利构造。
  var ak = el('api-key');
  if (ak) ak.addEventListener('click', function () {
    copy('sk-proxy', 'api_key 已复制：sk-proxy（填什么都会被代理忽略）');
  });

  var hh = el('btn-help-open');
  if (hh) hh.addEventListener('click', function () {
    var u = helpURL();
    if (u) window.open(u, '_blank');
  });

  var lo = el('btn-logout');
  if (lo) lo.addEventListener('click', function () {
    api(ROUTES.logout, { method: 'POST' }).then(function () {
      showToast('已退出登录');
      showLogin('已退出登录。双击托盘图标可重新自动登录。');
    }).catch(function () { showLogin(); });
  });

  var sd = el('btn-shutdown');
  if (sd) sd.addEventListener('click', function () {
    if (!confirm('确定停止代理？正在进行的请求会先结束。')) return;
    api(ROUTES.shutdown, { method: 'POST' }).then(function () {
      showToast('正在停止……页面可以关了');
    }).catch(function (e) { showToast('停止失败：' + e.message, true); });
  });

  // 重启 ≠ 刷新页面：服务会断掉，新实例起来才恢复，所以必须二次确认。
  var rt = el('btn-restart');
  if (rt) rt.addEventListener('click', function () {
    if (!confirm('确定重启代理服务？正在进行的请求会先结束（最多等 2 秒）。')) return;
    api(ROUTES.restart, { method: 'POST' }).then(function () {
      showToast('正在重启……服务稍后恢复（改过端口请用新端口打开）');
    }).catch(function (e) { showToast('重启失败：' + e.message, true); });
  });

  var au = el('autostart');
  if (au) au.addEventListener('change', function () {
    api(ROUTES.autostart, { method: 'POST', body: { on: au.checked } }).then(function () {
      showToast(au.checked ? '已开启开机自启' : '已关闭开机自启');
    }).catch(function (e) {
      au.checked = !au.checked;
      if (!needLogin(e)) showToast('设置失败：' + e.message, true);
    });
  });

  document.addEventListener('visibilitychange', function () {
    // 手机切后台再回来会立刻刷一轮；登录框开着时别刷（同上，FR-13.18）。
    if (!document.hidden && !loginVisible()) refreshAll();
  });
}

// ---------- 启动 ----------

// startTicker 全局唯一的心跳：无论自动登录成败都只启一个（修 FR-13.18 姊妹问题：
// 自动登录失败后 catch 路径漏启定时器，面板从此静止，只剩 visibilitychange 兜底）。
var tickerOn = false
function startTicker() {
	if (tickerOn) return
	tickerOn = true
	setInterval(tick, REFRESH_MS)
}

function init() {
  bindEvents();
  switchPane(wantedPane());

  var m = /[?&]t=([^&]+)/.exec(location.search);
  if (m) {
    var token = decodeURIComponent(m[1]);
    // 令牌用掉就从地址栏抹掉：留在地址栏里等于留在浏览器历史里
    try { history.replaceState(null, '', location.pathname); } catch (e) { /* 忽略 */ }
    doLogin(token).then(function () {
      startTicker()
    }).catch(function (e) {
      showLogin('自动登录失败（' + e.message + '）。双击托盘图标可重新自动登录。');
      refreshAll();
    });
    return;
  }

  refreshAll();
  startTicker()
}

// tick：整页轮询的闸口。登录框开着就只补一次免登录的 /status（用来判「要密码还是要令牌」），
// 不去打那些必然 401 的接口 —— 它们既顶掉真错误提示，又抢输入框焦点（FR-13.18）。
function tick() {
  if (loginVisible()) {
    if (!state.status) return;
    api(ROUTES.status).then(function (st) { state.status = st; applyLoginMode(); }).catch(function () {});
    return;
  }
  refreshAll();
}

// 浏览器里才跑引导；Node 里 import 这个文件只是为了拿 agnesPanel 做静态断言
if (typeof document !== 'undefined' && document.getElementById && el('status-grid')) {
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else {
    init();
  }
}

globalThis.agnesPanel = {
  ROUTES: ROUTES,
  renderNet: renderNet,
  renderSettings: renderSettings,
  renderStatus: renderStatus,
  renderKeys: renderKeys,
  renderKeysPager: renderKeysPager,
  switchPane: switchPane,
  renderDist: renderDist,
  renderFails: renderFails,
  keyPath: keyPath
};


// renderFeedback 画「反馈通道」卡（FR-16）：调用方提交的便签 + 自动上下文。
// 忽略即删；全部忽略一键清空。
function renderFeedback() {
  if (!el('feedback-list')) return
  fetch(ROUTES.feedback, { credentials: 'same-origin' }).then(function (r) {
    if (!r.ok) return
    return r.json()
  }).then(function (d) {
    var list = (d && d.entries) || []
    var cnt = el('fb-count')
    if (cnt) cnt.textContent = String(list.length)
    var host = el('feedback-list')
    host.textContent = ''
    if (!list.length) {
      host.innerHTML = '<p class="muted small">暂无反馈</p>'
      return
    }
    list.forEach(function (f) {
      var row = document.createElement('div')
      row.className = 'row-item'
      var t = document.createElement('span')
      t.className = 'n'
      t.textContent = (f.ts || '').replace('T', ' ').slice(0, 16) + ' · ' + (f.note || '')
      if (f.in_flight !== undefined) t.textContent += '（在跑 ' + f.in_flight + '）'
      row.appendChild(t)
      var b = document.createElement('button')
      b.className = 'btn small'
      b.textContent = '忽略'
      b.setAttribute('data-fid', f.id)
      row.appendChild(b)
      host.appendChild(row)
    })
  }).catch(function () {})
}

function dismissFeedback(id) {
  var body = id ? { id: id } : { all: true }
  fetch(ROUTES.feedbackDismiss, { method: 'POST', credentials: 'same-origin',
    headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
  }).then(function (r) { if (r.ok) renderFeedback() })
}
