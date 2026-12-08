/* ═══ 页面层：账号（PAGE(key, def) 注册本页专属状态与动作） ═══ */
PAGE('accounts', {
  realtime: true,

  /* ── 账号池加载 ── */
  async loadAccounts(){
    try{
      const r = await this.api('/admin/api/accounts');
      this.accounts = Array.isArray(r.accounts) ? r.accounts : [];
      if(r.pool && typeof r.pool === 'object'){
        this.pool = r.pool;
        this.poolSettings = {
          pool_strategy: r.pool.strategy || this.poolSettings.pool_strategy || 'reset_first',
          pool_session_ttl_minutes: Number(r.pool.session_ttl_minutes || this.poolSettings.pool_session_ttl_minutes || 180),
          pool_max_retry: (r.pool.max_retry !== undefined && r.pool.max_retry !== null) ? Number(r.pool.max_retry) : 2,
          pool_cool_max_minutes: Number(r.pool.cool_max_minutes || this.poolSettings.pool_cool_max_minutes || 360),
          probe_interval_minutes: Number(r.pool.probe_interval_minutes || this.poolSettings.probe_interval_minutes || 60),
        };
        if(r.pool.env_managed && typeof r.pool.env_managed === 'object'){
          this.poolEnvManaged = r.pool.env_managed;
        }
      }
      this.poolLoaded = true;
    }catch(e){
      this.poolLoaded = true;
      this.toast(e.message,'err');
    }
  },
  get stickyHitRateText(){
    if(!this.pool) return '—';
    const hit = Number(this.pool.sticky_hit_total || 0);
    const miss = Number(this.pool.sticky_miss_total || 0);
    const tot = hit + miss;
    if(!tot) return '0 / 0';
    return hit + ' / ' + tot + ' (' + ((hit / tot) * 100).toFixed(0) + '%)';
  },
  isPoolEnvPinned(field){
    return !!(this.poolEnvManaged && this.poolEnvManaged[field]);
  },

  /* ── 账号 CRUD ── */
  async createAccount(){
    const pat = (this.accountForm.pat||'').trim();
    if(!pat){ this.toast('令牌不能为空','err'); return; }
    this.busy(async()=>{
      await this.api('/admin/api/accounts',{method:'POST',body:JSON.stringify({
        pat,
        note:(this.accountForm.note||'').trim(),
        region:(this.accountForm.region||'cn')
      })});
      this.toast('账号已添加并加入号池','ok');
      this.accountModal = false;
      this.accountForm = {pat:'',note:'',region:'cn'};
      this.loadAccounts();
    })();
  },
  deleteAccount(acc){
    this.askConfirm('删除账号',
      '确定删除「'+(acc.note||acc.pat_masked||acc.id)+'」？将同步清理其会话绑定、模型冷却与统计分区。',
      ()=>{
        this.busy(async()=>{
          await this.api('/admin/api/accounts?id='+encodeURIComponent(acc.id),{method:'DELETE'});
          this.toast('账号已删除','ok');
          this.loadAccounts();
        })();
      });
  },
  editAccountNote(acc){
    this.noteForm = {id:acc.id, note:acc.note||''};
    this.noteModal = true;
  },
  async saveAccountNote(){
    this.busy(async()=>{
      await this.api('/admin/api/accounts/note',{method:'POST',body:JSON.stringify({
        id:this.noteForm.id, note:(this.noteForm.note||'').trim()
      })});
      this.toast('备注已更新','ok');
      this.noteModal = false;
      this.loadAccounts();
    })();
  },

  /* ── 正交控制：手动启停 / 探测 / 清除模型冷却 / 重置会话 ── */
  async toggleAccountDisabled(acc){
    const nextDisabled = !acc.manual_disabled;
    const action = ()=>{
      this.busy(async()=>{
        await this.api('/admin/api/accounts/toggle',{method:'POST',body:JSON.stringify({
          id:acc.id, disabled:nextDisabled
        })});
        this.toast(nextDisabled ? '已手动禁用该账号' : '已启用该账号', 'ok');
        this.loadAccounts();
      })();
    };
    if(nextDisabled){
      this.askConfirm('手动禁用账号',
        '确定手动禁用「'+(acc.note||acc.pat_masked||acc.id)+'」？',
        action,
        {detail:'手动禁用期间后台定期探测不会自动恢复此账号，需手动重新启用。', okText:'禁用'});
    }else{
      action();
    }
  },
  async probeAccount(acc){
    this.probingId = acc.id;
    try{
      const r = await this.api('/admin/api/accounts/probe',{method:'POST',body:JSON.stringify({id:acc.id})});
      if(r.skipped) this.toast('该账号已手动禁用，探测跳过','err');
      else if(r.ok) this.toast('探测完成：剩余额度 ' + this.fmtCredits(r.total_remaining ?? 0),'ok');
      else this.toast('探测失败：' + (r.msg || r.error || '未知错误'),'err');
      this.loadAccounts();
    }catch(e){ this.toast(e.message,'err'); this.loadAccounts(); }
    finally{ this.probingId = ''; }
  },
  async probeAllAccounts(){
    this.probingAll = true;
    try{
      const r = await this.api('/admin/api/accounts/probe',{method:'POST',body:JSON.stringify({})});
      const items = Array.isArray(r.items) ? r.items : [];
      if(items.length){
        const ok = items.filter(x=>x.ok).length;
        const skipped = items.filter(x=>x.skipped).length;
        this.toast('全部探测完成：'+ok+' 个可用'+(skipped?'，'+skipped+' 个手动禁用跳过':''), ok>0?'ok':'');
      }else{
        this.toast('全部探测已完成','ok');
      }
      this.loadAccounts();
    }catch(e){ this.toast(e.message,'err'); this.loadAccounts(); }
    finally{ this.probingAll = false; }
  },
  async clearModelCool(acc, cool){
    this.busy(async()=>{
      await this.api('/admin/api/accounts/clear-cool',{method:'POST',body:JSON.stringify({
        id:acc.id, model:cool.model
      })});
      this.toast('已清除 ' + cool.model + ' 的冷却','ok');
      this.loadAccounts();
    })();
  },
  resetPoolSessions(){
    this.askConfirm('重置会话绑定',
      '清空全池活跃会话粘性绑定？后续请求将按当前调度策略重新选号。',
      ()=>{
        this.busy(async()=>{
          const r = await this.api('/admin/api/pool/reset-sessions',{method:'POST',body:JSON.stringify({})});
          this.toast('已清空 ' + (r.cleared ?? 0) + ' 条会话绑定','ok');
          this.loadAccounts();
        })();
      },
      {okText:'重置', danger:false});
  },

  /* ── 号池调度设置 ── */
  async savePoolSettings(){
    const s = this.poolSettings || {};
    const ttl = Number(s.pool_session_ttl_minutes);
    const retry = Number(s.pool_max_retry);
    const coolMax = Number(s.pool_cool_max_minutes);
    const probeInt = Number(s.probe_interval_minutes);
    if(!['reset_first','balanced','credits_first'].includes(s.pool_strategy)){
      this.toast('调度策略无效','err'); return;
    }
    if(!Number.isInteger(ttl) || ttl < 5 || ttl > 1440){
      this.toast('会话粘性 TTL 需在 5–1440 分钟之间','err'); return;
    }
    if(!Number.isInteger(retry) || retry < 0 || retry > 5){
      this.toast('换号重试上限需在 0–5 次之间','err'); return;
    }
    if(!Number.isInteger(coolMax) || coolMax < 5 || coolMax > 2880){
      this.toast('冷却截断上限需在 5–2880 分钟之间','err'); return;
    }
    if(!Number.isInteger(probeInt) || probeInt < 10 || probeInt > 1440){
      this.toast('探测间隔需在 10–1440 分钟之间','err'); return;
    }
    const body = {};
    if(!this.isPoolEnvPinned('pool_strategy')) body.pool_strategy = s.pool_strategy;
    if(!this.isPoolEnvPinned('pool_session_ttl_minutes')) body.pool_session_ttl_minutes = ttl;
    if(!this.isPoolEnvPinned('pool_max_retry')) body.pool_max_retry = retry;
    if(!this.isPoolEnvPinned('pool_cool_max_minutes')) body.pool_cool_max_minutes = coolMax;
    if(!this.isPoolEnvPinned('probe_interval_minutes')) body.probe_interval_minutes = probeInt;
    this.busy(async()=>{
      await this.api('/admin/api/pool/settings',{method:'POST',body:JSON.stringify(body)});
      this.toast('号池调度设置已保存','ok');
      this.loadAccounts();
    })();
  },

  /* ── 每日签到 ── */
  async checkinAccount(acc){
    this.checkingInId = acc.id;
    try{
      const r = await this.api('/admin/api/accounts/checkin',{method:'POST',body:JSON.stringify({id:acc.id})});
      this.toast(r.message || '签到完成', r.status==='success' ? 'ok' : '');
      this.loadAccounts();
    }catch(e){ this.toast(e.message,'err'); this.loadAccounts(); }
    finally{ this.checkingInId = ''; }
  },
  async toggleAutoCheckin(acc){
    const next = !acc.auto_checkin;
    try{
      await this.api('/admin/api/accounts/checkin-setting',{method:'POST',body:JSON.stringify({
        id:acc.id, auto_checkin:next, checkin_time:acc.checkin_time||''
      })});
      acc.auto_checkin = next;
      this.toast(next ? '已开启自动签到' : '已关闭自动签到','ok');
    }catch(e){ this.toast(e.message,'err'); this.loadAccounts(); }
  },
  async setCheckinTime(acc, ev){
    const v = String(ev.target.value || '').trim();
    try{
      await this.api('/admin/api/accounts/checkin-setting',{method:'POST',body:JSON.stringify({
        id:acc.id, auto_checkin:!!acc.auto_checkin, checkin_time:v
      })});
      acc.checkin_time = v;
      this.toast('签到时间已更新','ok');
    }catch(e){ this.toast(e.message,'err'); this.loadAccounts(); }
  },
  checkinStatus(acc){
    switch(acc.last_checkin_status){
      case 'success': return '签到成功';
      case 'already': return '今日已签';
      case 'skipped': return '暂无活动';
      case 'error':   return '签到失败';
      default:        return '未签到';
    }
  },
  checkinStatusClass(acc){
    switch(acc.last_checkin_status){
      case 'success': return 'badge-ok';
      case 'error':   return 'badge-err';
      default:        return 'badge-muted';
    }
  },

  /* ── 展示格式化 ── */
  poolStateKey(acc){
    if(acc.manual_disabled || acc.auto_disabled) return 'down';
    if((acc.model_cooldowns && acc.model_cooldowns.length)) return 'partial';
    return 'ok';
  },
  poolStateText(acc){
    if(acc.manual_disabled) return '手动禁用';
    if(acc.auto_disabled === 'quota') return '额度耗尽';
    if(acc.auto_disabled === 'credential') return '凭证失效';
    if(acc.auto_disabled) return acc.auto_disabled;
    if(acc.model_cooldowns && acc.model_cooldowns.length) return '部分冷却';
    if((acc.inflight||0) > 0) return '服务中';
    return '可用';
  },
  poolStateClass(acc){
    const k = this.poolStateKey(acc);
    return k === 'ok' ? 'badge-ok' : (k === 'partial' ? 'badge-warn' : 'badge-err');
  },
  userQuotaRatio(acc){
    const total = Number(acc.user_total || 0);
    if(total <= 0) return 0;
    const rem = Number(acc.user_remaining || 0);
    const used = Math.max(0, total - rem);
    return Math.min(Math.max(used / total, 0), 1);
  },
  coolLeft(until){
    const u = Number(until || 0);
    const s = Math.max(0, u - Math.floor(Date.now()/1000));
    if(s <= 0) return '已到期';
    const h = Math.floor(s/3600), m = Math.floor((s%3600)/60), sec = s%60;
    if(h > 0) return h+'h'+m+'m';
    if(m > 0) return m+'m';
    return sec+'s';
  },
  resetCountdown(ms){
    const target = Number(ms || 0);
    if(target <= 0) return '';
    const diff = target - Date.now();
    if(diff <= 0) return '即将重置';
    const hours = Math.floor(diff / 3600000);
    if(hours >= 24){
      const days = Math.ceil(diff / 86400000);
      return days + ' 天后重置';
    }
    if(hours >= 1) return hours + ' 小时后重置';
    const mins = Math.max(1, Math.ceil(diff / 60000));
    return mins + ' 分钟后重置';
  },
  async loadCheckinDefaults(){
    try{
      const r = await this.api('/admin/api/config');
      if(r.default_checkin_time) this.defaultCheckinTime = r.default_checkin_time;
    }catch(e){ /* 非关键：保留内置默认 */ }
  },

  /* ── 进场 ── */
  load(){ this.loadAccounts(); this.loadCheckinDefaults(); },
});
