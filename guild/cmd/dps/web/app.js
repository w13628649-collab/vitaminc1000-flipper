"use strict";
// 伤害统计的界面。名字、公会、技能名、怪物名都来自网络,一律 textContent,不拼 HTML

const $ = id => document.getElementById(id);
const hasWin = typeof window.winDrag === "function"; // 在程序窗口里(WebView2 绑定了这几个函数)
const state = { seg: -1, mode: "damage", scope: "party", open: new Map(), data: null };
// 选项记在本机(范围、战报前几名);读写都可能失败(隐私模式),失败就用默认
let saved = {};
try { saved = JSON.parse(localStorage.getItem("dps.prefs") || "{}") || {}; } catch (e) { saved = {}; }
if (["party", "players", "all"].includes(saved.scope)) state.scope = saved.scope;
// 地址栏参数优先(调试、截图用):?scope=players&mode=heal
const qp = new URLSearchParams(location.search);
if (["party", "players", "all"].includes(qp.get("scope"))) state.scope = qp.get("scope");
if (["damage", "heal", "taken"].includes(qp.get("mode"))) state.mode = qp.get("mode");
if (/^-?\d+$/.test(qp.get("seg") || "")) state.seg = Number(qp.get("seg"));
function savePrefs() {
  try { localStorage.setItem("dps.prefs", JSON.stringify({ scope: state.scope, topn: $("topn").value, rptmode2: $("rptmode").value })); } catch (e) { /* 不记 */ }
}

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text != null) e.textContent = text;
  return e;
}
// 1.2万 / 12,345 / 123
function fmt(v) {
  if (v >= 1e8) return (v / 1e8).toFixed(2) + "亿";
  if (v >= 1e4) return (v / 1e4).toFixed(v >= 1e6 ? 0 : 1) + "万";
  return Math.round(v).toLocaleString("zh-CN");
}
function fmtSec(s) {
  s = Math.round(s);
  return s >= 60 ? `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}` : `${s}秒`;
}
// 每个人一个固定颜色(按身份散列),自己金色,怪灰色
function color(row) {
  if (row.self) return "var(--self)";
  if (row.mob) return "hsl(0 0% 30%)";
  let h = 0;
  for (const c of row.key) h = (h * 31 + c.charCodeAt(0)) % 360;
  return `hsl(${h} 42% 36%)`;
}
const MODE_WORD = { damage: "伤害", heal: "治疗", taken: "承伤" };

async function refresh() {
  const q = new URLSearchParams({ seg: state.seg, mode: state.mode, scope: state.scope });
  try {
    const r = await fetch("/api/state?" + q);
    if (r.ok) {
      state.data = await r.json();
      render();
    }
  } catch (e) { /* 程序正在退出 */ }
}
async function poll() {
  await refresh();
  setTimeout(poll, 700);
}

function render() {
  const d = state.data;
  renderSegments(d.fights);
  const s = d.segment;
  // 标题栏中间的摘要:Boss 战带 Boss 名;其余只给时长、合计、每秒(场名在悬停里)
  const sum = $("summary");
  sum.replaceChildren();
  if (s.rows.length) {
    if (s.boss) sum.append(el("b", null, bossName(s) + " "));
    sum.append(`${fmtSec(s.seconds)} · `, el("b", null, fmt(s.total)), ` · ${fmt(s.total / Math.max(1, s.seconds))}/秒`);
    sum.title = s.label;
  } else {
    sum.textContent = d.fights.length ? "这段没有数" : "等待战斗";
    sum.title = d.fights.length ? "这一段里没有数,换个范围看看" : "开打之后这里自动出现";
  }
  const rows = $("rows");
  rows.replaceChildren();
  // 认不出自己(程序是游戏中途开的,没抓到进区):放在列表最上面,不让人到底部找
  if (!d.status.self_known && d.status.game_running) rows.append(el("div", "notice", "切一次区(进出城门或传送),就能认出你和队友的名字"));
  if (!s.rows.length) rows.append(el("div", "empty", d.fights.length ? "这一段里没有数(范围换成「玩家」看看)" : "等待战斗…"));
  const top = s.rows.length ? s.rows[0].value : 1;
  s.rows.forEach((r, i) => {
    const row = el("div", "row" + (r.self ? " self" : ""));
    const bar = el("div", "bar");
    bar.style.width = (r.value / top * 100).toFixed(1) + "%";
    bar.style.background = color(r);
    const txt = el("div", "txt");
    const name = el("span", "name", `${i + 1}. ${r.name}`);
    if (r.guild) name.append(el("small", null, r.guild));
    txt.append(name, el("span", "num", fmt(r.value)), el("span", "num ps", `${fmt(r.per_sec)}/秒`),
      el("span", "num pct", (r.pct * 100).toFixed(1) + "%"));
    row.append(bar, txt);
    row.title = `${r.hits ? r.hits + " 下 · " : ""}点开看明细`;
    row.onclick = () => {
      state.open.has(r.key) ? state.open.delete(r.key) : state.open.set(r.key, state.mode === "taken" ? "targets" : "spells");
      render();
    };
    rows.append(row);
    if (state.open.has(r.key)) rows.append(renderDetail(r));
  });
  renderStatus(d.status);
}

// 一行展开:技能 / 目标(承伤是「被谁打」)/ 分类(物理魔法、普攻技能持续……)
function renderDetail(r) {
  const box = el("div", "detail");
  const tabs = el("div", "dtabs");
  const which = state.open.get(r.key);
  const defs = [["spells", "技能"], ["targets", state.mode === "taken" ? "来源" : "目标"]];
  if (state.mode === "damage") defs.push(["kinds", "分类"]);
  for (const [k, label] of defs) {
    if (!r[k] || !r[k].length) continue;
    const b = el("button", k === which ? "on" : null, label);
    b.onclick = e => { e.stopPropagation(); state.open.set(r.key, k); render(); };
    tabs.append(b);
  }
  box.append(tabs);
  for (const p of r[which] || []) {
    const line = el("div", "part");
    const b = el("div", "pbar");
    b.style.width = Math.min(100, p.pct * 100).toFixed(1) + "%";
    line.append(b, el("span", "pn", p.name), el("span", "pv", fmt(p.value)),
      el("span", "ph", p.hits ? `${p.hits} 下 · 最高 ${fmt(p.max)}` : ""),
      el("span", "pp", (p.pct * 100).toFixed(1) + "%"));
    box.append(line);
  }
  return box;
}

// 场名是「开始时刻 · 名字」,Boss 战的名字就是 Boss
const bossName = s => s.label.replace(/^[^·]*·\s*/, "");

function renderSegments(fights) {
  const sel = $("seg");
  const want = [["-1", "当前"], ["-2", "Boss 战"], ["0", "全部"],
    ...fights.map(f => [String(f.id), (f.boss ? "【Boss】" : "") + f.label])];
  const key = want.map(w => w.join("\u0001")).join("\u0002");
  if (sel.dataset.key !== key) {
    sel.replaceChildren(...want.map(([v, t]) => { const o = el("option", null, t); o.value = v; return o; }));
    sel.dataset.key = key;
  }
  sel.value = String(state.seg);
  if (sel.value !== String(state.seg)) { state.seg = -1; sel.value = "-1"; }
}

function renderStatus(st) {
  $("hints").replaceChildren(...(st.hints || []).map(h => el("p", null, h)));
  const live = st.last_photon_s != null && st.last_photon_s < 15;
  const dot = el("span", "dot" + (live ? " ok" : st.game_running ? "" : " idle"));
  const parts = [live ? "抓包中" : st.game_running ? "没收到游戏包" : "等游戏开"];
  parts.push(st.self_known ? `队友 ${st.party} 人` : "还没认出自己");
  parts.push(`游戏包 ${st.photon_total.toLocaleString("zh-CN")}`, `事件 ${st.events.toLocaleString("zh-CN")}`);
  if (st.proxies && st.proxies.length) parts.push(st.proxies.join("、"));
  $("stat").replaceChildren(dot, document.createTextNode(parts.join(" · ")));
  $("devs").replaceChildren(...(st.devices || []).map(d => {
    const line = el("div");
    line.append(el("span", "d", `${d.desc}(${d.category})`));
    if (d.err) line.append(el("span", "e", d.err));
    else line.append(el("span", d.photon ? "g" : null, `包 ${d.packets} · 游戏包 ${d.photon}`));
    return line;
  }), el("div", null, "游戏数据:" + st.spells + (st.game_ports && st.game_ports.length ? " · 游戏端口 " + st.game_ports.join(",") : "")));
}

// ── 战报:复制到剪贴板,自己到队伍 / 公会 / 说话频道 Ctrl+V。
// Boss 战第一行是 Boss 名和战斗时长;打小怪不报怪名。下面每人一行:总量、每秒、占比
function reportText() {
  const s = state.data && state.data.segment;
  if (!s || !s.rows.length) return "";
  const n = Number($("topn").value) || 5;
  const lines = [];
  const word = state.mode === "damage" ? "" : MODE_WORD[state.mode] + " ";
  if (s.boss) lines.push(`${bossName(s)} ${word}${fmtSec(s.seconds)}`);
  else if (word) lines.push(`${word}${fmtSec(s.seconds)}`);
  s.rows.slice(0, n).forEach((r, i) =>
    lines.push(`${i + 1}. ${r.name} ${fmt(r.value)} ${fmt(r.per_sec)}/秒 ${(r.pct * 100).toFixed(1)}%`));
  return lines;
}
async function copy(text) {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch (e) {
    const ta = el("textarea");
    ta.value = text;
    document.body.append(ta);
    ta.select();
    const ok = document.execCommand("copy");
    ta.remove();
    return ok;
  }
}
let toastTimer = 0;
function toast(msg) {
  const t = $("toast");
  t.textContent = msg;
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.hidden = true; }, 2500);
}
// 三种复制法:
//   multi 多行(默认):一次复制整份,行间用单独的 LF。游戏聊天能发多行消息(2026-12-07 用户截图里
//         有人发了),但 Windows 的 CRLF 粘进去换行被吞了,改用 LF
//   line  逐行:点一次「报」复制下一行,发出去再点。一分钟没点、或者换了场 / 口径 / 范围从头开始
//   one   整段一行,用 | 隔开
const rep = { lines: [], next: 0, at: 0, key: "" };
$("report").onclick = async () => {
  const mode = $("rptmode").value;
  if (mode === "multi" || mode === "one") {
    const lines = reportText();
    if (!lines.length) return toast("这一段还没有数");
    const text = mode === "multi" ? lines.join(String.fromCharCode(10)) : lines.join(" | ");
    return toast(await copy(text) ? "已复制战报:到游戏聊天框选好频道,Ctrl+V 发出去" : "复制失败");
  }
  const key = [state.seg, state.mode, state.scope].join("|");
  if (!rep.lines.length || rep.next >= rep.lines.length || Date.now() - rep.at > 60000 || rep.key !== key) {
    rep.lines = reportText();
    rep.next = 0;
    rep.key = key;
  }
  if (!rep.lines.length) return toast("这一段还没有数");
  const i = rep.next++;
  rep.at = Date.now();
  const ok = await copy(rep.lines[i]);
  toast(!ok ? "复制失败" : i + 1 < rep.lines.length
    ? `已复制第 ${i + 1}/${rep.lines.length} 行:Ctrl+V 发出去,再点「报」复制下一行`
    : `已复制最后一行(${rep.lines.length}/${rep.lines.length})`);
};

// ── 窗口:拖动、最小化、关闭、透明度、置顶(只在程序窗口里有) ──
if (!hasWin) document.body.classList.add("browser");
$("bar").addEventListener("mousedown", e => {
  if (!hasWin || e.button !== 0 || e.target.closest("button, select")) return;
  window.winDrag();
});
$("min").onclick = () => hasWin && window.winMinimize();
$("close").onclick = () => hasWin && window.winClose();
// 浮层:点按钮开关,点别处收起
function togglePop(id) {
  for (const p of document.querySelectorAll(".pop")) p.hidden = p.id === id ? !p.hidden : true;
}
$("gear").onclick = () => togglePop("settings");
document.addEventListener("mousedown", e => {
  if (!e.target.closest(".pop, #gear, #reset")) for (const p of document.querySelectorAll(".pop")) p.hidden = true;
});
async function loadWinPrefs() {
  if (!hasWin) {
    for (const id of ["opacity", "topmost"]) $(id).closest("label").hidden = true;
    document.querySelector("#settings .warn").hidden = true;
    return;
  }
  const p = await window.winPrefs();
  $("opacity").value = p.Opacity;
  $("opv").textContent = p.Opacity + "%";
  $("topmost").checked = p.Topmost;
}
$("opacity").oninput = e => { $("opv").textContent = e.target.value + "%"; hasWin && window.winSetOpacity(Number(e.target.value)); };
$("topmost").onchange = e => hasWin && window.winSetTopmost(e.target.checked);

$("seg").onchange = e => { state.seg = Number(e.target.value); state.open.clear(); refresh(); };
$("scope").value = state.scope;
$("scope").onchange = e => { state.scope = e.target.value; savePrefs(); refresh(); };
if (["3", "5", "10"].includes(String(saved.topn))) $("topn").value = String(saved.topn);
$("topn").onchange = savePrefs;
if (["multi", "line", "one"].includes(saved.rptmode2)) $("rptmode").value = saved.rptmode2;
$("rptmode").onchange = savePrefs;
$("mode").value = state.mode;
$("mode").onchange = e => { state.mode = e.target.value; state.open.clear(); refresh(); };
// 重置:窗口里自己画的确认框(系统 confirm 弹窗和界面不搭,还会超出小窗口)
$("reset").onclick = () => togglePop("confirm");
$("reset-no").onclick = () => { $("confirm").hidden = true; };
$("reset-yes").onclick = async () => {
  $("confirm").hidden = true;
  await fetch("/api/reset", { method: "POST" });
  state.seg = -1;
  state.open.clear();
  refresh();
};
loadWinPrefs();
poll();
