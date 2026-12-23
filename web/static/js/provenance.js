// Shared decision provenance derivation and gallery reason formatting.
// Uses the server-provided asset.provenance when present and mirrors the
// backend logic locally for live SSE/gallery updates that lack it.

const STATUS_LABELS = {
  kept: '已保留',
  review: '待复核',
  filtered: '已过滤',
  pending: '待处理',
  error: '错误',
};

const ROUTING_LABELS = {
  weighted: '综合加权',
  or: '宽松召回 OR',
  and: '严格匹配 AND',
  primary: '仅核心匹配',
};

function statusLabel(status) {
  if (!status) return '待处理';
  return STATUS_LABELS[status] || status;
}

function normalizeRoutingMode(mode) {
  const m = String(mode || '').trim().toLowerCase();
  if (!m || m === 'auto') return 'weighted';
  return ROUTING_LABELS[m] ? m : 'weighted';
}

function routingModeLabel(mode) {
  return ROUTING_LABELS[normalizeRoutingMode(mode)] || ROUTING_LABELS.weighted;
}

function normalizeProvenance(raw) {
  return {
    stage: raw?.stage || 'pending',
    label: raw?.label || '待评估',
    summary: raw?.summary || '',
    metrics: raw?.metrics && typeof raw.metrics === 'object' ? raw.metrics : {},
  };
}

function findExcludeHit(ruleSet, reasonTag, scores) {
  const rt = String(reasonTag || '').trim().toLowerCase();
  if (!rt || !ruleSet || !Array.isArray(ruleSet.checks)) return null;
  for (const c of ruleSet.checks) {
    if (!c || c.type !== 'exclude' || c.enabled === false) continue;
    const cTag = String(c.tag || '').trim().toLowerCase();
    const cName = String(c.name || '').trim().toLowerCase();
    if (rt !== cTag && rt !== cName) continue;
    const disp = String(c.tag || '').trim() || String(c.name || '').trim().toUpperCase();
    const label = String(c.label || '').trim() || String(c.name || '').trim();
    const rawScore = scores ? scores[c.name] : undefined;
    const num = rawScore === undefined || rawScore === null ? NaN : Number(rawScore);
    return {
      tag: disp,
      label,
      score: Number.isFinite(num) ? num : null,
    };
  }
  return null;
}

export function deriveProvenance(asset, ruleSet) {
  if (!asset) {
    return {
      stage: 'pending',
      label: '待评估',
      summary: '尚未评估，等待筛选任务生成判定',
      metrics: {},
    };
  }
  if (asset.provenance && asset.provenance.stage) {
    const prov = normalizeProvenance(asset.provenance);
    if (prov.summary || prov.metrics) return prov;
  }
  const decision = asset.decision || null;
  const status = asset.status || decision?.status || 'pending';
  const reasonTag = String(asset.reason_tag ?? decision?.reason_tag ?? '').trim();
  const manualOverride = Boolean(asset.manual_override ?? decision?.manual_override);
  const scores = asset.scores || decision?.scores || {};
  const matchScore = asset.match_score ?? decision?.match_score ?? null;
  const latencyMs = Number(asset.latency_ms ?? decision?.latency_ms ?? 0) || 0;
  const errorMsg = String(asset.error_msg || decision?.error_msg || '').trim();

  if (!decision && !manualOverride && !reasonTag && !errorMsg && status === 'pending') {
    return {
      stage: 'pending',
      label: '待评估',
      summary: '尚未评估，等待筛选任务生成判定',
      metrics: {},
    };
  }

  if (manualOverride) {
    const label = reasonTag === 'manual_batch' ? '人工批量覆盖' : '人工覆盖';
    let summary = `人工指定为「${statusLabel(status)}」`;
    if (reasonTag && reasonTag !== 'manual' && reasonTag !== 'manual_batch') {
      summary += `（原标签：${reasonTag}）`;
    }
    const metrics = {};
    if (matchScore !== null && matchScore !== undefined) metrics.match_score = String(matchScore);
    if (latencyMs > 0) metrics.latency_ms = `${latencyMs}ms`;
    return { stage: 'manual', label, summary, metrics };
  }

  if (reasonTag === 'SEMANTIC-SKIP') {
    const metrics = {};
    let summary = 'SigLIP 语义粗排判定相关度过低，已跳过 d1 精判并直接按过滤处理';
    const prob = Number(scores.semantic_prob);
    if (scores.semantic_prob !== undefined && scores.semantic_prob !== null && Number.isFinite(prob)) {
      metrics.semantic_prob = `${prob.toFixed(1)}%`;
      summary = `SigLIP 语义粗排判定相关度仅 ${prob.toFixed(1)}%，低于粗召回阈值，已跳过 d1 精判并直接按过滤处理`;
    }
    if (matchScore !== null && matchScore !== undefined) metrics.match_score = String(matchScore);
    return { stage: 'semantic_skip', label: 'SigLIP 粗排跳过', summary, metrics };
  }

  if (reasonTag === 'BURST-SKIP') {
    const metrics = {};
    let summary = '复用同组连拍代表帧的过滤结论，未再调用 d1 精判';
    const sharpness = Number(asset.vision?.sharpness);
    if (Number.isFinite(sharpness) && sharpness > 0) {
      metrics.sharpness = sharpness.toFixed(2);
      summary += `（本帧清晰度 ${sharpness.toFixed(2)}）`;
    }
    if (matchScore !== null && matchScore !== undefined) metrics.match_score = String(matchScore);
    return { stage: 'burst_skip', label: '连拍聚类跳过', summary, metrics };
  }

  if (status === 'error') {
    const metrics = {};
    if (latencyMs > 0) metrics.latency_ms = `${latencyMs}ms`;
    return {
      stage: 'error',
      label: '评估异常',
      summary: `d1 精判评估异常：${errorMsg || '未返回错误信息'}`,
      metrics,
    };
  }

  if (status === 'kept' || status === 'review' || status === 'filtered') {
    const calibrated = Boolean(ruleSet?.routing?.calibration);
    const mode = normalizeRoutingMode(ruleSet?.routing?.mode);
    const stage = calibrated ? 'calibrated_route' : 'd1_route';
    const label = calibrated ? 'd1 精判 · 校准路由' : `d1 精判 · ${routingModeLabel(mode)}`;
    const metrics = {};
    const scoreText = matchScore === null || matchScore === undefined ? '—' : String(matchScore);
    if (matchScore !== null && matchScore !== undefined) metrics.match_score = scoreText;
    metrics.latency_ms = `${latencyMs}ms`;
    metrics.routing_mode = calibrated ? '校准路由' : routingModeLabel(mode);
    let summary = `d1 精判输出「${statusLabel(status)}」（匹配分 ${scoreText}）`;
    summary += calibrated ? '，经自动校准模型重算分流' : `，按分流策略「${routingModeLabel(mode)}」路由`;
    const hit = findExcludeHit(ruleSet, reasonTag, scores);
    if (hit) {
      metrics.exclude_tag = hit.tag;
      if (hit.score !== null) {
        metrics.exclude_score = hit.score.toFixed(1);
        summary += `；命中排除项「${hit.label}」（${hit.tag}，分值 ${hit.score.toFixed(1)}）`;
      } else {
        summary += `；命中排除项「${hit.label}」（${hit.tag}）`;
      }
    }
    return { stage, label, summary, metrics };
  }

  return {
    stage: 'pending',
    label: '待评估',
    summary: '尚未评估，等待筛选任务生成判定',
    metrics: {},
  };
}

// Format the raw reason tag into a concise Chinese phrase for gallery cards
// while returning the raw tag for the hover title tooltip.
export function formatReasonDisplay(asset) {
  if (!asset) return { text: '', raw: '' };
  const reasonTag = String(asset.reason_tag || asset.decision?.reason_tag || '').trim();
  const errorMsg = String(asset.error_msg || asset.decision?.error_msg || '').trim();
  const raw = reasonTag || errorMsg || '';
  let text = '';
  if (reasonTag === 'SEMANTIC-SKIP') {
    const scores = asset.scores || asset.decision?.scores || {};
    const prob = Number(scores.semantic_prob);
    if (scores.semantic_prob !== undefined && scores.semantic_prob !== null && Number.isFinite(prob)) {
      text = `SigLIP 跳过 · ${Math.round(prob)}%`;
    } else {
      text = 'SigLIP 跳过';
    }
  } else if (reasonTag === 'BURST-SKIP') {
    text = '连拍跳过';
  } else if (reasonTag === 'manual_batch') {
    text = '批量人工';
  } else if (reasonTag === 'manual') {
    text = '人工覆盖';
  } else if (reasonTag === 'HIGH MATCH') {
    text = '高匹配';
  } else if (reasonTag === 'BORDERLINE') {
    text = '边界复核';
  } else if (reasonTag === 'OFF-BRIEF') {
    text = '偏离需求';
  } else if (reasonTag) {
    text = reasonTag;
  } else if (errorMsg) {
    text = `异常: ${errorMsg}`;
  } else if ((asset.status || 'pending') === 'pending') {
    text = '尚未评估';
  }
  if (asset.manual_override && reasonTag && reasonTag !== 'manual' && reasonTag !== 'manual_batch') {
    text += ' · 人工';
  }
  return { text, raw: raw || text };
}
