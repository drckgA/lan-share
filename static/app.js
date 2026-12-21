const $ = (id) => document.getElementById(id);

let info = null;
let chunkSizeKB = 512;
const uploading = new Map(); // fileKey -> 上传状态
let queue = Promise.resolve();

/* ---------------- 工具 ---------------- */

function fmtBytes(n) {
  if (!n || n <= 0) return '0 B';
  const u = ['B', 'KB', 'MB', 'GB'];
  const i = Math.min(u.length - 1, Math.floor(Math.log(n) / Math.log(1024)));
  return (n / Math.pow(1024, i)).toFixed(i ? 1 : 0) + ' ' + u[i];
}
function fmtSpeed(bps) { return fmtBytes(bps) + '/s'; }

function escapeHtml(t) {
  return String(t ?? '').replace(/[&<>"']/g, (c) =>
    ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

function toast(msg) {
  const el = document.createElement('div');
  el.className = 'toast';
  el.textContent = msg;
  $('toastWrap').appendChild(el);
  setTimeout(() => el.remove(), 2600);
}

async function copyText(t) {
  try {
    await navigator.clipboard.writeText(t);
    toast('已复制到剪贴板');
  } catch {
    const ta = document.createElement('textarea');
    ta.value = t;
    document.body.appendChild(ta);
    ta.select();
    document.execCommand('copy');
    ta.remove();
    toast('已复制到剪贴板');
  }
}

async function postJSON(url, body) {
  const r = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!r.ok) {
    const e = await r.json().catch(() => ({ error: '请求失败' }));
    throw new Error(e.error || r.statusText);
  }
  return r.json();
}

/* ---------------- 渲染 ---------------- */

async function refreshInfo() {
  try {
    const r = await fetch('/api/info');
    info = await r.json();
    $('addrText').textContent = `http://${info.host}:${info.port}`;
    $('modalAddr').textContent = `http://${info.host}:${info.port}`;
    renderFiles();
  } catch (e) {
    console.error(e);
  }
}

function renderFiles() {
  const rows = $('fileRows');
  const files = info?.files || [];
  $('fileCount').textContent = files.length;
  if (!files.length) {
    rows.innerHTML = '<tr class="empty"><td colspan="4">还没有收到文件，从另一台设备上传吧</td></tr>';
    return;
  }
  rows.innerHTML = files.map((e) => {
    const icon = e.isFolder ? '📁' : '📄';
    const size = e.isFolder
      ? `${fmtBytes(e.sizeSum)} · ${e.paths.length} 个文件`
      : fmtBytes(e.size);
    const time = new Date(e.createdAt).toLocaleString('zh-CN', { hour12: false });
    const dl = e.isFolder ? '下载 zip' : '下载';
    return `<tr>
      <td><div class="fname"><span class="ficon">${icon}</span><div>
        <div>${escapeHtml(e.name)}</div>
        ${e.relPath && !e.isFolder ? `<div class="fmeta">${escapeHtml(e.relPath)}</div>` : ''}
      </div></div></td>
      <td class="col-size">${size}</td>
      <td class="col-time">${time}</td>
      <td class="col-act">
        <button class="act-btn" onclick="downloadFile('${e.id}')">${dl}</button>
        <button class="act-btn danger" onclick="removeFile('${e.id}')">删除</button>
      </td></tr>`;
  }).join('');
}

function renderUploadRows() {
  const wrap = $('uploadRows');
  if (!uploading.size) { wrap.innerHTML = ''; return; }
  wrap.innerHTML = [...uploading.values()].map((s) => {
    const pct = s.total ? Math.round((s.loaded / s.total) * 100) : 0;
    const barColor = s.status === 'error' ? 'background:var(--danger)' : '';
    return `<div class="up-row">
      <div class="up-head">
        <div class="up-name">${escapeHtml(s.file.name)}
          ${s.relPath && s.relPath !== s.file.name ? `<span class="fmeta">${escapeHtml(s.relPath)}</span>` : ''}
        </div>
        <div class="up-speed">${s.status === 'error' ? '失败' : fmtSpeed(s.speed)} · ${pct}%</div>
      </div>
      <div class="bar"><i style="width:${pct}%;${barColor}"></i></div>
      ${s.error ? `<div class="fmeta" style="margin-top:6px">${escapeHtml(s.error)}</div>` : ''}
    </div>`;
  }).join('');
}

/* ---------------- 上传 ---------------- */

function enqueueFiles(list) {
  const arr = [...list].map((f) => {
    const rel = f.webkitRelativePath || f.name;
    const groupKey = rel.includes('/') ? rel.split('/')[0] : f.name;
    return { file: f, relPath: rel, groupKey };
  });
  arr.forEach((entry) => {
    queue = queue.then(() => uploadOne(entry));
  });
}

async function uploadOne(entry) {
  const { file, relPath, groupKey } = entry;
  const fileKey = `${file.name}|${file.size}|${file.lastModified}|${relPath}`;
  if (uploading.has(fileKey)) return;

  const state = {
    file, relPath, groupKey,
    loaded: 0, total: file.size, speed: 0,
    status: 'uploading', error: '',
    lastTick: Date.now(), lastBytes: 0,
  };
  uploading.set(fileKey, state);
  renderUploadRows();

  try {
    const chunkSize = chunkSizeKB * 1024;
    const chunks = Math.max(1, Math.ceil(file.size / chunkSize));
    const rel = relPath === file.name ? '' : relPath;

    const start = await postJSON('/api/upload/start', {
      fileKey, groupKey, name: file.name, relPath: rel,
      size: file.size, chunks,
    });
    const received = new Set(start.received || []);

    let loaded = 0;
    for (let i = 0; i < chunks; i++) {
      if (received.has(i)) loaded += Math.min(chunkSize, file.size - i * chunkSize);
    }
    state.loaded = loaded;
    markTick(state);

    for (let i = 0; i < chunks; i++) {
      if (received.has(i)) continue;
      const s = i * chunkSize;
      const e = Math.min(file.size, s + chunkSize);
      const blob = file.slice(s, e);
      await postChunk(start.sid, i, blob);
      state.loaded += e - s;
      markTick(state);
      renderUploadRows();
    }
    state.status = 'done';
    toast(`「${file.name}」上传完成`);
    await refreshInfo();
  } catch (err) {
    state.status = 'error';
    state.error = err.message;
    toast('上传失败：' + err.message);
  }
  renderUploadRows();
}

function markTick(state) {
  const now = Date.now();
  const dt = (now - state.lastTick) / 1000;
  if (dt >= 0.5) {
    state.speed = Math.max(0, (state.loaded - state.lastBytes) / dt);
    state.lastBytes = state.loaded;
    state.lastTick = now;
  }
}

async function postChunk(sid, idx, blob) {
  const r = await fetch(`/api/upload/chunk/${sid}/${idx}`, {
    method: 'POST',
    body: blob,
    headers: { 'Content-Type': 'application/octet-stream' },
  });
  if (!r.ok) {
    const e = await r.json().catch(() => ({ error: '分片上传失败' }));
    throw new Error(e.error || r.statusText);
  }
}

/* ---------------- 全局操作 ---------------- */

window.downloadFile = (id) => { window.location.href = '/api/download?id=' + id; };

window.removeFile = async (id) => {
  if (!confirm('确定删除该文件吗？')) return;
  await fetch('/api/files?id=' + id, { method: 'DELETE' });
  refreshInfo();
};

/* ---------------- 事件绑定 ---------------- */

function bindEvents() {
  const dz = $('dropzone');

  dz.addEventListener('click', (e) => {
    if (e.target.id !== 'pickFiles' && e.target.id !== 'pickDir') $('fileInput').click();
  });
  $('pickFiles').onclick = (e) => { e.stopPropagation(); $('fileInput').click(); };
  $('pickDir').onclick = (e) => { e.stopPropagation(); $('dirInput').click(); };
  $('fileInput').onchange = (e) => { enqueueFiles(e.target.files); e.target.value = ''; };
  $('dirInput').onchange = (e) => { enqueueFiles(e.target.files); e.target.value = ''; };

  ['dragover', 'dragenter'].forEach((ev) =>
    dz.addEventListener(ev, (e) => { e.preventDefault(); dz.classList.add('dragover'); }));
  ['dragleave', 'drop'].forEach((ev) =>
    dz.addEventListener(ev, (e) => { e.preventDefault(); dz.classList.remove('dragover'); }));
  dz.addEventListener('drop', (e) => enqueueFiles(e.dataTransfer.files));

  $('copyBtn').onclick = () => copyText(`http://${info.host}:${info.port}`);
  $('qrBtn').onclick = () => {
    $('qrModal').classList.remove('hidden');
    $('qrImg').src = '/api/qr?t=' + Date.now();
  };
  $('modalClose').onclick = () => $('qrModal').classList.add('hidden');
  $('modalCopy').onclick = () => copyText(`http://${info.host}:${info.port}`);
  $('qrModal').addEventListener('click', (e) => {
    if (e.target === $('qrModal')) $('qrModal').classList.add('hidden');
  });

  $('chunkSize').onchange = (e) => { chunkSizeKB = +e.target.value; };
  $('applyLimit').onclick = async () => {
    const kb = Math.max(0, +$('limitInput').value || 0);
    await postJSON('/api/settings', { limitKBps: kb });
    toast(kb === 0 ? '已取消限速' : `限速 ${fmtBytes(kb * 1024)}/s`);
  };
}

document.addEventListener('DOMContentLoaded', () => {
  bindEvents();
  $('qrPreview').src = '/api/qr?t=' + Date.now();
  refreshInfo();
  setInterval(refreshInfo, 3000);
});
