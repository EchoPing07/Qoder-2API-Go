/* ═══ 页面层：日志（PAGE(key, def) 注册本页专属状态与动作） ═══ */
PAGE('logs', {
  realtime: true,

  /* ── 日志 ── */
  loadLogsDebounced(){
    clearTimeout(this._logT);
    this._logT = setTimeout(()=>this.loadLogs(1), 500);
  },
  async loadLogAccounts(){
    try{
      const r = await this.api('/admin/api/accounts');
      this.accounts = r.accounts || [];
    }catch(e){ /* 非关键：筛选下拉回退 */ }
  },
  async loadLogs(page){
    if(page<1) page = 1;
    const f = this.logFilter;
    const qs = new URLSearchParams({page, page_size:this.logPageSize});
    if(f.model) qs.set('model', f.model.trim().toLowerCase());
    if(f.region) qs.set('region', f.region);
    if(f.account_id) qs.set('account_id', f.account_id);
    if(f.key_id) qs.set('key_id', f.key_id);
    if(f.status) qs.set('status', f.status);
    try{
      const r = await this.api('/admin/api/logs?'+qs);
      this.logs = r.logs||[];
      this.logTotal = r.total||0;
      this.logPage = r.page||page;
    }catch(e){ this.toast(e.message,'err'); }
  },

  /* ── 进场 ── */
  load(){ this.loadKeys(); this.loadLogAccounts(); this.loadLogs(1); },
});
