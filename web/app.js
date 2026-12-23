'use strict';

const icons = {
  dashboard: '<rect x="3" y="3" width="7" height="7" rx="1"/><rect x="14" y="3" width="7" height="7" rx="1"/><rect x="3" y="14" width="7" height="7" rx="1"/><rect x="14" y="14" width="7" height="7" rx="1"/>',
  volumes: '<ellipse cx="12" cy="5" rx="8" ry="3"/><path d="M4 5v7c0 1.7 3.6 3 8 3s8-1.3 8-3V5M4 12v7c0 1.7 3.6 3 8 3s8-1.3 8-3v-7"/>',
  snapshots: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2M4.5 5.5 2 5m0 0v3"/>',
  nodes: '<rect x="3" y="4" width="18" height="7" rx="2"/><rect x="3" y="13" width="18" height="7" rx="2"/><path d="M7 7.5h.01M7 16.5h.01M11 7.5h6M11 16.5h6"/>',
  refresh: '<path d="M20 7v5h-5M4 17v-5h5"/><path d="M5.5 9A7 7 0 0 1 17 6l3 6M4 12l3 6a7 7 0 0 0 11.5-3"/>',
  theme: '<circle cx="12" cy="12" r="4"/><path d="M12 2v2m0 16v2M4.93 4.93l1.42 1.42m11.3 11.3 1.42 1.42M2 12h2m16 0h2M4.93 19.07l1.42-1.42m11.3-11.3 1.42-1.42"/>',
  info: '<circle cx="12" cy="12" r="9"/><path d="M12 11v5m0-8h.01"/>',
  alert: '<path d="M12 3 2.5 20h19L12 3Z"/><path d="M12 9v4m0 3h.01"/>',
};

const svg = name => `<svg viewBox="0 0 24 24" aria-hidden="true">${icons[name] || ''}</svg>`;
const escapeHTML = value => String(value ?? '').replace(/[&<>"']/g, char => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[char]));
const display = value => value === undefined || value === null || value === '' ? '—' : escapeHTML(value);
const formatTime = value => {
  if (!value) return '—';
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? display(value) : escapeHTML(date.toLocaleString(undefined, {dateStyle:'medium', timeStyle:'short'}));
};
const formatUTC = value => {
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? 'unknown time' : `${date.toLocaleString(undefined, {timeZone:'UTC'})} UTC`;
};
const content = document.querySelector('#content');
const previewNotice = document.querySelector('#preview-notice');
const themeSelect = document.querySelector('#theme-select');
const userMenu = document.querySelector('#user-menu');
const userMenuTrigger = document.querySelector('#user-menu-trigger');
const userMenuPanel = document.querySelector('#user-menu-panel');
const avatarFallback = document.querySelector('#avatar-fallback');
const avatarImage = document.querySelector('#avatar-image');
const profileName = document.querySelector('#profile-name');
const profileRole = document.querySelector('#profile-role');
const labels = {
  dashboard: ['DASHBOARD', 'Overview', 'A clear view of your backups, all in one place.'],
  targets: ['REPOSITORY', 'Volumes', 'Browse the volumes in your backup repository.'],
  volume: ['VOLUME', 'Volume', 'Review this volume’s retention policy and backup history.'],
  nodes: ['INFRASTRUCTURE', 'Nodes', 'See the nodes associated with your backups.'],
};
let currentView = 'dashboard';
let selectedVolume = '';
let selectedSnapshot = '';
let volumeSnapshots = null;
let volumeRetention = null;
let requestSequence = 0;

function applyTheme(theme) {
  const selected = ['system', 'dark', 'light'].includes(theme) ? theme : 'system';
  if (selected === 'system') delete document.documentElement.dataset.theme;
  else document.documentElement.dataset.theme = selected;
  themeSelect.value = selected;
  try { localStorage.setItem('swarm-backup-theme', selected); } catch (_) { /* Appearance still works for this page. */ }
}
try { applyTheme(localStorage.getItem('swarm-backup-theme') || 'system'); } catch (_) { applyTheme('system'); }
themeSelect.addEventListener('change', event => applyTheme(event.target.value));
document.querySelectorAll('[data-icon]').forEach(element => { element.innerHTML = svg(element.dataset.icon); });

async function load(path, forceRefresh = false) {
  if (forceRefresh) path += `${path.includes('?') ? '&' : '?'}refresh=1`;
  const response = await fetch(path, {credentials: 'same-origin', headers: {Accept: 'application/json'}});
  const type = response.headers.get('content-type') || '';
  if (!type.includes('application/json')) throw new Error('This view is not available yet.');
  const body = await response.json();
  if (!response.ok) {
    const error = new Error(body.error?.message || 'Unable to load this view.');
    error.refresh = body.refresh;
    throw error;
  }
  return body;
}
function items(data, key) {
  if (Array.isArray(data)) return data;
  if (Array.isArray(data?.[key])) return data[key];
  return null;
}
function metric(icon, label, value, note) {
  return `<div class="metric"><div class="metric-label">${svg(icon)}${escapeHTML(label)}</div><div class="metric-value">${display(value)}</div><div class="metric-note">${escapeHTML(note)}</div></div>`;
}
function badge(status) {
  const label = String(status || 'Unknown');
  const normalized = label.toLowerCase();
  const tone = ['healthy','ready','online','success','successful'].includes(normalized) ? 'good' : ['stale','unhealthy','offline','failed','error'].includes(normalized) ? 'warn' : 'neutral';
  return `<span class="badge ${tone}">${escapeHTML(label)}</span>`;
}
function panel(title, subtitle, body, action = '') {
  return `<div class="section-heading"><div><h2>${escapeHTML(title)}</h2>${subtitle ? `<p>${escapeHTML(subtitle)}</p>` : ''}</div>${action}</div><div class="panel">${body}</div>`;
}
function table(headers, rows, emptyMessage) {
  if (!rows.length) return `<div class="empty">${escapeHTML(emptyMessage)}</div>`;
  return `<div class="table-wrap"><table><thead><tr>${headers.map(header => `<th scope="col">${escapeHTML(header)}</th>`).join('')}</tr></thead><tbody>${rows.join('')}</tbody></table></div>`;
}
function targetTable(targets) {
  if (targets === null) return '<div class="empty">Volume details are not available in this response.</div>';
  return table(['Volume', 'Node', 'Last backup', 'Retention', 'Status'], targets.map(item => {
    const status = item.status || (item.stale === true ? 'Stale' : item.stale === false ? 'Healthy' : 'Unknown');
    const target = typeof item.target === 'string' ? item.target : '';
    const name = target ? `<button type="button" class="volume-link" data-volume="${escapeHTML(target)}">${escapeHTML(target)}<span aria-hidden="true"> ↗</span></button>` : '—';
    return `<tr><td><span class="primary-cell"><span class="resource-icon">${svg('volumes')}</span>${name}</span></td><td>${display(item.node)}</td><td>${formatTime(item.last_backup)}</td><td>${display(item.retention)}</td><td>${badge(status)}</td></tr>`;
  }), 'No volumes found.');
}
function retentionLabels(item) {
  if (!Array.isArray(item.retention_reasons)) return '<span class="badge neutral">Not evaluated</span>';
  const labels = [];
  if (item.retention_reasons.includes('daily')) labels.push('<span class="retention-badge daily">Daily</span>');
  if (item.retention_reasons.includes('weekly')) labels.push('<span class="retention-badge weekly">Weekly</span>');
  return labels.length ? labels.join('') : '<span class="badge neutral">No daily / weekly reason</span>';
}
function retentionPolicy(value) {
  const match = typeof value === 'string' ? /^(\d+)\/(\d+)$/.exec(value) : null;
  if (!match) return `<section class="policy-card"><div class="policy-heading"><span class="policy-icon">${svg('info')}</span><div><h2>Retention policy unavailable</h2><p>The policy used by the latest backup could not be determined.</p></div></div>${policyExplanation()}</section>`;
  const daily = Number(match[1]);
  const weekly = Number(match[2]);
  return `<section class="policy-card"><div class="policy-heading"><span class="policy-icon">${svg('snapshots')}</span><div><div class="policy-overline">THIS VOLUME’S RETENTION</div><h2>${display(value)} <span>· daily / weekly</span></h2></div></div><div class="policy-counts"><div><strong>${display(daily)}</strong><span>backup days</span></div><div><strong>${display(weekly)}</strong><span>backup weeks</span></div></div><p class="policy-summary">Keep the most recent snapshot from each of the ${display(daily)} most recent days with backups and each of the ${display(weekly)} most recent weeks with backups. These can overlap. The newest successful backup is also retained.</p>${policyExplanation()}</section>`;
}
function policyExplanation() {
  return `<details class="policy-details"><summary>How retention is configured</summary><div><p>Set a volume label such as <code>backup.retention=7/4</code> (daily / weekly). Without that label, <code>SB_DEFAULT_RETENTION</code> applies; its default is <code>7/4</code>.</p><p>The prune service reads the policy from this volume’s latest successful backup. A changed setting is reflected after a new successful backup records it.</p><p>Daily and weekly counts refer to calendar periods with backups—not guaranteed durations. One snapshot can satisfy both. At least the latest backup is retained, and safety copies follow a separate policy.</p><p>There is no fixed expiry date: future backups or policy changes can change what is retained.</p></div></details>`;
}
function snapshotTimeline(snapshots) {
  if (snapshots === null) return '<div class="empty">Snapshot details are not available in this response.</div>';
  if (!snapshots.length) return '<div class="empty">No snapshots found for this volume.</div>';
  const sorted = [...snapshots].sort((a, b) => {
    const first = Date.parse(a.time);
    const second = Date.parse(b.time);
    return (Number.isFinite(second) ? second : -Infinity) - (Number.isFinite(first) ? first : -Infinity);
  });
  const entries = sorted.map(item => {
    const id = typeof item.id === 'string' ? item.id : '';
    const selected = id && id === selectedSnapshot;
    return `<li class="timeline-item"><span class="timeline-marker" aria-hidden="true"></span><button type="button" class="timeline-card${selected ? ' selected' : ''}" data-snapshot="${escapeHTML(id)}" aria-pressed="${selected ? 'true' : 'false'}" ${id ? '' : 'disabled'}><span class="timeline-header"><span><span class="timeline-date-label">BACKUP TAKEN</span><span class="timeline-date">${formatTime(item.time)}</span><span class="timeline-name"><span class="resource-icon">${svg('snapshots')}</span><span>${display(item.id)}</span></span></span><span class="retention-labels">${retentionLabels(item)}</span></span><span class="timeline-details"><span><span class="detail-label">Node</span><span class="detail-value">${display(item.node)}</span></span><span><span class="detail-label">Kind</span><span class="detail-value">${display(item.kind)}</span></span></span></button></li>`;
  }).join('');
  const selection = selectedSnapshot ? `<div class="selection-bar"><span>Selected restore point <strong>${escapeHTML(selectedSnapshot)}</strong></span><button type="button" disabled title="Restore is not available in v1">Restore <span>· Coming later</span></button></div>` : '';
  return `<div class="timeline-intro"><span>${svg('info')}</span><p>Current snapshots for this volume, newest first. Retention labels show why a snapshot is kept when that information is available.</p></div><ol class="timeline">${entries}</ol>${selection}`;
}
function nodeTable(nodes) {
  if (nodes === null) return '<div class="empty">Node details are not available in this response.</div>';
  return table(['Node', 'Status', 'Volumes', 'Last heartbeat'], nodes.map(item => `<tr><td><span class="primary-cell"><span class="resource-icon">${svg('nodes')}</span>${display(item.node)}</span></td><td>${badge(item.status || item.docker_health)}</td><td>${display(item.targets ?? item.active_targets)}</td><td>${formatTime(item.last_heartbeat)}</td></tr>`), 'No nodes found.');
}
function dashboard(status, targets) {
  const data = status?.data || {};
  const allTargets = items(targets?.data, 'targets');
  const stale = data.stale;
  return `<div class="metrics">${metric('volumes','Volumes', data.targets ?? allTargets?.length, 'Backup targets')}${metric('snapshots','Snapshots', data.snapshot_count, 'Available snapshots')}${metric('alert','Needs attention', stale, stale === 0 ? 'No stale targets' : 'Stale targets')}${metric('nodes','Duplicates', data.duplicates, 'Detected active copies')}</div>${panel('Volumes', 'A look at your backup targets.', targetTable(allTargets), '<button class="link-button" type="button" data-navigate="targets">View all →</button>')}`;
}
function renderVolumeTimeline() {
  return `<button type="button" class="back-link" data-navigate="targets">← All volumes</button>${retentionPolicy(volumeRetention)}${panel('Backup timeline', 'When backups were taken and their retention reasons.', snapshotTimeline(volumeSnapshots))}`;
}
function setAvatarFallback() {
  avatarImage.hidden = true;
  avatarImage.removeAttribute('src');
  avatarFallback.hidden = false;
}
async function loadUserProfile() {
  try {
    const response = await load('/api/v1/session');
    const user = response.data || {};
    profileName.textContent = user.display_name || 'Signed in user';
    profileRole.textContent = user.role || '';
    avatarFallback.textContent = (user.initials || '?').slice(0, 3);
    const picture = typeof user.picture_url === 'string' ? user.picture_url : '';
    if (!picture || new URL(picture, window.location.href).protocol !== 'https:') { setAvatarFallback(); return; }
    avatarImage.referrerPolicy = 'no-referrer';
    avatarImage.onload = () => { avatarImage.hidden = false; avatarFallback.hidden = true; };
    avatarImage.onerror = setAvatarFallback;
    avatarImage.src = picture;
  } catch (_) {
    profileName.textContent = 'Signed in user';
    profileRole.textContent = '';
    avatarFallback.textContent = '?';
    setAvatarFallback();
  }
}
function setUserMenuOpen(open) {
  userMenuPanel.hidden = !open;
  userMenuTrigger.setAttribute('aria-expanded', String(open));
  if (open) userMenuPanel.querySelector('[role="menuitem"]')?.focus();
  else userMenuTrigger.focus();
}
userMenuTrigger.addEventListener('click', () => setUserMenuOpen(userMenuPanel.hidden));
document.addEventListener('click', event => { if (!userMenu.contains(event.target) && !userMenuPanel.hidden) setUserMenuOpen(false); });
document.addEventListener('keydown', event => { if (event.key === 'Escape' && !userMenuPanel.hidden) setUserMenuOpen(false); });

function showError(message) {
  content.innerHTML = `<div class="panel"><div class="error-state"><strong>Unable to load this view</strong>${escapeHTML(message)}<p class="empty-note">Check your connection or try refreshing.</p></div></div>`;
}
async function view(name, forceRefresh = false) {
  if (!labels[name]) return;
  currentView = name;
  const sequence = ++requestSequence;
  const previousContent = content.innerHTML;
  const [eyebrow, defaultTitle, description] = labels[name];
  const title = name === 'volume' ? selectedVolume : defaultTitle;
  document.querySelector('#page-eyebrow').textContent = eyebrow;
  document.querySelector('#page-title').textContent = title;
  document.querySelector('#page-description').textContent = description;
  document.querySelector('#breadcrumb-current').textContent = title;
  document.querySelectorAll('[data-view]').forEach(button => {
    const active = button.dataset.view === (name === 'volume' ? 'targets' : name);
    button.classList.toggle('active', active);
    if (active) button.setAttribute('aria-current', 'page'); else button.removeAttribute('aria-current');
  });
  const keepPreviousView = forceRefresh && previousContent && !previousContent.includes('loading');
  if (!keepPreviousView) {
    content.innerHTML = '<div class="panel"><div class="loading">Loading…</div></div>';
    previewNotice.hidden = true;
    document.querySelector('#last-updated').textContent = '';
  }
  try {
    let body;
    let rendered;
    if (name === 'dashboard') {
      const responses = await Promise.allSettled([load('/api/v1/status', forceRefresh), load('/api/v1/targets', forceRefresh)]);
      if (responses.some(result => result.status === 'rejected')) throw responses.find(result => result.status === 'rejected').reason;
      body = responses.find(result => result.status === 'fulfilled')?.value;
      rendered = dashboard(responses[0].value, responses[1].value);
    } else {
      const path = name === 'volume' ? `/api/v1/targets/${encodeURIComponent(selectedVolume)}/snapshots` : name === 'targets' ? '/api/v1/targets' : `/api/v1/${name}`;
      body = await load(path, forceRefresh);
      if (sequence !== requestSequence) return;
      if (name === 'targets') rendered = panel('All volumes', 'Select a volume to review its policy and backup timeline.', targetTable(items(body.data, 'targets')));
      if (name === 'volume') {
        const snapshots = items(body.data, 'snapshots');
        volumeSnapshots = snapshots === null ? null : snapshots.filter(item => !item.target || item.target === selectedVolume);
        volumeRetention = typeof body.data?.retention === 'string' ? body.data.retention : null;
        if (volumeSnapshots && !volumeSnapshots.some(item => item.id === selectedSnapshot)) selectedSnapshot = '';
        rendered = renderVolumeTimeline();
      }
      if (name === 'nodes') rendered = panel('All nodes', 'Nodes associated with your backups.', nodeTable(items(body.data, 'nodes')));
    }
    if (sequence !== requestSequence) return;
    content.innerHTML = rendered;
    previewNotice.hidden = body?.refresh?.source !== 'mock';
    if (body?.refresh?.refreshed_at) {
      const refreshed = formatUTC(body.refresh.refreshed_at);
      const lastUpdated = document.querySelector('#last-updated');
      lastUpdated.classList.toggle('stale', Boolean(body.refresh.stale));
      lastUpdated.textContent = body.refresh.stale ? `Cached data · last refreshed ${refreshed} · refresh needed` : `Updated ${refreshed}`;
    }
  } catch (error) {
    if (sequence !== requestSequence) return;
    if (keepPreviousView && error.refresh?.stale) {
      content.innerHTML = previousContent;
      const refreshed = error.refresh.refreshed_at ? formatUTC(error.refresh.refreshed_at) : 'unknown time';
      const lastUpdated = document.querySelector('#last-updated');
      lastUpdated.classList.add('stale');
      lastUpdated.textContent = `Refresh failed · showing cached view from ${refreshed}`;
      return;
    }
    showError(error.message);
  }
}
document.querySelectorAll('[data-view]').forEach(button => button.addEventListener('click', () => view(button.dataset.view)));
document.querySelector('#refresh').addEventListener('click', () => view(currentView, true));
content.addEventListener('click', event => {
  const volume = event.target.closest('[data-volume]');
  if (volume) { selectedVolume = volume.dataset.volume; selectedSnapshot = ''; volumeSnapshots = null; volumeRetention = null; view('volume'); return; }
  const snapshot = event.target.closest('[data-snapshot]');
  if (snapshot && snapshot.dataset.snapshot) {
    selectedSnapshot = snapshot.dataset.snapshot;
    content.innerHTML = renderVolumeTimeline();
    const selected = [...content.querySelectorAll('[data-snapshot]')].find(item => item.dataset.snapshot === selectedSnapshot);
    selected?.focus();
    return;
  }
  const button = event.target.closest('[data-navigate]');
  if (button) view(button.dataset.navigate);
});
loadUserProfile();
view(currentView);
