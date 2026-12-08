/* ═══ 页面层：设置（PAGE(key, def) 注册本页专属状态与动作） ═══ */
PAGE('settings', {
  realtime: true,

  /* ── 环境变量锁定检查 ── */
  isConfigEnvPinned(field){
    const env = (this.config && this.config.env_managed) || {};
    return !!env[field];
  },
  get isCorsEnvPinned(){
    return this.isConfigEnvPinned('cors_enabled') || this.isConfigEnvPinned('cors_origins');
  },

  /* ── 加载配置 ── */
  async loadConfig(){
    try{
      const r = await this.api('/admin/api/config');
      this.config = {
        host: r.host || '0.0.0.0',
        port: r.port || 10081,
        chat_timeout_seconds: r.chat_timeout_seconds || 120,
        idle_timeout_seconds: r.idle_timeout_seconds || 300,
        max_concurrency: r.max_concurrency || 1,
        log_retention_days: r.log_retention_days || 90,
        log_max_entries: r.log_max_entries || 2000,
        default_checkin_time: r.default_checkin_time || '10:15',
        cors_enabled: !!r.cors_enabled,
        cors_origins: r.cors_origins || '',
        reasoning_guard_enabled: r.reasoning_guard_enabled !== undefined ? !!r.reasoning_guard_enabled : true,
        reasoning_mismatch_mode: r.reasoning_mismatch_mode || 'snap_up',
        reasoning_none_fallback: r.reasoning_none_fallback !== undefined ? !!r.reasoning_none_fallback : true,
        credits_endpoint_enabled: r.credits_endpoint_enabled !== undefined ? !!r.credits_endpoint_enabled : true,
        env_managed: (r.env_managed && typeof r.env_managed === 'object') ? r.env_managed : {},
      };
    }catch(e){ this.toast(e.message,'err'); }
  },

  /* ── 保存配置（PUT /admin/api/config） ── */
  async saveConfig(){
    const c = this.config || {};
    const body = {};

    if(!this.isConfigEnvPinned('host')){
      let host = String(c.host == null ? '' : c.host).trim();
      if(!host) host = '0.0.0.0';
      body.host = host;
    }
    if(!this.isConfigEnvPinned('port')){
      const port = parseInt(c.port, 10);
      if(!port || port < 1 || port > 65535){ this.toast('端口需在 1–65535 之间','err'); return; }
      body.port = port;
    }
    if(!this.isConfigEnvPinned('chat_timeout_seconds') && c.chat_timeout_seconds !== '' && c.chat_timeout_seconds != null){
      const ct = parseInt(c.chat_timeout_seconds, 10);
      if(!ct || ct < 1 || ct > 3600){ this.toast('Chat 超时需在 1–3600 秒之间','err'); return; }
      body.chat_timeout_seconds = ct;
    }
    if(!this.isConfigEnvPinned('idle_timeout_seconds') && c.idle_timeout_seconds !== '' && c.idle_timeout_seconds != null){
      const it = parseInt(c.idle_timeout_seconds, 10);
      if(!it || it < 1 || it > 3600){ this.toast('流空闲超时需在 1–3600 秒之间','err'); return; }
      body.idle_timeout_seconds = it;
    }
    if(!this.isConfigEnvPinned('max_concurrency') && c.max_concurrency !== '' && c.max_concurrency != null){
      const mc = parseInt(c.max_concurrency, 10);
      if(!mc || mc < 1 || mc > 32){ this.toast('单号最大并发需在 1–32 之间','err'); return; }
      body.max_concurrency = mc;
    }
    if(!this.isConfigEnvPinned('log_retention_days') && c.log_retention_days !== '' && c.log_retention_days != null){
      const lr = parseInt(c.log_retention_days, 10);
      if(!lr || lr < 1 || lr > 3650){ this.toast('日志保留天数需在 1–3650 之间','err'); return; }
      body.log_retention_days = lr;
    }
    if(!this.isConfigEnvPinned('log_max_entries') && c.log_max_entries !== '' && c.log_max_entries != null){
      const lm = parseInt(c.log_max_entries, 10);
      if(!lm || lm < 100 || lm > 50000){ this.toast('日志条数上限需在 100–50000 之间','err'); return; }
      body.log_max_entries = lm;
    }
    if(!this.isConfigEnvPinned('default_checkin_time') && c.default_checkin_time !== '' && c.default_checkin_time != null){
      const ck = String(c.default_checkin_time).trim();
      if(!/^([01]\d|2[0-3]):[0-5]\d$/.test(ck)){ this.toast('默认签到时间格式应为 HH:MM','err'); return; }
      body.default_checkin_time = ck;
    }
    if(!this.isCorsEnvPinned){
      const origins = String(c.cors_origins == null ? '' : c.cors_origins).trim();
      if(c.cors_enabled && !origins){ this.toast('启用跨域时必须填写允许的来源','err'); return; }
      body.cors_enabled = !!c.cors_enabled;
      body.cors_origins = origins;
    }
    if(!this.isConfigEnvPinned('reasoning_guard_enabled')){
      body.reasoning_guard_enabled = !!c.reasoning_guard_enabled;
    }
    if(!this.isConfigEnvPinned('reasoning_mismatch_mode')){
      const mode = c.reasoning_mismatch_mode || 'snap_up';
      if(!['strict','snap_up','snap_down'].includes(mode)){ this.toast('思考等级模式无效','err'); return; }
      body.reasoning_mismatch_mode = mode;
    }
    if(!this.isConfigEnvPinned('reasoning_none_fallback')){
      body.reasoning_none_fallback = !!c.reasoning_none_fallback;
    }
    if(!this.isConfigEnvPinned('credits_endpoint_enabled')){
      body.credits_endpoint_enabled = !!c.credits_endpoint_enabled;
    }

    this.busy(async()=>{
      const r = await this.api('/admin/api/config',{method:'PUT',body:JSON.stringify(body)});
      this.toast('配置已保存','ok');
      this.loadConfig();
      this.configHint = r.restart || '';
    })();
  },

  /* ── 修改管理密码 ── */
  async savePassword(){
    const f = this.pwForm;
    if(!f.current_password || !f.new_password){ this.toast('请填写完整','err'); return; }
    this.busy(async()=>{
      await this.api('/admin/api/password',{method:'POST',body:JSON.stringify({
        current_password:f.current_password, new_password:f.new_password
      })});
      this.toast('密码已修改','ok');
      this.pwForm = {current_password:'',new_password:''};
    })();
  },

  /* ── 进场 ── */
  load(){ this.loadConfig(); this.configHint = ''; },
});
