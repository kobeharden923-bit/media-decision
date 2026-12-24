import { state, on, emit, resolveConfirm, toast } from './state.js';
import { initSources, loadSources } from './sources.js';
import { initRulesets, loadRuleSets, loadActiveRule, renderRulesets } from './rulesets.js';
import { initGallery, loadAssets, updateCheckFilterOptions, scheduleCalibrationPreview } from './gallery.js';
import { initInspector, closePreview } from './inspector.js';
import { initTasks, loadTasks, renderTaskUI, connectSSE } from './tasks.js';
import { initCleanup, openCleanupModal } from './cleanup.js';
import { initSettings, loadSettings } from './settings.js';

function closeFloatingMenus() {
  let closed = false;
  document.querySelectorAll('.float-menu').forEach((menu) => {
    if (!menu.classList.contains('hidden')) {
      menu.classList.add('hidden');
      closed = true;
    }
  });
  document.querySelectorAll('#engineStatusBtn, #viewFilterMenuBtn, #batchMoreBtn, #exportMenuBtn').forEach((btn) => {
    btn.setAttribute('aria-expanded', 'false');
  });
  return closed;
}

function bindModals() {
  document.addEventListener('click', (e) => {
    document.querySelectorAll('.float-menu').forEach((menu) => {
      if (menu.classList.contains('hidden')) return;
      const wrap = menu.parentElement;
      if (wrap && !wrap.contains(e.target)) menu.classList.add('hidden');
    });
  });
  document.querySelectorAll('[data-close]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const id = btn.dataset.close;
      document.getElementById(id)?.classList.add('hidden');
    });
  });
  document.getElementById('confirmCancelBtn')?.addEventListener('click', () => resolveConfirm(false));
  document.getElementById('confirmOkBtn')?.addEventListener('click', () => resolveConfirm(true));
  document.querySelectorAll('.modal').forEach((modal) => {
    modal.addEventListener('mousedown', (e) => {
      if (e.target === modal && modal.id !== 'tokenModal') {
        if (modal.id === 'previewModal') closePreview();
        else modal.classList.add('hidden');
        if (modal.id === 'confirmModal') resolveConfirm(false);
      }
    });
  });
  document.addEventListener('keydown', (e) => {
    if (e.key !== 'Escape') return;
    if (closeFloatingMenus()) return;
    for (const id of ['rulePreviewModal', 'similarRescueModal', 'cleanupModal', 'settingsModal', 'pairModal', 'saveTemplateModal', 'calibrationPreviewModal', 'confirmModal', 'previewModal']) {
      const modal = document.getElementById(id);
      if (modal && !modal.classList.contains('hidden')) {
        if (id === 'previewModal') closePreview();
        else modal.classList.add('hidden');
        if (id === 'confirmModal') resolveConfirm(false);
        break;
      }
    }
  });
}

function bindMobileTabs() {
  const nav = document.getElementById('mobileTabs');
  if (!nav) return;
  nav.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-tab]');
    if (!btn) return;
    const tab = btn.dataset.tab;
    if (tab === 'cleanup') {
      openCleanupModal('pending');
      return;
    }
    document.body.classList.remove('mobile-tab-sources', 'mobile-tab-browse');
    document.body.classList.add(`mobile-tab-${tab}`);
    nav.querySelectorAll('button[data-tab]').forEach((b) => b.classList.toggle('active', b === btn));
  });
}

async function bootstrap() {
  initSources();
  initRulesets();
  initGallery();
  initInspector();
  initTasks();
  initCleanup();
  initSettings();
  bindModals();
  bindMobileTabs();

  // Initial data load; individual failures are surfaced by api() 401 dialog.
  await loadSettings();
  try {
    await loadSources(false);
  } catch (err) {
    console.error('loadSources failed', err);
  }
  await Promise.all([
    loadRuleSets(false).catch((err) => console.error('loadRuleSets failed', err)),
    loadActiveRule(false).catch((err) => console.error('loadActiveRule failed', err)),
  ]);
  updateCheckFilterOptions();
  renderRulesets();
  renderTaskUI();
  if (state.currentSourceId) {
    await loadTasks();
    await loadAssets();
    scheduleCalibrationPreview(0);
  }
  // Keep task UI in sync when switching sources/rulesets.
  on('source-changed', () => renderTaskUI());
  on('ruleset-rerouted', () => renderTaskUI());
  on('active-rule-updated', async (evt) => {
    if (state.workingDirty || state.thresholdDirty) return;
    const sig = evt?.signature || evt?.rule_signature || evt?.data?.signature || evt?.data?.rule_signature;
    if (!sig || state.activeRule?.signature === sig) return;
    try {
      await loadActiveRule(false);
      updateCheckFilterOptions();
      renderRulesets();
      renderTaskUI();
      emit('ruleset-changed');
    } catch (err) {
      console.error('reload active rule failed', err);
    }
  });
  on('task-status-changed', () => {
    if (state.sseStatus !== 'connected') connectSSE();
  });
  document.body.dataset.ready = 'true';
}

bootstrap().catch((err) => {
  console.error(err);
  toast(`初始化失败: ${err?.message || err}`, 'error');
});
