const listeners = new Map();

export const state = {
  sources: [],
  currentSourceId: localStorage.getItem('decision_hub_source') || '',
  folders: [],
  ruleSets: [],
  activeRule: null,
  workingRule: null,
  workingDirty: false,
  thresholdDirty: false,
  selectedTemplateId: localStorage.getItem('decision_hub_template') || '',
  checksUndoStack: [],
  generatedCandidates: null,
  generatedRoutingMode: null,
  briefDirtyForAutoGen: false,
  strictnessChoice: null,
  lastGeneratedBrief: '',
  calibrationDismissedKey: '',
  scope: {
    sinceDays: '0',
    customDays: '',
    folder: '',
    mediaType: '',
    visionFilter: '',
    unprocessedOnly: true,
  },
  embedStatus: {
    available: false,
    running: false,
    indexed: 0,
    total: 0,
    model_id: '',
    device: '',
    dim: 0,
    last_error: '',
  },
  task: null,
  taskList: [],
  sseStatus: 'connecting',
  gallery: {
    items: [],
    total: 0,
    page: 0,
    pageSize: 48,
    hasMore: false,
    loading: false,
    loadingMore: false,
    error: '',
    counts: { all: 0, kept: 0, review: 0, filtered: 0, pending: 0, error: 0 },
    statusTab: 'all',
    q: '',
    sort: 'score_desc',
    checkName: '',
    checkMin: '',
    density: 'normal',
    semanticMode: false,
    semanticActive: false,
    semanticQuery: '',
    semanticLoading: false,
    semanticError: '',
    semanticTotal: 0,
    semanticIndexed: 0,
    semanticModelId: '',
  },
  batchMode: false,
  lastSelectedAssetId: null,
  previewOpen: false,
  previewSidebarOpen: true,
  previewAutoNext: localStorage.getItem('decision_hub_auto_next') !== '0',
  selected: new Set(),
  currentAssetId: null,
  currentAsset: null,
  inspectorFrames: [],
  inspectorPreviewIndex: 0,
  settings: null,
  lanUrls: [],
  pairingToken: '',
  cleanup: {
    tab: 'pending',
    pendingLoaded: false,
    pending: [],
    filters: { reason: '', folder: '', maxScore: '' },
    trashEntries: [],
    trashTotalSize: 0,
    queueLoaded: false,
    intentsPending: [],
    intentsConfirmed: [],
    duplicates: null,
    duplicateSelection: new Set(),
    selectedCleanup: new Set(),
  },
  modalsOpen: new Set(),
};

export function on(evt, fn) {
  if (!listeners.has(evt)) listeners.set(evt, new Set());
  listeners.get(evt).add(fn);
  return () => listeners.get(evt)?.delete(fn);
}

export function emit(evt, payload) {
  const set = listeners.get(evt);
  if (!set) return;
  for (const fn of [...set]) {
    try { fn(payload); } catch (err) { console.error('listener error', evt, err); }
  }
}

export function persistenceSet(key, value) {
  if (key === 'source') {
    state.currentSourceId = value || '';
    localStorage.setItem('decision_hub_source', value || '');
  } else if (key === 'template') {
    state.selectedTemplateId = value || '';
    if (value) localStorage.setItem('decision_hub_template', value);
    else localStorage.removeItem('decision_hub_template');
  }
}

export function currentSource() {
  return state.sources.find((s) => s.id === state.currentSourceId) || null;
}

export function currentRuleSet() {
  return state.activeRule;
}

export function scopeDays() {
  if (state.scope.sinceDays === 'custom') {
    const n = parseInt(state.scope.customDays, 10);
    return Number.isFinite(n) && n > 0 ? n : 0;
  }
  return parseInt(state.scope.sinceDays, 10) || 0;
}

export function toast(message, kind = 'info') {
  const box = document.getElementById('toastContainer');
  if (!box) return;
  const node = document.createElement('div');
  node.className = `toast ${kind}`;
  node.textContent = message;
  box.appendChild(node);
  setTimeout(() => node.remove(), 3200);
}

let confirmResolver = null;
export function confirmAction(title, message, okLabel = '确认', danger = true) {
  return new Promise((resolve) => {
    const modal = document.getElementById('confirmModal');
    document.getElementById('confirmTitle').textContent = title;
    document.getElementById('confirmMessage').textContent = message;
    const okBtn = document.getElementById('confirmOkBtn');
    okBtn.textContent = okLabel;
    okBtn.className = danger ? 'btn btn-danger' : 'btn btn-primary';
    modal.classList.remove('hidden');
    confirmResolver = (result) => {
      modal.classList.add('hidden');
      confirmResolver = null;
      resolve(result);
    };
  });
}
export function resolveConfirm(result) {
  if (confirmResolver) confirmResolver(result);
}
