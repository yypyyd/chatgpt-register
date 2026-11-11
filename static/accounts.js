/* ===== GPT 注册（ChatGPT 账号生产） ===== */
const ACC_STATUS = {
  pending: '待生产',
  registering: '注册中',
  registered: '已注册',
  register_failed: '注册失败',
  register_rejected: '拒绝(Terms)',
  already_registered: '停用',
};
let page = 1;
const size = 20;
let accCache = {};
let accTotal = 0;
const accSelected = new Set();

async function load() {
  const q = document.getElementById('search').value.trim();
  const status = document.getElementById('filter-status').value;
  const params = new URLSearchParams({ page, size });
  if (q) params.set('q', q);
  if (status) params.set('status', status);
  const r = await api('/api/registrations?' + params);
  const d = await r.json();
  accCache = {};
  accTotal = d.total || 0;
  (d.data || []).forEach(x => { accCache[x.id] = x; });
  document.getElementById('rows').innerHTML = (d.data || []).map(rowHtml).join('')
    || '<tr><td colspan="7" style="text-align:center;color:var(--text-3)">暂无数据</td></tr>';
  const maxPage = Math.max(1, Math.ceil((d.total || 0) / size));
  renderPager('pager', page, maxPage, p => { page = p; load(); });
  syncBatchBar();
}

function rowHtml(x) {
  const canDownload = x.status === 'registered';
  return `
    <tr class="${accSelected.has(x.id) ? 'row-sel' : ''}">
      <td class="col-check"><input type="checkbox" ${accSelected.has(x.id) ? 'checked' : ''} onclick="toggleSelect(${x.id}, this.checked)"></td>
      <td>${esc(x.email)}${x.account_type === 'codex' ? ' <span class="badge registered" style="font-size:10px">codex</span>' : ''}</td>
      <td>${fmtTime(x.created_at)}</td>
      <td><span class="badge ${esc(x.status)}">${ACC_STATUS[x.status] || esc(x.status)}</span></td>
      <td>${credentialCell(x)}</td>
      <td>${tokenCell(x)}</td>
      <td class="ship-cell">
        <span class="badge ${x.shipped ? 'registered' : 'pending'}" title="下载后自动标记，不能手动修改">${x.shipped ? '已出库' : '未出库'}</span>
      </td>
      <td>
        <button class="icon-btn" title="日志" onclick="showLog(${x.id})">
          <svg viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><path d="M14 2v6h6"/><path d="M8 13h8M8 17h5"/></svg>
        </button>
        <button class="icon-btn" title="测活" onclick="liveCheckOne(${x.id})" style="font-size:10px;font-weight:700">测活</button>
        <button class="icon-btn" title="下载 Sub2API" ${canDownload ? '' : 'disabled'} onclick="downloadAcc(${x.id}, 'sub2api')">
          <svg viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><path d="m7 10 5 5 5-5"/><path d="M12 15V3"/></svg>
        </button>
		<button class="icon-btn" title="下载 CPA" ${canDownload ? '' : 'disabled'} onclick="downloadAcc(${x.id}, 'cpa')" style="font-size:10px;font-weight:700">CPA</button>
		<button class="icon-btn" title="下载 ChatGPT 网页 Cookie 会话" ${canDownload ? '' : 'disabled'} onclick="downloadAcc(${x.id}, 'web')" style="font-size:10px;font-weight:700">Web</button>
        <button class="icon-btn danger" title="删除" onclick="del(${x.id})">
          <svg viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M3 6h18M8 6V4a1 1 0 0 1 1-1h6a1 1 0 0 1 1 1v2m2 0v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6"/><path d="M10 11v6M14 11v6"/></svg>
        </button>
      </td>
    </tr>`;
}

/* ===== 生产进度 ===== */
async function loadProduce() {
  try {
    const r = await api('/api/produce/status');
    const s = await r.json();
    document.getElementById('pd-pending').textContent = s.pending || 0;
    document.getElementById('pd-running').textContent = s.running_num || 0;
    document.getElementById('pd-registered').textContent = s.registered || 0;
    document.getElementById('pd-failed').textContent = s.failed || 0;
    document.getElementById('pd-stop').style.display = s.running ? '' : 'none';
  } catch (e) { /* ignore */ }
}

async function openProduceModal() {
  document.getElementById('produce-count').value = 10;
  // 预选上次用的账号类型
  try {
    const s = await (await api('/api/settings')).json();
    const t = (s && s.chatgpt_account_type === 'codex') ? 'codex' : 'web';
    document.getElementById('produce-type').value = t;
    if (typeof syncSelect === 'function') syncSelect('produce-type');
  } catch (e) {}
  document.getElementById('produce-modal').style.display = 'flex';
}

async function startProduce() {
  const count = parseInt(document.getElementById('produce-count').value, 10);
  if (!count || count < 1) return toast('请输入有效数量', true);
  const accountType = document.getElementById('produce-type').value || 'web';
  const r = await api('/api/produce', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ count, account_type: accountType }),
  });
  if (!r.ok) {
    const d = await r.json().catch(() => ({}));
    return toast(d.error || '启动生产失败', true);
  }
  closeModal('produce-modal');
  toast('已开始生产 ' + count + ' 个账号（' + accountType + '）');
  loadProduce();
  load();
}

async function stopProduce() {
  if (!confirm('确定停止当前生产任务?')) return;
  await api('/api/produce/stop', { method: 'POST' });
  toast('已请求停止');
  loadProduce();
}

let logTimer = null;
let logAccId = null;

async function showLog(id) {
  logAccId = id;
  // 清空旧日志，避免打开新账号时残留上一次的内容
  document.getElementById('log-title').textContent = '执行日志';
  document.getElementById('log-body').textContent = '加载中...';
  document.getElementById('log-shot-btn').style.display = 'none';
  document.getElementById('log-modal').style.display = 'flex';
  document.body.style.overflow = 'hidden';
  await refreshLog(false);
  clearInterval(logTimer);
  logTimer = setInterval(() => refreshLog(true), 2000);
}

async function refreshLog(silent) {
  if (logAccId == null) return;
  const r = await api('/api/registrations/' + logAccId + '/logs');
  if (!r.ok) { if (!silent) toast('读取日志失败', true); return; }
  const d = await r.json();
  document.getElementById('log-title').textContent = '执行日志 · ' + d.email;
  document.getElementById('log-shot-btn').style.display = d.has_shot ? '' : 'none';
  const parts = [];
  if (d.note) parts.push('备注: ' + d.note);
  if (parts.length) parts.push('');
  parts.push(d.log || '（无执行日志）');
  document.getElementById('log-body').textContent = parts.join('\n');
}

function closeLog() {
  clearInterval(logTimer);
  logTimer = null;
  logAccId = null;
  document.getElementById('log-modal').style.display = 'none';
  document.body.style.overflow = '';
  document.getElementById('log-body').textContent = '';
}

/* ===== 异常截图 ===== */
async function viewShot() {
  if (logAccId == null) return;
  const r = await api('/api/registrations/' + logAccId + '/shot');
  if (!r.ok) return toast('暂无异常截图', true);
  const blob = await r.blob();
  const img = document.getElementById('shot-img');
  if (img.dataset.url) URL.revokeObjectURL(img.dataset.url);
  img.src = img.dataset.url = URL.createObjectURL(blob);
  document.getElementById('shot-modal').style.display = 'flex';
}
function closeShot() {
  document.getElementById('shot-modal').style.display = 'none';
}

/* ===== 多选 ===== */
function toggleSelect(id, checked) {
  if (checked) accSelected.add(id); else accSelected.delete(id);
  syncBatchBar();
}
function toggleSelectAll(checked) {
  Object.keys(accCache).forEach(id => {
    if (checked) accSelected.add(Number(id)); else accSelected.delete(Number(id));
  });
  load();
}
function clearSelection() { accSelected.clear(); load(); }
function syncBatchBar() {
  const bar = document.getElementById('acc-batch');
  bar.style.display = accSelected.size ? 'flex' : 'none';
  document.getElementById('acc-batch-count').textContent = '已选 ' + accSelected.size + ' 项';
  const all = document.getElementById('acc-check-all');
  const ids = Object.keys(accCache).map(Number);
  all.checked = ids.length > 0 && ids.every(id => accSelected.has(id));
}

/* ===== 下载（Sub2API / CPA / ChatGPT 网页 Cookie 会话；下载即出库） ===== */
async function downloadAcc(id, format) {
	await downloadByIds([id], format, format === 'cpa' ? 'codex-auth.json' : format === 'web' ? 'chatgpt-web-session.json' : 'auth_' + id + '.json');
}
async function downloadSelected(format) {
	const ids = [...accSelected];
	if (!ids.length) return;
	await downloadByIds(ids, format, format === 'cpa' ? 'cpa_auth_' + ids.length + '.zip' : format === 'web' ? 'chatgpt_web_sessions_' + ids.length + '.zip' : 'auth_' + ids.length + '.json');
}
/* 一键导出全部“已注册未出库”，无需先勾选。 */
async function downloadUnshipped(format) {
	await downloadByIds([], format, format === 'cpa' ? 'cpa_auth_unshipped.zip' : format === 'web' ? 'chatgpt_web_sessions_unshipped.zip' : 'auth_unshipped.json', true);
}
async function downloadByIds(ids, format, fallbackFilename, unshippedOnly) {
  const r = await api('/api/download', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ids, format, unshipped_only: !!unshippedOnly }),
  });
  if (!r.ok) {
    const d = await r.json().catch(() => ({}));
    const s = d.stats || {};
    const detail = [
      s.token_revoked && `已撤销 ${s.token_revoked}`,
      s.token_expired && `已过期 ${s.token_expired}`,
      s.needs_relogin && `需重登 ${s.needs_relogin}`,
    ].filter(Boolean).join('、');
    return toast(detail ? `${d.error || '下载失败'}（${detail}）` : (d.error || '下载失败'), true);
  }
  const blob = await r.blob();
  const disposition = r.headers.get('Content-Disposition') || '';
  const match = disposition.match(/filename="?([^";]+)"?/i);
  const filename = match ? match[1] : fallbackFilename;
  const a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = filename;
  a.click();
  URL.revokeObjectURL(a.href);
  const rawStats = r.headers.get('X-Export-Stats');
  if (rawStats) {
    try {
      const s = JSON.parse(rawStats);
      const skipped = [
        s.token_revoked && `已撤销 ${s.token_revoked}`,
        s.token_expired && `已过期 ${s.token_expired}`,
        s.needs_relogin && `需重登 ${s.needs_relogin}`,
      ].filter(Boolean).join('、');
      toast(`已导出 ${s.already_valid || 0} 个` + (skipped ? `；未导出：${skipped}` : ''));
    } catch (e) { /* ignore malformed optional summary */ }
  }
  load(); // 刷新出库状态
}

/* ===== 删除 ===== */
async function delSelected() {
  const ids = [...accSelected];
  if (!ids.length) return;
  if (!confirm('确定删除所选 ' + ids.length + ' 个账户?')) return;
  for (const id of ids) {
    await api('/api/registrations/' + id, { method: 'DELETE' });
    accSelected.delete(id);
  }
  toast('已删除 ' + ids.length + ' 个');
  load();
}
async function del(id) {
  if (!confirm('确定删除账户 #' + id + ' ?')) return;
  const r = await api('/api/registrations/' + id, { method: 'DELETE' });
  if (!r.ok) return toast('删除失败', true);
  accSelected.delete(id);
  toast('已删除');
  load();
}

async function deleteAllAccounts() {
  if (!confirm('确定删除全部账户？此操作不可恢复。')) return;
  if (!confirm('再次确认：将永久删除GPT 注册中的全部记录。')) return;
  const r = await api('/api/registrations', { method: 'DELETE' });
  const d = await r.json().catch(() => ({}));
  if (!r.ok) return toast('全部删除失败: ' + (d.error || r.status), true);
  accSelected.clear();
  page = 1;
  toast('已删除 ' + (d.deleted || 0) + ' 个账户');
  load();
  loadProduce();
}

/* ===== 测活（手动，仅点击触发；只标状态不删号；unknown 不判死） ===== */
const LIVE_BASE = '/api/registrations';
const ALIVE_LABEL = { alive: 'AT 有效', dead: '明确失效', unknown: '验证未知' };
const CREDENTIAL_LABEL = { valid: '有效', needs_relogin: '需重新登录', unknown: '未知' };
const TOKEN_LABEL = { valid: '已验证有效', revoked: '已撤销', expired: '已过期', unknown: '验证未知', unchecked: '未检测' };
let liveTimer = null;
function credentialCell(x) {
  const st = x.account_credential_status || 'unknown';
  const cls = st === 'valid' ? 'registered' : (st === 'needs_relogin' ? 'register_failed' : 'pending');
  const detail = x.refresh_last_success_at ? '最近刷新: ' + fmtTime(x.refresh_last_success_at) : (x.refresh_last_error ? '刷新错误: ' + x.refresh_last_error : '');
  return `<span class="badge ${cls}" title="${esc(detail)}">${CREDENTIAL_LABEL[st] || esc(st)}</span>`;
}
function tokenCell(x) {
  const st = x.access_token_status || 'unchecked';
  const cls = st === 'valid' ? 'registered' : ((st === 'revoked' || st === 'expired') ? 'register_failed' : 'pending');
  const details = [];
  if (x.token_issued_at) details.push('iat: ' + fmtTime(x.token_issued_at));
  if (x.token_expires_at) details.push('exp: ' + fmtTime(x.token_expires_at));
  if (x.token_last_verified_at) details.push('真实探针: ' + fmtTime(x.token_last_verified_at));
  if (x.token_last_error_code) details.push('错误: ' + x.token_last_error_code);
  return `<span class="badge ${cls}" title="${esc(details.join(' | '))}">${TOKEN_LABEL[st] || esc(st)}</span>`;
}
async function liveCheckOne(id) {
  toast('正在测活 #' + id + ' ...');
  const r = await api(LIVE_BASE + '/' + id + '/livecheck', { method: 'POST' });
  const d = await r.json().catch(() => ({}));
  if (!r.ok) return toast(d.error || '测活失败', true);
  const account = CREDENTIAL_LABEL[d.account_credential_status] || d.account_credential_status;
  const token = TOKEN_LABEL[d.access_token_status] || d.access_token_status;
  toast('检测完成: 账号凭据 ' + account + ' / AT ' + token);
  load();
}
function liveCheckAll() {
  if (!confirm('对全部已注册账号执行测活？只更新存活状态，不会删除账号。')) return;
  startLiveCheck([]);
}
function liveCheckSelected() {
  const ids = [...accSelected];
  if (!ids.length) return toast('请先勾选账号', true);
  startLiveCheck(ids);
}
async function startLiveCheck(ids) {
  const r = await api(LIVE_BASE + '/livecheck', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ids }),
  });
  const d = await r.json().catch(() => ({}));
  if (!r.ok) return toast(d.error || '启动测活失败', true);
  toast('已开始测活 ' + (d.total || 0) + ' 个账号');
  pollLive();
}
function pollLive() {
  clearInterval(liveTimer);
  const el = document.getElementById('live-progress');
  const tick = async () => {
    try {
      const s = await (await api(LIVE_BASE + '/livecheck/status')).json();
      if (el && (s.running || s.done)) {
        el.style.display = '';
        const summary = `AT有效 ${s.alive} · 明确失效 ${s.dead} · 验证未知 ${s.unknown}`;
        el.textContent = s.running ? `测活中 ${s.done}/${s.total} · ${summary}` : `测活完成 · ${summary}`;
        if (!s.running) setTimeout(() => { if (el) el.style.display = 'none'; }, 8000);
      }
      if (!s.running) clearInterval(liveTimer);
    } catch (e) { /* ignore */ }
  };
  tick();
  liveTimer = setInterval(tick, 1500);
}

document.getElementById('search').addEventListener('keydown', e => {
  if (e.key === 'Enter') { page = 1; load(); }
});
document.getElementById('filter-status').addEventListener('change', () => { page = 1; load(); });

load();
loadProduce();
pollLive();
setInterval(load, 3000);
setInterval(loadProduce, 2000);
