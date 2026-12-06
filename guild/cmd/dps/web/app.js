"use strict";
// 伤害统计的界面。名字、公会、技能名都来自网络,一律 textContent,不拼 HTML

const $ = id => document.getElementById(id);
const state = { seg: -1, mode: "damage", players: true, open: new Set(), data: null };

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
  return s >= 60 ? `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}` : `${s} 秒`;
}
// 每个人一个固定颜色(按对象 id 散列),自己是金色
function color(row) {
  if (row.self) return "var(--self)";
  let h = 0;
  for (const c of String(row.id)) h = (h * 31 + c.charCodeAt(0)) % 360;
  return row.mob ? "hsl(0 0% 30%)" : `hsl(${h} 42% 36%)`;
}
async function refresh() {
  const q = new URLSearchParams({ seg: state.seg, mode: state.mode, players: state.players ? "1" : "0" });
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
  const sum = $("summary");
  sum.replaceChildren();
  if (s.rows.length) {
    sum.append(el("b", null, s.label), ` · ${fmtSec(s.seconds)} · 合计 `, el("b", null, fmt(s.total)),
      ` · ${fmt(s.total / Math.max(1, s.seconds))}/秒`);
  } else {
    sum.textContent = d.fights.length ? "这一段里没有数" : "还没打过:开打之后这里自动出现";
  }
  const rows = $("rows");
  rows.replaceChildren();
  if (!s.rows.length) rows.append(el("div", "empty", d.status.events ? "换个口径或者取消「只看玩家」看看" : "等待战斗…"));
  const top = s.rows.length ? s.rows[0].value : 1;
  s.rows.forEach((r, i) => {
    const row = el("div", "row" + (r.self ? " self" : ""));
    const bar = el("div", "bar");
    bar.style.width = (r.value / top * 100).toFixed(1) + "%";
    bar.style.background = color(r);
    const txt = el("div", "txt");
    const name = el("span", "name", `${i + 1}. ${r.name || (r.mob ? "怪物 #" + r.id : r.player ? "#" + r.id : "未识别 #" + r.id)}`);
    if (r.guild) name.append(el("small", null, r.guild));
    txt.append(name, el("span", "num", fmt(r.value)), el("span", "num ps", `${fmt(r.per_sec)}/秒`),
      el("span", "num pct", (r.pct * 100).toFixed(1) + "%"));
    row.append(bar, txt);
    row.title = `${r.hits ? r.hits + " 下 · " : ""}点开看${state.mode === "taken" ? "被谁打的" : "技能拆分"}`;
    row.onclick = () => { state.open.has(r.id) ? state.open.delete(r.id) : state.open.add(r.id); render(); };
    rows.append(row);
    if (state.open.has(r.id) && r.spells) rows.append(renderSpells(r));
  });
  renderStatus(d.status);
}

function renderSpells(r) {
  const box = el("div", "spells");
  for (const sp of r.spells) {
    const line = el("div", "spell");
    const b = el("div", "sbar");
    b.style.width = (sp.pct * 100).toFixed(1) + "%";
    line.append(b, el("span", "sn", sp.name), el("span", "sv", fmt(sp.value)),
      el("span", "sh", sp.hits ? `${sp.hits} 下 · 最高 ${fmt(sp.max)}` : ""),
      el("span", "sp", (sp.pct * 100).toFixed(1) + "%"));
    box.append(line);
  }
  return box;
}

function renderSegments(fights) {
  const sel = $("seg");
  const want = [["-1", "当前这场"], ["0", "全部(本次运行)"], ...fights.map(f => [String(f.id), f.label])];
  const key = want.map(w => w.join("\u0001")).join("\u0002");
  if (sel.dataset.key !== key) {
    sel.replaceChildren(...want.map(([v, t]) => { const o = el("option", null, t); o.value = v; return o; }));
    sel.dataset.key = key;
  }
  sel.value = String(state.seg);
  if (sel.value !== String(state.seg)) { state.seg = -1; sel.value = "-1"; }
}

function renderStatus(st) {
  const hints = $("hints");
  hints.replaceChildren(...st.hints.map(h => el("p", null, h)));
  const stat = $("stat");
  const live = st.last_photon_s != null && st.last_photon_s < 15;
  const dot = el("span", "dot" + (live ? " ok" : st.game_running ? "" : " idle"));
  const parts = [];
  parts.push(live ? "抓包中" : st.game_running ? "没收到游戏包" : "等游戏开");
  parts.push(`游戏包 ${st.photon_total.toLocaleString("zh-CN")}`);
  parts.push(`伤害事件 ${st.events.toLocaleString("zh-CN")}`);
  if (st.game_ports && st.game_ports.length) parts.push("游戏端口 " + st.game_ports.join(","));
  if (st.proxies && st.proxies.length) parts.push("代理 " + st.proxies.join("、"));
  stat.replaceChildren(dot, document.createTextNode(parts.join(" · ")));
  const devs = $("devs");
  devs.replaceChildren(...(st.devices || []).map(d => {
    const line = el("div");
    line.append(el("span", "d", `${d.desc}(${d.category})`));
    if (d.err) line.append(el("span", "e", d.err));
    else line.append(el("span", d.photon ? "g" : null, `包 ${d.packets} · 游戏包 ${d.photon}`));
    return line;
  }), el("div", null, "技能表:" + st.spells));
}

$("seg").onchange = e => { state.seg = Number(e.target.value); state.open.clear(); refresh(); };
$("players").onchange = e => { state.players = e.target.checked; refresh(); };
$("modes").onclick = e => {
  const b = e.target.closest("button");
  if (!b) return;
  state.mode = b.dataset.mode;
  for (const x of $("modes").children) x.classList.toggle("on", x === b);
  state.open.clear();
  refresh();
};
$("reset").onclick = async () => {
  if (!confirm("清掉所有战斗记录?")) return;
  await fetch("/api/reset", { method: "POST" });
  state.seg = -1;
  refresh();
};
poll();
