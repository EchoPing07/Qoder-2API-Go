/* ═══ 页面层：模型（PAGE(key, def) 注册本页专属状态与动作） ═══ */
PAGE('models', {
  realtime: true,

  get regionStatusList(){
    const regs = (this.catalog && this.catalog.regions) || {};
    return [
      regs.cn || { region:'cn', has_accounts:false, count:0, fetched_at:'', last_error:'', models:[] },
      regs.global || { region:'global', has_accounts:false, count:0, fetched_at:'', last_error:'', models:[] },
    ];
  },
  get allModelsList(){
    const regs = (this.catalog && this.catalog.regions) || {};
    const out = [];
    for(const key of ['cn', 'global']){
      const r = regs[key];
      if(!r || !Array.isArray(r.models)) continue;
      for(const m of r.models){
        out.push(Object.assign({}, m, { region: m.region || key }));
      }
    }
    return out;
  },
  get filteredModels(){
    const rf = this.modelRegionFilter || 'all';
    const kw = String(this.modelKeyword || '').trim().toLowerCase();
    return this.allModelsList.filter(m => {
      if(rf !== 'all' && m.region !== rf) return false;
      if(!kw) return true;
      const extId = this.canonicalModelID(m);
      const disp = String(m.display_name || '').toLowerCase();
      const key = String(m.key || '').toLowerCase();
      const tags = Array.isArray(m.tags) ? m.tags.join(' ').toLowerCase() : '';
      return extId.includes(kw) || disp.includes(kw) || key.includes(kw) || tags.includes(kw);
    });
  },
  fmtModelTokens(n){
    const v = Number(n || 0);
    if(!Number.isFinite(v) || v <= 0) return '—';
    if(v >= 1000000){
      const m = v / 1000000;
      return (Number.isInteger(m) ? m : m.toFixed(1).replace(/\.0$/, '')) + 'M';
    }
    if(v >= 1000){
      const k = v / 1000;
      return (Number.isInteger(k) ? k : k.toFixed(1).replace(/\.0$/, '')) + 'K';
    }
    return String(v);
  },
  modelThinkingEfforts(m){
    const t = m && m.thinking;
    if(!t || !t.has_config) return [];
    const list = [];
    if(t.can_disable) list.push('off');
    const efforts = Array.isArray(t.efforts) ? t.efforts : [];
    for(const ef of efforts){
      if(ef === 'off' && t.can_disable) continue;
      list.push(ef);
    }
    return list;
  },

  /* ── 进场 ── */
  load(){ this.loadModels(); },
});
