'use strict';

const icons = {
  dashboard: '<rect x="3" y="3" width="7" height="7" rx="1"/><rect x="14" y="3" width="7" height="7" rx="1"/><rect x="3" y="14" width="7" height="7" rx="1"/><rect x="14" y="14" width="7" height="7" rx="1"/>',
  volumes: '<ellipse cx="12" cy="5" rx="8" ry="3"/><path d="M4 5v7c0 1.7 3.6 3 8 3s8-1.3 8-3V5M4 12v7c0 1.7 3.6 3 8 3s8-1.3 8-3v-7"/>',
  snapshots: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2M4.5 5.5 2 5m0 0v3"/>',
  nodes: '<rect x="3" y="4" width="18" height="7" rx="2"/><rect x="3" y="13" width="18" height="7" rx="2"/><path d="M7 7.5h.01M7 16.5h.01M11 7.5h6M11 16.5h6"/>',
  repository: '<path d="M4 5.5A2.5 2.5 0 0 1 6.5 3H20v17H6.5A2.5 2.5 0 0 1 4 17.5v-12Z"/><path d="M4 6h13M8 10h8m-8 4h8"/>',
  check: '<circle cx="12" cy="12" r="9"/><path d="m8 12 3 3 5-6"/>',
  refresh: '<path d="M20 7v5h-5M4 17v-5h5"/><path d="M5.5 9A7 7 0 0 1 17 6l3 6M4 12l3 6a7 7 0 0 0 11.5-3"/>',
  theme: '<circle cx="12" cy="12" r="4"/><path d="M12 2v2m0 16v2M4.93 4.93l1.42 1.42m11.3 11.3 1.42 1.42M2 12h2m16 0h2M4.93 19.07l1.42-1.42m11.3-11.3 1.42-1.42"/>',
  logout: '<path d="M10 17l5-5-5-5m5 5H3"/><path d="M12 3h6a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2h-6"/>',
  info: '<circle cx="12" cy="12" r="9"/><path d="M12 11v5m0-8h.01"/>',
  alert: '<path d="M12 3 2.5 20h19L12 3Z"/><path d="M12 9v4m0 3h.01"/>',
};

const svg = name => `<svg viewBox="0 0 24 24" aria-hidden="true">${icons[name] || ''}</svg>`;
const escapeHTML = value => String(value ?? '').replace(/[&<>"']/g, char => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[char]));
const display = value => value === undefined || value === null || value === '' ? '—' : escapeHTML(value);
function shortenID(value, peers = []) {
  if (typeof value !== 'string' || value.length <= 8) return value;
  let length = 8;
  while (length < value.length && peers.some(peer => typeof peer === 'string' && peer !== value && peer.slice(0, length).toLowerCase() === value.slice(0, length).toLowerCase())) length++;
  return length < value.length ? `${value.slice(0, length)}…` : value;
}
function shortSnapshotID(value, snapshots = volumeSnapshots) {
  return shortenID(value, (snapshots || []).map(item => item.id));
}
const formatTime = value => {
  if (!value) return '—';
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? display(value) : escapeHTML(date.toLocaleString(undefined, {dateStyle:'medium', timeStyle:'short'}));
};
const formatUTC = value => {
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? 'unknown time' : `${date.toLocaleString(undefined, {timeZone:'UTC'})} UTC`;
};
const formatBytes = value => {
  if (value === undefined || value === null || value === '' || !Number.isFinite(Number(value)) || Number(value) < 0) return '—';
  const size = Number(value);
  if (size === 0) return '0 B';
  const units = ['B','KB','MB','GB','TB','PB'];
  const index = Math.min(Math.floor(Math.log(size) / Math.log(1024)), units.length - 1);
  return `${(size / (1024 ** index)).toFixed(index === 0 ? 0 : 1)} ${units[index]}`;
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
  dashboard: ['DASHBOARD', 'Overview', 'Repository statistics, integrity status, and maintenance operations.'],
  targets: ['REPOSITORY', 'Volumes', 'Backed-up volumes with node, schedule, retention, and health context.'],
  volume: ['VOLUME', 'Volume', 'Review this volume’s retention policy and backup history.'],
  nodes: ['INFRASTRUCTURE', 'Nodes', 'Connected Swarm agents, volume counts, and live heartbeats.'],
  node: ['NODE', 'Node', 'Local volumes on this node, ordered by onboarding status.'],
};
let currentView = 'dashboard';
let currentUserRole = '';
let selectedVolume = '';
let selectedNode = '';
let selectedSnapshot = '';
let volumeSnapshots = null;
let volumeRetention = null;
let lastDashboardState = null;
let requestSequence = 0;
let repositorySizeController = null;
let pendingAction = null;
let actionPreflight = null;
let actionController = null;
let actionDetailsText = '';
let latestQuiesceLease = '';
let mockPreviewMode = false;
const actionDialog = document.querySelector('#action-dialog');
const actionForm = document.querySelector('#action-form');
const actionDialogBody = document.querySelector('#action-dialog-body');
const actionSubmit = document.querySelector('#action-submit');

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

async function load(path, forceRefresh = false, timeoutMs = 30000, signal = null) {
  if (forceRefresh) path += `${path.includes('?') ? '&' : '?'}refresh=1`;
  const controller = new AbortController();
  const abort = () => controller.abort();
  if (signal?.aborted) abort();
  else signal?.addEventListener('abort', abort, {once:true});
  const timeout = setTimeout(abort, timeoutMs);
  try {
    const response = await fetch(path, {credentials: 'same-origin', headers: {Accept: 'application/json'}, signal: controller.signal});
    if (response.status === 401) {
      window.location.assign('/auth/login');
      throw new Error('Your session expired. Redirecting to sign in…');
    }
    const type = response.headers.get('content-type') || '';
    if (!type.includes('application/json')) throw new Error('This view is not available yet.');
    const body = await response.json();
    if (!response.ok) {
      const error = new Error(body.error?.message || 'Unable to load this view.');
      error.refresh = body.refresh;
      throw error;
    }
    return body;
  } catch (error) {
    if (error.name === 'AbortError') throw new Error(`${path.split('?')[0]} timed out. Check repository connectivity and try refreshing.`);
    throw error;
  } finally {
    clearTimeout(timeout);
    signal?.removeEventListener('abort', abort);
  }
}
function items(data, key) {
  if (Array.isArray(data)) return data;
  if (Array.isArray(data?.[key])) return data[key];
  return null;
}
function metric(icon, label, value, note) {
  return `<div class="metric"><div class="metric-label">${svg(icon)}${escapeHTML(label)}</div><div class="metric-value">${display(value)}</div><div class="metric-note">${escapeHTML(note)}</div></div>`;
}
function repositoryMetric(size, id) {
  const shortID = shortenID(id);
  const note = shortID ? `ID ${shortID}` : 'Used by swarm-backup';
  const value = size === undefined || size === null ? skeleton('112px', 'skeleton-value') : formatBytes(size);
  return `<div class="metric"><div class="metric-label">${svg('repository')}Repository size</div><div class="metric-value" id="repository-size">${value}</div><div class="metric-note">${escapeHTML(note)}<span id="repository-size-state" aria-live="polite"></span></div></div>`;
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
function skeleton(width, className = '') {
  return `<span class="skeleton ${className}" style="--skeleton-width:${width}" aria-hidden="true"></span>`;
}
function skeletonTable(headers, rows = 4) {
  const body = Array.from({length: rows}, () => `<tr>${headers.map((_, index) => `<td>${index === 0 ? `<span class="skeleton-cell-icon">${skeleton('28px', 'skeleton-square')}</span>` : ''}${skeleton(index === 0 ? '72%' : '64%', 'skeleton-line')}</td>`).join('')}</tr>`).join('');
  return `<div class="table-wrap"><table aria-hidden="true"><thead><tr>${headers.map(header => `<th scope="col">${escapeHTML(header)}</th>`).join('')}</tr></thead><tbody>${body}</tbody></table></div>`;
}
function pageSkeleton(name) {
  if (name === 'volume') {
    const cards = Array.from({length: 3}, () => `<li class="timeline-item"><div class="timeline-card skeleton-timeline-card"><div>${skeleton('35%', 'skeleton-line')} ${skeleton('52%', 'skeleton-line')}</div><div class="timeline-details">${skeleton('100px', 'skeleton-line')} ${skeleton('80px', 'skeleton-line')}</div></div></li>`).join('');
    return `<div class="page-loading-skeleton" role="status" aria-label="Loading volume timeline" aria-busy="true"><div class="skeleton-policy"><div class="skeleton-heading">${skeleton('38px', 'skeleton-square')}<div>${skeleton('110px', 'skeleton-line')}${skeleton('180px', 'skeleton-line')}</div></div>${skeleton('55%', 'skeleton-line')}${skeleton('72%', 'skeleton-line')}</div>${panel('Backup timeline', 'Loading snapshot metadata…', `<ol class="timeline">${cards}</ol>`)}</div>`;
  }
  if (name === 'dashboard') {
    const metrics = Array.from({length: 6}, () => `<div class="metric skeleton-metric">${skeleton('45%', 'skeleton-line')}${skeleton('68%', 'skeleton-value')}${skeleton('58%', 'skeleton-line')}</div>`).join('');
    return `<div class="page-loading-skeleton" role="status" aria-label="Loading overview" aria-busy="true"><div class="metrics">${metrics}</div>${panel('Repository', 'Loading repository metadata…', `<dl class="repository-details">${Array.from({length: 4}, () => `<div>${skeleton('90px', 'skeleton-line')}${skeleton('125px', 'skeleton-value')}</div>`).join('')}</dl>`)}</div>`;
  }
  if (name === 'targets') return `<div class="page-loading-skeleton" role="status" aria-label="Loading volumes" aria-busy="true">${panel('All volumes', 'Loading volume metadata…', skeletonTable(['Volume', 'Node', 'Last backup', 'Retention', 'Consistency', 'Snapshots', 'Status']))}</div>`;
  if (name === 'nodes') return `<div class="page-loading-skeleton" role="status" aria-label="Loading nodes" aria-busy="true">${panel('All nodes', 'Loading node metadata…', skeletonTable(['Node', 'Status', 'Volumes', 'Last heartbeat']))}</div>`;
  if (name === 'node') return `<div class="page-loading-skeleton" role="status" aria-label="Loading node volumes" aria-busy="true">${panel('Local volumes', 'Loading node volume inventory…', skeletonTable(['Volume', 'Status', 'Activity', 'Action']))}</div>`;
  return `<div class="page-loading-skeleton" role="status" aria-label="Loading" aria-busy="true"></div>`;
}
function table(headers, rows, emptyMessage) {
  if (!rows.length) return `<div class="empty">${escapeHTML(emptyMessage)}</div>`;
  return `<div class="table-wrap"><table><thead><tr>${headers.map(header => `<th scope="col">${escapeHTML(header)}</th>`).join('')}</tr></thead><tbody>${rows.join('')}</tbody></table></div>`;
}
function targetTable(targets) {
  if (targets === null) return '<div class="empty">Volume details are not available in this response.</div>';
  return table(['Volume', 'Node', 'Last backup', 'Retention', 'Consistency', 'Snapshots', 'Status'], targets.map(item => {
    const status = item.duplicate ? 'Duplicate' : (item.status || (item.stale === true ? 'Stale' : item.stale === false ? 'Healthy' : 'Unknown'));
    const target = typeof item.target === 'string' ? item.target : '';
    const name = target ? `<button type="button" class="volume-link" data-volume="${escapeHTML(target)}">${escapeHTML(target)}<span aria-hidden="true"> ↗</span></button>` : '—';
    return `<tr><td><span class="primary-cell"><span class="resource-icon">${svg('volumes')}</span>${name}</span></td><td>${display(item.node)}</td><td>${formatTime(item.last_backup)}</td><td>${display(item.retention)}</td><td>${display(item.consistency)}</td><td>${display(item.snapshot_count)}</td><td>${badge(status)}</td></tr>`;
  }), 'No backed-up volumes found.');
}
function volumeList(targets) {
  const search = `<div class="volume-toolbar"><label class="table-search"><span class="sr-only">Search volumes</span><input id="volume-search" type="search" placeholder="Filter volumes…" autocomplete="off"></label><span id="volume-count">${targets?.length ?? 0} volumes</span></div>`;
  return panel('All volumes', 'Select a volume to review its policy and backup timeline.', `${search}<div id="volume-table">${targetTable(targets)}</div>`);
}
function retentionLabels(item) {
  if (item.retention_pending) return '<span class="retention-skeleton" aria-hidden="true"><span class="skeleton" style="--skeleton-width:112px"></span></span>';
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
    return `<li class="timeline-item"><span class="timeline-marker" aria-hidden="true"></span><button type="button" class="timeline-card${selected ? ' selected' : ''}" data-snapshot="${escapeHTML(id)}" aria-pressed="${selected ? 'true' : 'false'}" ${id ? '' : 'disabled'}><span class="timeline-header"><span><span class="timeline-date-label">BACKUP TAKEN</span><span class="timeline-date">${formatTime(item.time)}</span><span class="timeline-name"><span class="resource-icon">${svg('snapshots')}</span><span>${display(shortSnapshotID(item.id, snapshots))}</span></span></span><span class="retention-labels">${retentionLabels(item)}</span></span><span class="timeline-details"><span><span class="detail-label">Node</span><span class="detail-value">${display(item.node)}</span></span><span><span class="detail-label">Kind</span><span class="detail-value">${display(item.kind)}</span></span></span></button></li>`;
  }).join('');
  const canRestore = currentUserRole === 'Admin' || currentUserRole === 'Operator';
  const selection = selectedSnapshot ? `<div class="selection-bar"><span>Selected restore point <strong>${escapeHTML(shortSnapshotID(selectedSnapshot, snapshots))}</strong></span><button type="button" data-action="restore" ${(!canRestore || mockPreviewMode) ? 'disabled' : ''}>Restore selected snapshot</button></div>` : '';
  return `<div class="timeline-intro"><span>${svg('info')}</span><p>Current snapshots for this volume, newest first. Retention labels show why a snapshot is kept when that information is available.</p></div><ol class="timeline">${entries}</ol>${selection}`;
}
function formatNodeVolumes(item) {
  const active = Array.isArray(item.active_targets) ? item.active_targets.length : (typeof item.targets === 'number' ? item.targets : null);
  const local = typeof item.local_volume_count === 'number' ? item.local_volume_count : null;
  if (local !== null && active !== null) return `${active} opted-in · ${local} local`;
  if (local !== null) return `${local} local`;
  if (active !== null) return `${active} opted-in`;
  return '—';
}
function nodeTable(nodes) {
  if (nodes === null) return '<div class="empty">Node details are not available in this response.</div>';
  return table(['Node', 'Status', 'Volumes', 'Last heartbeat'], nodes.map(item => {
    const nodeName = typeof item.node === 'string' ? item.node : '';
    const link = nodeName ? `<button type="button" class="volume-link" data-node="${escapeHTML(nodeName)}">${escapeHTML(nodeName)}<span aria-hidden="true"> ↗</span></button>` : '—';
    return `<tr><td><span class="primary-cell"><span class="resource-icon">${svg('nodes')}</span>${link}</span></td><td>${badge(item.status || item.docker_health)}</td><td>${escapeHTML(formatNodeVolumes(item))}</td><td>${formatTime(item.last_heartbeat)}</td></tr>`;
  }), 'No nodes found.');
}
function nodeDetailView(nodeInfo, volumes, inventoryError) {
  const info = nodeInfo || {node: selectedNode, status: 'unknown', docker_health: 'unknown'};
  const list = Array.isArray(volumes) ? volumes : [];
  const onboarded = list.filter(v => v.status === 'opted_in').sort((a, b) => String(a.name).localeCompare(String(b.name)));
  const notOnboarded = list.filter(v => v.status !== 'opted_in').sort((a, b) => String(a.name).localeCompare(String(b.name)));
  const canRelabel = (currentUserRole === 'Admin' || currentUserRole === 'Operator') && !mockPreviewMode;

  const summary = `<div class="metrics">${metric('nodes', 'Agent status', info.status || 'unknown', info.docker_health ? `Docker ${info.docker_health}` : 'Status from gRPC')}${metric('volumes', 'Onboarded', onboarded.length, 'Opted in for backup')}${metric('alert', 'Not onboarded', notOnboarded.length, 'Eligible for relabelling')}${metric('snapshots', 'Last heartbeat', info.last_heartbeat ? formatTime(info.last_heartbeat) : '—', info.arch ? `Arch ${info.arch}` : 'Agent liveness')}</div>`;

  if (inventoryError) {
    return `<button type="button" class="back-link" data-navigate="nodes">← All nodes</button>${summary}${panel('Local volumes', 'Live agent inventory is unavailable.', `<div class="empty">${escapeHTML(inventoryError)}</div>`)}`;
  }

  const onboardedRows = onboarded.map(v => {
    const target = `volume:${v.name}`;
    const btn = canRelabel ? `<button type="button" class="inline-action-button" data-action="relabel" data-prefill-node="${escapeHTML(selectedNode)}" data-prefill-target="${escapeHTML(target)}" data-prefill-key="backup.retention" data-prefill-value="${escapeHTML(v.effective_retention || '7/4')}">Edit labels</button>` : '—';
    return `<tr><td><span class="primary-cell"><span class="resource-icon">${svg('volumes')}</span><button type="button" class="volume-link" data-volume="${escapeHTML(target)}">${escapeHTML(v.name)}<span aria-hidden="true"> ↗</span></button></span></td><td>${badge(v.active ? 'Active' : 'Inactive')}</td><td>${display(v.effective_retention)}</td><td>${display(v.effective_consistency)}</td><td>${btn}</td></tr>`;
  });

  const unboardedRows = notOnboarded.map(v => {
    const target = `volume:${v.name}`;
    const statusLabel = v.status === 'invalid' ? `Invalid${v.validation_error ? ` (${v.validation_error})` : ''}` : (v.status === 'disabled' ? 'Disabled' : 'Unlabeled');
    const btn = canRelabel ? `<button type="button" class="inline-action-button" data-action="relabel" data-prefill-node="${escapeHTML(selectedNode)}" data-prefill-target="${escapeHTML(target)}" data-prefill-key="backup.enable" data-prefill-value="true">Onboard</button>` : '—';
    return `<tr><td><span class="primary-cell"><span class="resource-icon">${svg('volumes')}</span>${escapeHTML(v.name)}</span></td><td>${badge(statusLabel)}</td><td>${badge(v.active ? 'Active' : 'Inactive')}</td><td>${btn}</td></tr>`;
  });

  return `<button type="button" class="back-link" data-navigate="nodes">← All nodes</button>${summary}${panel('Onboarded volumes', 'Local volumes opted in for backup on this node.', table(['Volume', 'Activity', 'Retention', 'Consistency', 'Action'], onboardedRows, 'No onboarded volumes on this node.'))}${panel('Not onboarded', 'Eligible local volumes that can be onboarded via relabelling.', table(['Volume', 'Status', 'Activity', 'Action'], unboardedRows, 'All eligible local volumes on this node are onboarded.'))}`;
}
function dashboard(status, repository, check) {
  const data = status?.data || {};
  const checkData = check?.data || {};
  const repoData = repository?.data || {};
  const stale = data.stale;
  const size = data.repository_size_bytes ?? repoData.size_bytes;
  const repositoryID = data.repository_id ?? repoData.id;
  const healthStatus = ['passed', 'failed', 'unavailable'].includes(checkData.status) ? checkData.status : 'unknown';
  const healthCard = `<div class="health-state"><span class="health-dot ${healthStatus}"></span><div><strong>Latest integrity check ${escapeHTML(checkData.status || 'unknown')}</strong><p>${escapeHTML(checkData.detail || 'No check history is available.')}</p></div></div>`;
  const sizeValue = size === undefined || size === null ? skeleton('112px', 'skeleton-value') : formatBytes(size);
  const details = `<dl class="repository-details"><div><dt>Repository ID</dt><dd>${display(shortenID(repositoryID))}</dd></div><div><dt>Repository size</dt><dd>${sizeValue}</dd></div><div><dt>Snapshots</dt><dd>${display(data.snapshot_count)}</dd></div><div><dt>Volumes</dt><dd>${display(data.targets)}</dd></div></dl>`;
  const ops = actionPanel([{name:'init',label:'Initialize repository',role:'Admin'},{name:'prune',label:'Prune now',role:'Admin'},{name:'release',label:'Release lease',role:'Admin'}]);
  return `<div class="metrics">${metric('volumes','Volumes', data.targets, 'Backup targets')}${metric('snapshots','Snapshots', data.snapshot_count, 'Available snapshots')}${repositoryMetric(size, repositoryID)}${metric('alert','Stale volumes', stale, stale === 0 ? 'No stale targets' : 'Needs attention')}${metric('nodes','Duplicates', data.duplicates, 'Detected active copies')}${metric('check','Data check', checkData.status || 'unknown', checkData.last_check ? `Last ${formatTime(checkData.last_check)}` : checkData.detail || 'No check history available')}</div>${panel('Repository', 'Repository summary and latest rotating integrity check.', `${details}${healthCard}`)}${ops}`;
}
function renderVolumeTimeline() {
  const actions = [{name:'backup',label:'Backup now',role:'Operator'}];
  if (selectedSnapshot) actions.push({name:'restore',label:'Restore selected snapshot',role:'Operator'});
  actions.push({name:'relabel',label:'Relabel volume',role:'Operator'},{name:'forget',label:'Forget target',role:'Admin'},{name:'release',label:'Release lease',role:'Admin'});
  return `<button type="button" class="back-link" data-navigate="targets">← All volumes</button>${retentionPolicy(volumeRetention)}${panel('Backup timeline', 'When backups were taken and their retention reasons.', snapshotTimeline(volumeSnapshots))}${actionPanel(actions)}`;
}
function actionPanel(actions) {
  const controls = actions.filter(action => currentUserRole === 'Admin' || (currentUserRole === 'Operator' && action.role === 'Operator')).map(action => `<button type="button" data-action="${escapeHTML(action.name)}" ${(action.disabled || mockPreviewMode) ? `disabled title="${escapeHTML(mockPreviewMode ? 'Actions are disabled in this fictional preview' : action.title || 'This operation does not have a safe preflight') }"` : ''}>${escapeHTML(action.label)}</button>`).join('');
  const access = currentUserRole === 'Viewer' ? '<p class="empty-note">Your Viewer role is read-only.</p>' : '';
  const selected = selectedSnapshot ? `Selected restore point: ${escapeHTML(shortSnapshotID(selectedSnapshot))}` : 'Select a snapshot to prepare a restore preflight.';
  const preflight = `<div class="action-state"><span class="action-state-label">PREFLIGHT</span><strong>Not run</strong><p>${selected}</p><small>The server rechecks the action preflight immediately before execution.</small></div>`;
  const result = `<div class="action-state" id="latest-action-result"><span class="action-state-label">LATEST RESULT</span><strong>No UI operation run</strong><p>Action status and redacted result details will appear here.</p></div>`;
  return panel('Operations', 'Preflight and action results', `${access}<div class="action-buttons">${controls}</div><div class="action-feedback">${preflight}${result}</div>`);
}
function repositoryView(repository, check, status) {
  const repo = repository?.data || {};
  const health = check?.data || {};
  const summary = status?.data || {};
  const healthStatus = ['passed', 'failed', 'unavailable'].includes(health.status) ? health.status : 'unknown';
  const healthCard = `<div class="health-state"><span class="health-dot ${healthStatus}"></span><div><strong>Latest integrity check ${escapeHTML(health.status || 'unknown')}</strong><p>${escapeHTML(health.detail || 'No check history is available.')}</p></div></div>`;
  const size = repo.size_bytes ?? summary.repository_size_bytes;
  const sizeValue = size === undefined || size === null ? skeleton('112px', 'skeleton-value') : formatBytes(size);
  const details = `<dl class="repository-details"><div><dt>Repository ID</dt><dd>${display(shortenID(repo.id || summary.repository_id))}</dd></div><div><dt>Repository size</dt><dd><span id="repository-size">${sizeValue}</span> <small id="repository-size-state" aria-live="polite"></small></dd></div><div><dt>Snapshots</dt><dd>${display(summary.snapshot_count)}</dd></div><div><dt>Volumes</dt><dd>${display(summary.targets)}</dd></div></dl>`;
  return `${panel('Repository', 'Read-only repository summary.', details)}${panel('Data checks', 'The UI reports recorded information and never starts a check.', healthCard)}${actionPanel([{name:'init',label:'Initialize repository',role:'Admin'},{name:'prune',label:'Prune now',role:'Admin'},{name:'release',label:'Release lease',role:'Admin'}])}`;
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
    currentUserRole = user.role || '';
    if (currentView === 'volume' && volumeSnapshots) content.innerHTML = renderVolumeTimeline();
    else if (currentView === 'dashboard' && lastDashboardState) content.innerHTML = dashboard(lastDashboardState.status, null, lastDashboardState.check);
    else if (currentView === 'node' && selectedNode) void view('node');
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
    currentUserRole = '';
    avatarFallback.textContent = '?';
    setAvatarFallback();
  }
}
function setUserMenuOpen(open) {
  userMenuPanel.hidden = !open;
  userMenuTrigger.setAttribute('aria-expanded', String(open));
  if (open) themeSelect.focus();
  else userMenuTrigger.focus();
}
userMenuTrigger.addEventListener('click', () => setUserMenuOpen(userMenuPanel.hidden));
document.addEventListener('click', event => { if (!userMenu.contains(event.target) && !userMenuPanel.hidden) setUserMenuOpen(false); });
document.addEventListener('keydown', event => { if (event.key === 'Escape' && !userMenuPanel.hidden) setUserMenuOpen(false); });
const logoutForm = document.querySelector('form[action="/auth/logout"]');
if (logoutForm) {
  logoutForm.addEventListener('submit', async event => {
    event.preventDefault();
    try {
      await fetch('/auth/logout', {method:'POST', credentials:'same-origin', headers:{Accept:'application/json'}});
    } finally {
      window.location.assign('/auth/login');
    }
  });
}

function showError(message) {
  content.innerHTML = `<div class="panel"><div class="error-state"><strong>Unable to load this view</strong>${escapeHTML(message)}<p class="empty-note">Check your connection or try refreshing.</p></div></div>`;
}
async function loadRepositorySize(sequence, forceRefresh) {
  const controller = new AbortController();
  repositorySizeController = controller;
  try {
    const result = await load('/api/v1/repository', forceRefresh, 120000, controller.signal);
    if (sequence !== requestSequence) return;
    const value = content.querySelector('#repository-size');
    const state = content.querySelector('#repository-size-state');
    if (value) value.textContent = formatBytes(result.data?.size_bytes);
    if (state) {
      const message = result.data?.size_bytes == null ? 'Size unavailable' : result.refresh?.stale ? 'Cached size' : '';
      state.textContent = message && currentView === 'dashboard' ? ` · ${message}` : message;
      if (result.refresh?.refreshed_at) state.title = `Size refreshed ${formatUTC(result.refresh.refreshed_at)}`;
    }
  } catch (_) {
    if (sequence !== requestSequence) return;
    const value = content.querySelector('#repository-size');
    if (value) value.textContent = '—';
    const state = content.querySelector('#repository-size-state');
    if (state) state.textContent = currentView === 'dashboard' ? ' · Size unavailable' : 'Size unavailable';
  } finally {
    if (repositorySizeController === controller) repositorySizeController = null;
  }
}
function applyVolumeRetention(sequence, target, reasons, evaluatedAt = null) {
  if (sequence !== requestSequence || currentView !== 'volume' || selectedVolume !== target) return;
  for (const item of volumeSnapshots || []) {
    item.retention_pending = false;
    item.retention_reasons = reasons && Array.isArray(reasons[item.id]) ? reasons[item.id] : null;
    item.retention_evaluated_at = reasons ? evaluatedAt : null;
  }
  content.innerHTML = renderVolumeTimeline();
}
async function loadVolumeRetention(sequence, target, forceRefresh = false) {
  try {
    const body = await load(`/api/v1/targets/${encodeURIComponent(target)}/retention`, forceRefresh);
    if (sequence !== requestSequence || currentView !== 'volume' || selectedVolume !== target) return;
    const data = body.data || {};
    const reasons = data.reasons;
    const snapshotIDs = data.snapshot_ids;
    if (!reasons || typeof reasons !== 'object' || !snapshotIDs || typeof snapshotIDs !== 'object') {
      applyVolumeRetention(sequence, target, null);
      return;
    }
    const renderedIDs = new Set((volumeSnapshots || []).map(item => item.id));
    const reasonIDs = Object.keys(reasons);
    if (renderedIDs.size !== Object.keys(snapshotIDs).length || renderedIDs.size !== reasonIDs.length) {
      applyVolumeRetention(sequence, target, null);
      return;
    }
    for (const id of renderedIDs) {
      if (!snapshotIDs[id] || !Object.prototype.hasOwnProperty.call(reasons, id)) {
        applyVolumeRetention(sequence, target, null);
        return;
      }
    }
    applyVolumeRetention(sequence, target, reasons, data.evaluated_at || null);
  } catch (_) {
    applyVolumeRetention(sequence, target, null);
  }
}
async function view(name, forceRefresh = false) {
  if (!labels[name]) return;
  if (repositorySizeController) repositorySizeController.abort();
  repositorySizeController = null;
  currentView = name;
  const sequence = ++requestSequence;
  const previousContent = content.innerHTML;
  const [eyebrow, defaultTitle, description] = labels[name];
  const title = name === 'volume' ? selectedVolume : name === 'node' ? selectedNode : defaultTitle;
  document.querySelector('#page-eyebrow').textContent = eyebrow;
  document.querySelector('#page-title').textContent = title;
  document.querySelector('#page-description').textContent = description;
  document.querySelector('#breadcrumb-current').textContent = title;
  document.querySelectorAll('[data-view]').forEach(button => {
    const activeTab = name === 'volume' ? 'targets' : name === 'node' ? 'nodes' : name;
    const active = button.dataset.view === activeTab;
    button.classList.toggle('active', active);
    if (active) button.setAttribute('aria-current', 'page'); else button.removeAttribute('aria-current');
  });
  const keepPreviousView = forceRefresh && previousContent && !previousContent.includes('page-loading-skeleton');
  if (forceRefresh || !keepPreviousView) {
    content.innerHTML = pageSkeleton(name);
    previewNotice.hidden = true;
    document.querySelector('#last-updated').textContent = '';
  }
  try {
    let body;
    let rendered;
    let needsRepositorySize = false;
    let retentionRefresh = null;
    if (name === 'dashboard') {
      const [status, check] = await Promise.all([
        load('/api/v1/status?metadata=1', forceRefresh), load('/api/v1/repository/check', forceRefresh),
      ]);
      body = status;
      lastDashboardState = {status, check};
      mockPreviewMode = body?.refresh?.source === 'mock';
      rendered = dashboard(status, null, check);
      needsRepositorySize = status.data?.repository_size_bytes == null;
    } else if (name === 'node') {
      const nodesBody = await load('/api/v1/nodes', forceRefresh);
      if (sequence !== requestSequence) return;
      body = nodesBody;
      mockPreviewMode = body?.refresh?.source === 'mock';
      const allNodes = items(nodesBody.data, 'nodes') || [];
      const nodeInfo = allNodes.find(item => item.node === selectedNode) || {node: selectedNode};
      let nodeVolumes = [];
      let inventoryError = '';
      try {
        const volBody = await load(`/api/v1/nodes/${encodeURIComponent(selectedNode)}/volumes`, forceRefresh);
        if (sequence !== requestSequence) return;
        nodeVolumes = Array.isArray(volBody.data?.volumes) ? volBody.data.volumes : [];
        if (volBody.refresh?.refreshed_at) body = volBody;
      } catch (err) {
        inventoryError = err.message || 'Node is not connected to the manager.';
      }
      rendered = nodeDetailView(nodeInfo, nodeVolumes, inventoryError);
    } else {
      const path = name === 'volume' ? `/api/v1/targets/${encodeURIComponent(selectedVolume)}/snapshots?metadata=1` : name === 'targets' ? '/api/v1/targets?metadata=1' : `/api/v1/${name}`;
      body = await load(path, forceRefresh);
      if (sequence !== requestSequence) return;
      mockPreviewMode = body?.refresh?.source === 'mock';
      if (name === 'targets') rendered = volumeList(items(body.data, 'targets'));
      if (name === 'volume') {
        const snapshots = items(body.data, 'snapshots');
        volumeSnapshots = snapshots === null ? null : snapshots.filter(item => !item.target || item.target === selectedVolume);
        for (const item of volumeSnapshots || []) {
          item.retention_pending = true;
          item.retention_reasons = null;
        }
        volumeRetention = typeof body.data?.retention === 'string' ? body.data.retention : null;
        if (volumeSnapshots && !volumeSnapshots.some(item => item.id === selectedSnapshot)) selectedSnapshot = '';
        rendered = renderVolumeTimeline();
        retentionRefresh = loadVolumeRetention(sequence, selectedVolume, forceRefresh);
      }
      if (name === 'nodes') rendered = panel('All nodes', 'Nodes associated with your backups.', nodeTable(items(body.data, 'nodes')));
    }
    if (sequence !== requestSequence) return;
    content.innerHTML = rendered;
    const repositorySizeRefresh = needsRepositorySize ? loadRepositorySize(sequence, forceRefresh) : null;
    previewNotice.hidden = body?.refresh?.source !== 'mock';
    if (body?.refresh?.refreshed_at) {
      const refreshed = formatUTC(body.refresh.refreshed_at);
      const lastUpdated = document.querySelector('#last-updated');
      lastUpdated.classList.toggle('stale', Boolean(body.refresh.stale));
      lastUpdated.textContent = body.refresh.stale ? `Cached data · last refreshed ${refreshed} · refresh needed` : `Updated ${refreshed}`;
    }
    if (forceRefresh) {
      await Promise.all([repositorySizeRefresh, retentionRefresh].filter(Boolean));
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
const refreshButton = document.querySelector('#refresh');
refreshButton.addEventListener('click', async () => {
  if (refreshButton.disabled) return;
  refreshButton.disabled = true;
  refreshButton.setAttribute('aria-busy', 'true');
  refreshButton.setAttribute('aria-label', 'Refreshing data');
  try {
    await view(currentView, true);
  } finally {
    refreshButton.disabled = false;
    refreshButton.setAttribute('aria-busy', 'false');
    refreshButton.setAttribute('aria-label', 'Refresh data');
  }
});

function initialActionRequest(action) {
  const latestNode = [...(volumeSnapshots || [])].sort((a, b) => Date.parse(b.time) - Date.parse(a.time)).find(item => item.node)?.node || '';
  const request = {target: selectedVolume || '', node: latestNode};
  if (action === 'restore') { request.snapshot = selectedSnapshot; request.settings = {}; }
  if (action === 'relabel') request.settings = {set:{}, unset:[], quiesce:true};
  if (action === 'release') return {settings:{lease:latestQuiesceLease}};
  if (action === 'forget' || action === 'prune' || action === 'init') return action === 'forget' ? {target:selectedVolume} : {};
  return request;
}
function fillChoiceSelect(select, choices, selectedValue, placeholder) {
  if (!select) return;
  select.replaceChildren(new Option(placeholder, ''));
  for (const choice of choices) select.add(new Option(choice.label, choice.value));
  select.value = choices.some(choice => choice.value === selectedValue) ? selectedValue : '';
}
async function loadActionSnapshots(actionState, target, preferredSnapshot = '') {
  const select = actionDialogBody.querySelector('#action-snapshot');
  if (!select) return;
  fillChoiceSelect(select, [], '', target ? 'Loading snapshots…' : 'Select a target first');
  if (!target) return;
  try {
    const body = await load(`/api/v1/targets/${encodeURIComponent(target)}/snapshots?metadata=1`);
    if (pendingAction !== actionState || !actionDialog.open || actionState.action !== 'restore' || actionState.request.target !== target) return;
    const snapshots = items(body.data, 'snapshots') || [];
    const choices = snapshots.filter(item => typeof item.id === 'string').map(item => ({
      value: item.id,
      label: `${shortSnapshotID(item.id, snapshots)} · ${item.kind || 'snapshot'} · ${formatTime(item.time)}`,
    }));
    fillChoiceSelect(select, choices, preferredSnapshot, choices.length ? 'Select a snapshot' : 'No snapshots available');
  } catch (_) {
    if (pendingAction === actionState && actionDialog.open) fillChoiceSelect(select, [], '', 'Snapshots unavailable');
  }
}
async function loadActionChoices(actionState) {
  const targetSelect = actionDialogBody.querySelector('#action-target');
  const nodeSelect = actionDialogBody.querySelector('#action-node');
  if (!targetSelect && !nodeSelect) return;
  const requests = [];
  if (targetSelect) requests.push(load('/api/v1/targets?metadata=1').then(value => ['targets', value]));
  if (nodeSelect) requests.push(load('/api/v1/swarm/nodes', true).then(value => ['nodes', value]));
  const results = await Promise.allSettled(requests);
  if (pendingAction !== actionState || !actionDialog.open) return;
  let targetInfo = [];
  let nodes = [];
  for (const result of results) {
    if (result.status !== 'fulfilled') continue;
    const [kind, body] = result.value;
    if (kind === 'targets') targetInfo = items(body.data, 'targets') || [];
    if (kind === 'nodes') nodes = Array.isArray(body.data?.nodes) ? body.data.nodes.filter(node => typeof node === 'string' && node) : [];
  }
  actionState.targetChoices = targetInfo;
  actionState.nodeChoices = nodes;
  if (targetSelect) {
    const choices = targetInfo.filter(item => typeof item.target === 'string').map(item => ({value:item.target, label:item.target}));
    fillChoiceSelect(targetSelect, choices, actionState.request.target, choices.length ? 'Select a volume' : 'Volumes unavailable');
    actionState.request.target = targetSelect.value;
  }
  if (nodeSelect) {
    const selectedTarget = targetInfo.find(item => item.target === actionState.request.target);
    const preferredNode = nodes.includes(actionState.request.node) ? actionState.request.node : nodes.includes(selectedTarget?.node) ? selectedTarget.node : nodes[0] || '';
    actionState.request.node = preferredNode;
    fillChoiceSelect(nodeSelect, nodes.map(node => ({value:node, label:node})), preferredNode, nodes.length ? 'Select an available node' : 'No online agents');
    if (actionState.action === 'relabel' && nodeSelect.value) {
      void loadRelabelNodeVolumes(actionState, nodeSelect.value);
    }
  }
  if (actionState.action === 'release') {
    void loadActiveLeases(actionState);
  }
  if (actionState.action === 'restore') void loadActionSnapshots(actionState, actionState.request.target, actionState.request.snapshot);
}
async function loadRelabelNodeVolumes(actionState, nodeName) {
  const targetSelect = actionDialogBody?.querySelector('#action-target');
  if (!targetSelect || !nodeName) return;
  targetSelect.innerHTML = '<option value="">Loading local volumes…</option>';
  try {
    const response = await fetch(`/api/v1/nodes/${encodeURIComponent(nodeName)}/volumes`, {credentials:'same-origin', headers:{Accept:'application/json'}});
    const body = await response.json();
    if (pendingAction !== actionState) return;
    const volumes = Array.isArray(body?.data?.volumes) ? body.data.volumes : [];
    const options = volumes.map(v => ({
      value: `volume:${v.name}`,
      label: `${v.name} (${v.status}${v.active ? ' · active' : ' · inactive'})`,
    }));
    fillChoiceSelect(targetSelect, options, actionState.request.target, options.length ? 'Select a local volume to relabel' : 'No eligible local volumes reported');
  } catch (_) {
    if (pendingAction === actionState) fillChoiceSelect(targetSelect, [], '', 'Local volume inventory unavailable');
  }
}
async function loadActiveLeases(actionState) {
  const leaseSelect = actionDialogBody?.querySelector('#action-lease');
  if (!leaseSelect) return;
  try {
    const response = await fetch('/api/v1/leases', {credentials:'same-origin', headers:{Accept:'application/json'}});
    const body = await response.json();
    if (pendingAction !== actionState) return;
    const leases = Array.isArray(body?.data) ? body.data : [];
    const options = leases.map(l => ({value:l.lease_id, label:`${shortSnapshotID(l.lease_id)} · ${l.target} (${l.purpose})`}));
    fillChoiceSelect(leaseSelect, options, actionState.request.settings?.lease || '', options.length ? 'Select an active lease' : 'No active quiesce leases');
  } catch (_) {
    if (pendingAction === actionState) fillChoiceSelect(leaseSelect, [], '', 'Active leases unavailable');
  }
}
function showActionDialog(action, prefill = null) {
  if (!actionDialog || !actionForm) return;
  const req = initialActionRequest(action);
  if (prefill?.node) req.node = prefill.node;
  if (prefill?.target) req.target = prefill.target;
  pendingAction = {action, request:req};
  actionPreflight = null;
  let fields = '';
  if (action === 'relabel') {
    const defaultKey = prefill?.labelKey || 'backup.enable';
    const defaultVal = prefill?.labelValue || 'true';
    fields += '<label class="dialog-field">Node<select name="node" id="action-node" required><option value="">Loading connected agents…</option></select></label>';
    fields += '<label class="dialog-field">Local volume<select name="target" id="action-target" required><option value="">Select a node first…</option></select></label>';
    fields += `<label class="dialog-field">Backup label key<input name="label-key" value="${escapeHTML(defaultKey)}" required></label><label class="dialog-field">New value<input name="label-value" value="${escapeHTML(defaultVal)}" required></label>`;
    fields += '<label class="dialog-check"><input name="quiesce" type="checkbox" checked><span>Quiesce referencing Swarm services during relabel.</span></label><label class="dialog-check"><input name="force" type="checkbox"><span>Force past local consumer checks.</span></label>';
  } else {
    if (['backup','restore','forget'].includes(action)) fields += '<label class="dialog-field">Target<select name="target" id="action-target" required><option value="">Loading volumes…</option></select></label>';
    if (['backup','restore'].includes(action)) fields += '<label class="dialog-field">Node<select name="node" id="action-node" required><option value="">Loading connected agents…</option></select></label>';
  }
  if (action === 'backup') fields += '<label class="dialog-check"><input name="include-inactive" type="checkbox"><span>Include inactive volumes (not mounted by a running container).</span></label>';
  if (action === 'release') fields += '<label class="dialog-field">Active lease<select name="lease" id="action-lease" required><option value="">Loading active leases…</option></select></label>';
  if (action === 'restore') fields += '<label class="dialog-field">Snapshot<select name="snapshot" id="action-snapshot" required><option value="">Loading snapshots…</option></select></label><label class="dialog-field">Restore as volume name (optional)<input name="as-volume" placeholder="Leave empty to restore original name" autocomplete="off" spellcheck="false"></label><label class="dialog-check"><input name="overwrite" type="checkbox"><span>Overwrite the destination volume.</span></label><label class="dialog-check"><input name="safety-copy" type="checkbox"><span>Create a safety copy before overwriting.</span></label><label class="dialog-check"><input name="force" type="checkbox"><span>Force past service-reference checks.</span></label><label class="dialog-check"><input name="quiesce" type="checkbox"><span>Quiesce referencing Swarm services.</span></label>';
  const warning = ['forget','prune','release'].includes(action) ? `<div class="dialog-warning">Destructive action: review the scope and impact carefully before continuing.</div>` : '';
  actionDialog.querySelector('#action-dialog-title').textContent = ({init:'Initialize repository',backup:'Backup now',restore:'Restore snapshot',relabel:'Relabel volume',forget:'Forget target',prune:'Prune repository',release:'Release lease'})[action] || 'Review action';
  actionDialogBody.innerHTML = `${warning}${fields}<p class="dialog-error" id="action-dialog-error" hidden></p>`;
  actionSubmit.type = 'submit';
  actionSubmit.onclick = null;
  actionSubmit.textContent = 'Run preflight';
  actionSubmit.disabled = false;
  const actionState = pendingAction;
  const targetSelect = actionDialogBody.querySelector('#action-target');
  const nodeSelect = actionDialogBody.querySelector('#action-node');
  nodeSelect?.addEventListener('change', () => {
    if (pendingAction !== actionState) return;
    actionState.request.node = nodeSelect.value;
    if (actionState.action === 'relabel') {
      actionState.request.target = '';
      void loadRelabelNodeVolumes(actionState, nodeSelect.value);
    }
  });
  targetSelect?.addEventListener('change', () => {
    if (pendingAction !== actionState) return;
    actionState.request.target = targetSelect.value;
    const target = actionState.targetChoices?.find(item => item.target === targetSelect.value);
    if (actionState.action !== 'relabel' && target?.node && actionState.nodeChoices?.includes(target.node) && nodeSelect) {
      nodeSelect.value = target.node;
      actionState.request.node = target.node;
    }
    if (actionState.action === 'restore') {
      actionState.request.snapshot = '';
      void loadActionSnapshots(actionState, targetSelect.value);
    }
  });
  actionDialog.showModal();
  void loadActionChoices(actionState);
}
function actionFormRequest() {
  const data = new FormData(actionForm);
  const action = pendingAction.action;
  const request = {...pendingAction.request};
  if (data.has('target')) request.target = String(data.get('target')).trim();
  if (data.has('node')) request.node = String(data.get('node')).trim();
  if (data.has('snapshot')) request.snapshot = String(data.get('snapshot')).trim();
  if (action === 'backup') request.settings = {include_inactive:data.has('include-inactive')};
  if (action === 'restore') request.settings = {as:String(data.get('as-volume') || '').trim(), overwrite:data.has('overwrite'), safety_copy:data.has('safety-copy'), force:data.has('force'), quiesce:data.has('quiesce')};
  if (action === 'relabel') request.settings = {set:{[String(data.get('label-key')).trim()]:String(data.get('label-value'))}, unset:[], quiesce:data.has('quiesce'), force:data.has('force')};
  if (action === 'release') request.settings = {lease:String(data.get('lease')).trim()};
  return request;
}
async function postAction(path, request, signal) {
  const response = await fetch(path, {method:'POST', credentials:'same-origin', headers:{Accept:'application/json','Content-Type':'application/json'}, body:JSON.stringify(request), signal});
  if (response.status === 401) {
    window.location.assign('/auth/login');
    throw new Error('Your session expired. Redirecting to sign in…');
  }
  const body = await response.json();
  if (!response.ok && !body.data) throw new Error(body.error?.message || 'Action request failed.');
  return body;
}
function shortenHashesInText(value) {
  return String(value)
    .replace(/(\b(?:snapshot(?:_id)?|repository_id|safety_copy(?:_id)?|run_id|job_id)=)([a-f0-9]{9,64})\b/gi, (_, prefix, id) => prefix + shortSnapshotID(id))
    .replace(/(--snapshot(?:=|\s+))([a-f0-9]{9,64})\b/gi, (_, prefix, id) => prefix + shortSnapshotID(id))
    .replace(/("(?:id|snapshot|snapshot_id|repository_id|safety_copy(?:_id)?|run_id|job_id)"\s*:\s*")([a-f0-9]{9,64})(")/gi, (_, prefix, id, suffix) => prefix + shortSnapshotID(id) + suffix);
}
function formatActionDetails(data) {
  const hashKeys = new Set(['id', 'snapshot', 'snapshot_id', 'repository_id', 'safety_copy', 'safety_copy_id', 'run_id', 'job_id']);
  return JSON.stringify(data, (key, value) => {
    if (typeof value !== 'string') return value;
    if (hashKeys.has(key) && /^[a-f0-9]{9,64}$/i.test(value)) return shortSnapshotID(value);
    return shortenHashesInText(value);
  }, 2);
}
function actionDetailsMarkup(data) {
  actionDetailsText = JSON.stringify(data, null, 2);
  return `<pre class="dialog-impact">${escapeHTML(formatActionDetails(data))}</pre><button type="button" class="copy-details-button" data-copy-action-details>Copy full details</button>`;
}
function showActionError(message) {
  const error = actionDialogBody.querySelector('#action-dialog-error');
  if (error) { error.textContent = shortenHashesInText(message); error.hidden = false; }
}
function renderActionImpact(impact) {
  const warning = ['forget','prune','release'].includes(pendingAction.action) ? '<div class="dialog-warning">Destructive action: review this impact before confirming.</div>' : '';
  actionDialogBody.innerHTML = `${warning}${actionDetailsMarkup(impact)}<label class="dialog-check"><input id="action-acknowledge" type="checkbox"><span>I reviewed this preflight and acknowledge the displayed impact.</span></label><p class="dialog-error" id="action-dialog-error" hidden></p>`;
  actionSubmit.textContent = 'Confirm and run action';
  actionSubmit.disabled = true;
  actionDialogBody.querySelector('#action-acknowledge').addEventListener('change', event => { actionSubmit.disabled = !event.target.checked; });
}
function showActionResult(data) {
  if (data.status === 'completed' && typeof data.result?.output === 'string') {
    try {
      const output = JSON.parse(data.result.output);
      if (typeof output.lease === 'string') latestQuiesceLease = output.lease;
    } catch (_) { /* Other sb actions return text output. */ }
  }
  const result = document.querySelector('#latest-action-result');
  if (result) result.innerHTML = `<span class="action-state-label">LATEST RESULT</span><strong>${escapeHTML(data.status || 'unknown')}</strong><p>${escapeHTML(shortenHashesInText(data.error?.message || data.result?.output || 'No result detail returned.'))}</p>${data.error?.retryable ? '<small>This failure may be transient. Close and start a new action to retry after reviewing a fresh preflight.</small>' : ''}<small>Run ID: ${escapeHTML(shortenID(data.run_id) || '—')}</small>`;
}
if (actionDialog && actionForm) {
  actionDialog.querySelector('#action-dialog-close')?.addEventListener('click', () => actionDialog.close());
  actionDialog.querySelector('#action-cancel')?.addEventListener('click', () => actionDialog.close());
  actionDialog.addEventListener('close', () => { if (actionController) actionController.abort(); actionController = null; pendingAction = null; actionPreflight = null; actionDetailsText = ''; });
  actionDialogBody.addEventListener('click', async event => {
    const button = event.target.closest('[data-copy-action-details]');
    if (!button) return;
    try {
      await navigator.clipboard.writeText(actionDetailsText);
      button.textContent = 'Copied full details';
    } catch (_) {
      button.textContent = 'Copy unavailable';
    }
  });
  actionForm.addEventListener('submit', async event => {
    event.preventDefault();
    if (!pendingAction) return;
    actionSubmit.disabled = true;
    try {
      if (!actionPreflight) {
        actionSubmit.textContent = 'Preparing preflight…';
        const request = actionFormRequest();
        actionController = new AbortController();
        const result = await postAction(`/api/v1/actions/${encodeURIComponent(pendingAction.action)}/preflight`, request, actionController.signal);
        actionController = null;
        actionPreflight = result.data;
        pendingAction.request = request;
        renderActionImpact(actionPreflight.impact);
      } else {
        actionSubmit.textContent = 'Running action…';
        actionController = new AbortController();
        const result = await postAction(`/api/v1/actions/${encodeURIComponent(pendingAction.action)}`,  {...pendingAction.request, preflight_id:actionPreflight.preflight_id, acknowledged:true}, actionController.signal);
        actionController = null;
        showActionResult(result.data || {});
        actionDialogBody.innerHTML = actionDetailsMarkup(result.data || {});
        actionSubmit.type = 'button';
        actionSubmit.textContent = 'Close';
        actionSubmit.disabled = false;
        actionSubmit.onclick = () => actionDialog.close();
      }
    } catch (error) {
      actionController = null;
      if (error.name === 'AbortError') {
        showActionResult({status:'cancelled', error:{message:'Action request was cancelled.'}});
        if (actionDialog.open) actionDialog.close();
        return;
      }
      if (actionPreflight) {
        actionPreflight = null;
        actionSubmit.textContent = 'Re-run preflight';
      } else {
        actionSubmit.textContent = 'Run preflight';
      }
      showActionError(error.message);
      actionSubmit.disabled = false;
    }
  });
}
content.addEventListener('input', event => {
  if (event.target.id !== 'volume-search') return;
  const query = event.target.value.trim().toLowerCase();
  const rows = [...content.querySelectorAll('#volume-table tbody tr')];
  let visible = 0;
  rows.forEach(row => { row.hidden = !row.textContent.toLowerCase().includes(query); if (!row.hidden) visible++; });
  const count = content.querySelector('#volume-count');
  if (count) count.textContent = `${visible} ${visible === 1 ? 'volume' : 'volumes'}`;
});
content.addEventListener('click', event => {
  const action = event.target.closest('[data-action]');
  if (action) {
    const prefill = (action.dataset.prefillNode || action.dataset.prefillTarget) ? {
      node: action.dataset.prefillNode || '',
      target: action.dataset.prefillTarget || '',
      labelKey: action.dataset.prefillKey || '',
      labelValue: action.dataset.prefillValue || '',
    } : null;
    showActionDialog(action.dataset.action, prefill);
    return;
  }
  const node = event.target.closest('[data-node]');
  if (node) { selectedNode = node.dataset.node; view('node'); return; }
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
