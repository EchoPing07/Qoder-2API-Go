/* ═══ Qoder 2API Go v2 管理后台前端：共享层 ═══
 * 由 shell.html 以 <script defer> 引入；页面专属动作见 assets/pages/<key>.js（PAGE 注册）。
 * 当前页 key 由服务端写入 <body data-page="…">，见 internal/web/web.go。
 * 状态字段集中在共享层（同名成员不得在页面层重名覆盖）。
 */

/* ═══ Lucide 图标（inline SVG path） ═══ */
const ICONS = {
  dashboard:'<rect width="7" height="9" x="3" y="3" rx="1"/><rect width="7" height="5" x="14" y="3" rx="1"/><rect width="7" height="9" x="14" y="12" rx="1"/><rect width="7" height="5" x="3" y="16" rx="1"/>',
  keys:'<circle cx="7.5" cy="15.5" r="5.5"/><path d="m21 2-9.6 9.6"/><path d="m15.5 7.5 3 3L22 7l-3-3"/>',
  token:'<path d="M2.586 17.414A2 2 0 0 0 2 18.828V21a1 1 0 0 0 1 1h3a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h1a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h.172a2 2 0 0 0 1.414-.586l.814-.814a6.5 6.5 0 1 0-4-4z"/><circle cx="16.5" cy="7.5" r=".5" fill="currentColor"/>',
  box:'<path d="M21 8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16Z"/><path d="m3.3 7 8.7 5 8.7-5"/><path d="M12 22V12"/>',
  settings:'<path d="M12.22 2h-.44a2 2 0 0 0-2 2v.18a2 2 0 0 1-1 1.73l-.43.25a2 2 0 0 1-2 0l-.15-.08a2 2 0 0 0-2.73.73l-.22.38a2 2 0 0 0 .73 2.73l.15.1a2 2 0 0 1 1 1.72v.51a2 2 0 0 1-1 1.74l-.15.09a2 2 0 0 0-.73 2.73l.22.38a2 2 0 0 0 2.73.73l.15-.08a2 2 0 0 1 2 0l.43.25a2 2 0 0 1 1 1.73V20a2 2 0 0 0 2 2h.44a2 2 0 0 0 2-2v-.18a2 2 0 0 1 1-1.73l.43-.25a2 2 0 0 1 2 0l.15.08a2 2 0 0 0 2.73-.73l.22-.39a2 2 0 0 0-.73-2.73l-.15-.08a2 2 0 0 1-1-1.74v-.5a2 2 0 0 1 1-1.74l.15-.09a2 2 0 0 0 .73-2.73l-.22-.38a2 2 0 0 0-2.73-.73l-.15.08a2 2 0 0 1-2 0l-.43-.25a2 2 0 0 1-1-1.73V4a2 2 0 0 0-2-2z"/><circle cx="12" cy="12" r="3"/>',
  refresh:'<path d="M3 12a9 9 0 0 1 9-9 9.75 9.75 0 0 1 6.74 2.74L21 8"/><path d="M21 3v5h-5"/><path d="M21 12a9 9 0 0 1-9 9 9.75 9.75 0 0 1-6.74-2.74L3 16"/><path d="M8 16H3v5"/>',
  copy:'<rect width="14" height="14" x="8" y="8" rx="2" ry="2"/><path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"/>',
  external:'<path d="M15 3h6v6"/><path d="M10 14 21 3"/><path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/>',
  plus:'<path d="M5 12h14"/><path d="M12 5v14"/>',
  logout:'<path d="M9 21H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h4"/><polyline points="16 17 21 12 16 7"/><line x1="21" x2="9" y1="12" y2="12"/>',
  sun:'<circle cx="12" cy="12" r="4"/><path d="M12 2v2"/><path d="M12 20v2"/><path d="m4.93 4.93 1.41 1.41"/><path d="m17.66 17.66 1.41 1.41"/><path d="M2 12h2"/><path d="M20 12h2"/><path d="m6.34 17.66-1.41 1.41"/><path d="m19.07 4.93-1.41 1.41"/>',
  moon:'<path d="M12 3a6 6 0 0 0 9 9 9 9 0 1 1-9-9Z"/>',
  monitor:'<rect width="20" height="14" x="2" y="3" rx="2"/><line x1="8" x2="16" y1="21" y2="21"/><line x1="12" x2="12" y1="17" y2="21"/>',
  menu:'<rect width="18" height="18" x="3" y="3" rx="2"/><path d="M9 3v18"/>',
  check:'<path d="M20 6 9 17l-5-5"/>',
  alert:'<path d="m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3"/><path d="M12 9v4"/><path d="M12 17h.01"/>',
  info:'<circle cx="12" cy="12" r="10"/><path d="M12 16v-4"/><path d="M12 8h.01"/>',
  activity:'<path d="M22 12h-2.48a2 2 0 0 0-1.93 1.46l-2.35 8.36a.25.25 0 0 1-.48 0L9.24 2.18a.25.25 0 0 0-.48 0l-2.35 8.36A2 2 0 0 1 4.49 12H2"/>',
  type:'<polyline points="4 7 4 4 20 4 20 7"/><line x1="9" x2="15" y1="20" y2="20"/><line x1="12" x2="12" y1="4" y2="20"/>',
  dollar:'<circle cx="12" cy="12" r="10"/><path d="M16 8h-6a2 2 0 1 0 0 4h4a2 2 0 1 1 0 4H8"/><path d="M12 6v2m0 8v2"/>',
  download:'<path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" x2="12" y1="15" y2="3"/>',
  upload:'<path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="17 8 12 3 7 8"/><line x1="12" x2="12" y1="3" y2="15"/>',
  logs:'<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/><path d="M16 13H8"/><path d="M16 17H8"/><path d="M10 9H8"/>',
  chevronL:'<path d="m15 18-6-6 6-6"/>',
  chevronR:'<path d="m9 18 6-6-6-6"/>',
  arrowR:'<path d="M5 12h14"/><path d="m12 5 7 7-7 7"/>',
  shield:'<path d="M20 13c0 5-3.5 7.5-7.66 8.95a1 1 0 0 1-.67-.01C7.5 20.5 4 18 4 13V6a1 1 0 0 1 1-1c2 0 4.5-1.2 6.24-2.72a1 1 0 0 1 1.52 0C14.51 3.81 17 5 19 5a1 1 0 0 1 1 1z"/><path d="m9 12 2 2 4-4"/>',
  close:'<path d="M18 6 6 18"/><path d="m6 6 12 12"/>'
};

/* ═══ 页面 key 推导：'/admin' | '/admin/models' | '/admin/stats' | '/admin/token' ═══ */
function pageKey(p){
  let s = String(p||'').replace(/^\/+|\/+$/g, '');
  if(s === '' || s === 'admin' || s === 'admin/stats' || s === 'admin/home') return 'home';
  if(s === 'admin/token') return 'accounts';
  if(s.startsWith('admin/')) s = s.slice('admin/'.length);
  return s;
}

/* ═══ 页面层注册表：各页脚本调用 PAGE(id, def) 注册自己的成员 ═══ */
const PAGES = {};
function PAGE(id, def){ PAGES[id] = def; }

/* ═══ 版本号解析与比较（SemVer，允许 v 前缀）═══
 * 非 SemVer 形状（dev、分支名等本地/CI 构建）返回 null，调用方据此跳过更新检查。
 */
function parseVer(v){
  const m = /^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$/.exec(String(v||'').trim());
  return m ? { n:[+m[1], +m[2], +m[3]], pre:m[4]||'' } : null;
}
/* a > b 返回 1，a < b 返回 -1，相等返回 0。预发布版低于同号正式版，预发布标识按 SemVer 规则逐段比较。 */
function cmpVer(a, b){
  for(let i=0; i<3; i++) if(a.n[i] !== b.n[i]) return a.n[i] > b.n[i] ? 1 : -1;
  if(a.pre === b.pre) return 0;
  if(!a.pre) return 1;
  if(!b.pre) return -1;
  const pa = a.pre.split('.'), pb = b.pre.split('.');
  for(let i=0; i<Math.max(pa.length, pb.length); i++){
    if(pa[i] === undefined) return -1;
    if(pb[i] === undefined) return 1;
    const na = /^\d+$/.test(pa[i]), nb = /^\d+$/.test(pb[i]);
    if(na && nb){ if(+pa[i] !== +pb[i]) return +pa[i] > +pb[i] ? 1 : -1; }
    else if(na !== nb) return na ? -1 : 1;
    else if(pa[i] !== pb[i]) return pa[i] > pb[i] ? 1 : -1;
  }
  return 0;
}

/* ═══ 共享层：状态 / 主题 / 图标 / 请求工具 / 登录 ═══ */
function appShell(){
  return {
    /* ── 状态 ── */
    ready:false, loggedIn:false, loading:false, password:'',
    mobileNav:false, toasts:[], _toastSeq:0,
    theme: localStorage.getItem('qoder2api:theme') || 'system',

    /* 主页统计状态 */
    stats:{}, statsAccounts:[], statsAccountId:'all',
    statsRange: (()=>{ const v = localStorage.getItem('qoder2api:statsRange'); return ['all','24h','7d','30d','90d'].includes(v) ? v : 'all'; })(),
    statsLoading:false, _statsSeq:0, _chartGeom:null,

    /* 模型目录状态（主页快捷卡片 + 模型页共用） */
    catalog:{
      regions:{
        cn:{region:'cn', has_accounts:false, count:0, fetched_at:'', last_attempt_at:'', last_error:'', inflight:false, models:[]},
        global:{region:'global', has_accounts:false, count:0, fetched_at:'', last_attempt_at:'', last_error:'', inflight:false, models:[]}
      },
      loading:false,
      refreshing:false
    },
    modelRegionFilter:'all',
    modelKeyword:'',

    /* 账号与号池状态 */
    accounts:[], pool:null, poolLoaded:false,
    accountModal:false, accountForm:{pat:'',note:'',region:'cn'},
    noteModal:false, noteForm:{id:'',note:''},
    probingId:'', probingAll:false, checkingInId:'', defaultCheckinTime:'10:15',
    poolSettings:{
      pool_strategy:'reset_first',
      pool_session_ttl_minutes:180,
      pool_max_retry:2,
      pool_cool_max_minutes:360,
      probe_interval_minutes:60
    },
    poolEnvManaged:{},

    /* 密钥状态 */
    keys:[], keyForm:{key:'',note:''}, keyModal:false,
    keyNoteModal:false, keyNoteForm:{id:'',note:''},

    /* 日志状态 */
    logs:[], logTotal:0, logPage:1, logPageSize:20,
    logFilter:{model:'',region:'',account_id:'',key_id:'',status:''}, _logT:0,

    /* 设置状态 */
    config:{
      host:'0.0.0.0', port:10081,
      chat_timeout_seconds:120, idle_timeout_seconds:300, max_concurrency:1,
      cors_enabled:false, cors_origins:'',
      log_retention_days:90, log_max_entries:2000,
      default_checkin_time:'10:15',
      reasoning_guard_enabled:true, reasoning_mismatch_mode:'snap_up', reasoning_none_fallback:true,
      credits_endpoint_enabled:true,
      env_managed:{}
    },
    pwForm:{current_password:'',new_password:''}, configHint:'',

    confirmBox:{open:false,title:'',message:'',detail:'',okText:'确定',danger:true,onOk:null},
    logDetail:{open:false,entry:null,list:[],idx:-1,pretty:true},
    update:{latest:'', url:''},   // 仓库有更新版本时非空（见 checkUpdate），驱动侧栏「有更新」标签

    /* ── 主题 ── */
    get themeLabel(){ return this.theme==='light'?'浅色':this.theme==='dark'?'深色':'系统'; },
    applyTheme(){
      const dark = this.theme==='dark' || (this.theme==='system' && matchMedia('(prefers-color-scheme: dark)').matches);
      document.documentElement.classList.toggle('dark', dark);
    },
    setTheme(t){
      if(!['light','dark','system'].includes(t) || this.theme===t) return;
      this.theme = t;
      localStorage.setItem('qoder2api:theme', this.theme);
      this.applyTheme();
    },
    cycleTheme(){
      this.setTheme(this.theme==='light'?'dark':this.theme==='dark'?'system':'light');
    },

    /* ── 图标 ── */
    ic(name){
      const p = ICONS[name];
      return p ? `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round">${p}</svg>` : '';
    },

    /* ── 初始化 ── */
    async init(){
      this.applyTheme();
      matchMedia('(prefers-color-scheme: dark)').addEventListener('change', ()=>{ if(this.theme==='system') this.applyTheme(); });
      let rto;
      window.addEventListener('resize', ()=>{ clearTimeout(rto); rto=setTimeout(()=>{ if(this.view==='home') this.renderHourly(); }, 200); });
      setInterval(()=>{
        if(!this.loggedIn || document.visibilityState!=='visible') return;
        if(this.view==='home'){ this.loadStats(); this.loadStatsAccounts(); }
        if(this.view==='accounts'){ this.loadAccounts(); }
      }, 15000);
      document.addEventListener('visibilitychange', ()=>{
        if(document.hidden || !this.loggedIn) return;
        if(this.view==='home'){ this.loadStats(); this.loadStatsAccounts(); }
        if(this.view==='accounts'){ this.loadAccounts(); }
      });
      try{
        const r = await this.api('/admin/api/auth/status');
        this.loggedIn = !!r.authenticated;
      }catch(e){ this.loggedIn = false; }
      this.ready = true;
      if(this.loggedIn) this.afterLogin();
    },

    /* ── 登录后进场 ── */
    afterLogin(){ this.enter(this.view); this.checkUpdate(); },

    /* ── 版本更新检查 ──
     * 由浏览器直接请求 GitHub Releases API（支持 CORS），不经服务端：服务端可能处于无公网的环境，
     * 而打开后台的人通常能访问 GitHub。结果在 localStorage 缓存 6 小时（失败也缓存，避免被限流后
     * 每次刷新都重试）。当前版本非 SemVer（dev 等）时不检查；任何异常均静默忽略。
     */
    async checkUpdate(){
      try{
        if(typeof document.querySelector !== 'function') return;
        const meta = n => { const el = document.querySelector('meta[name="'+n+'"]'); return el ? el.content : ''; };
        const cur = parseVer(meta('app-version'));
        const repo = meta('app-repo');
        if(!cur || !/^https:\/\/github\.com\/[\w.-]+\/[\w.-]+$/.test(repo)) return;
        const KEY = 'qoder2api:latestRelease', TTL = 6*3600*1000;
        let rel = null;
        try{ rel = JSON.parse(localStorage.getItem(KEY) || 'null'); }catch(e){}
        if(!rel || rel.repo !== repo || !(Date.now() - rel.at < TTL) || rel.at > Date.now()){
          rel = { repo, tag:'', url:'', at:Date.now() };
          const r = await fetch(repo.replace('https://github.com/', 'https://api.github.com/repos/') + '/releases/latest',
                                { headers:{ Accept:'application/vnd.github+json' }, credentials:'omit' });
          if(r.ok){
            const j = await r.json();
            rel.tag = String(j.tag_name || '');
            rel.url = String(j.html_url || '');
          }
          try{ localStorage.setItem(KEY, JSON.stringify(rel)); }catch(e){}
        }
        const latest = parseVer(rel.tag);
        if(latest && cmpVer(latest, cur) > 0){
          const url = rel.url.startsWith(repo + '/') ? rel.url : repo + '/releases/latest';
          this.update = { latest: rel.tag, url };
        }
      }catch(e){ /* 离线 / 被限流 / 响应异常：不提示 */ }
    },

    /* ═══ 软导航：切 view + 换 URL，不重载文档 ═══ */
    enter(k){
      const p = PAGES[k];
      if(!p) return;
      if(this.entered[k]){
        if(p.realtime && Date.now() - (this.entered[k] || 0) > 5000){
          this.entered[k] = Date.now();
          if(p.load) p.load.call(this);
        }
        return;
      }
      this.entered[k] = Date.now();
      if(p.load) p.load.call(this);
    },
    applyTitle(k){
      if(!this._titles || !Object.keys(this._titles).length){
        const m = Object.fromEntries([...document.querySelectorAll('.nav-link')]
          .map(a=>[pageKey(a.getAttribute('href')), a.textContent.trim()]));
        if(Object.keys(m).length) this._titles = m;
      }
      const title = this._titles && this._titles[k];
      if(!title) return;
      document.title = document.title.replace(/( · .*)?$/, ' · ' + title);
    },
    onPop(e){
      const k = (e.state && e.state.view) || pageKey(location.pathname);
      if(!PAGES[k] || k === this.view) return;
      this.mobileNav = false;
      this.logDetail.open = false;
      this.view = k;
      this.applyTitle(k);
      this.enter(k);
      const y = (e.state && e.state.scroll) || 0;
      this.$nextTick(()=>requestAnimationFrame(()=>window.scrollTo(0, y)));
    },
    navigate(k){
      if(!PAGES[k] || k === this.view) return;
      this.mobileNav = false;
      this.logDetail.open = false;
      history.replaceState(Object.assign({}, history.state, {scroll: window.scrollY}), '');
      this.view = k;
      history.pushState({view:k}, '', k === 'home' ? '/admin' : '/admin/' + k);
      this.applyTitle(k);
      window.scrollTo(0, 0);
      this.enter(k);
    },
    navClick(e){
      if(e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) return;
      const k = pageKey(e.currentTarget.getAttribute('href'));
      if(!PAGES[k]) return;
      e.preventDefault();
      this.navigate(k);
    },

    /* ── API / 基础工具 ── */
    async api(path, opts={}){
      opts.headers = Object.assign({'Content-Type':'application/json'}, opts.headers||{});
      const r = await fetch(path, opts);
      if(r.status===401 && path!=='/admin/api/login'){ this.loggedIn=false; this.resetSession(); throw new Error('登录已过期'); }
      const data = await r.json().catch(()=>({}));
      if(!r.ok) throw new Error(data.error||('HTTP '+r.status));
      return data;
    },
    resetSession(){ this.entered = {}; this.logDetail.open = false; },
    toast(msg, type=''){
      const id = ++this._toastSeq;
      this.toasts.push({id,msg,type});
      setTimeout(()=>{ this.toasts = this.toasts.filter(t=>t.id!==id); }, 3400);
    },
    busy(fn){
      return async (...a)=>{ this.loading=true; try{ return await fn(...a); }
        catch(e){ this.toast(e.message,'err'); }
        finally{ this.loading=false; } };
    },
    askConfirm(title, message, fn, opts){
      const o = opts || {};
      this.confirmBox = {
        open:true, title, message,
        detail:o.detail||'', okText:o.okText||'确定', danger:o.danger!==false,
        onOk:()=>{ this.confirmBox.open=false; fn(); },
      };
    },
    /* ── 日志详情弹窗（主页「近期错误」与日志页共用） ── */
    logOneLine(s){
      return String(s == null ? '' : s).replace(/\s+/g, ' ').trim();
    },
    logIsError(l){
      return !!(l && ((l.status_code || 0) >= 400 || l.error_msg));
    },
    logDurationText(ms){
      if(ms == null || ms <= 0) return '—';
      if(ms >= 1000) return (ms / 1000).toFixed(2) + ' s';
      return ms + ' ms';
    },
    parseLogErrorJSON(msg){
      const s = String(msg == null ? '' : msg).trim();
      if(!s) return null;
      if(s[0]==='{' || s[0]==='['){
        try{
          const parsed = JSON.parse(s);
          if(parsed && typeof parsed === 'object') return JSON.stringify(parsed, null, 2);
        }catch(e){}
      }
      for(const ch of ['{','[']){
        const idx = s.indexOf(ch);
        if(idx > 0){
          try{
            const parsed = JSON.parse(s.slice(idx));
            if(parsed && typeof parsed === 'object'){
              return s.slice(0, idx).trimEnd() + '\n' + JSON.stringify(parsed, null, 2);
            }
          }catch(e){}
        }
      }
      return null;
    },
    get logErrorHasJSON(){
      return !!(this.logDetail.entry && this.parseLogErrorJSON(this.logDetail.entry.error_msg));
    },
    get logErrorDisplay(){
      const msg = (this.logDetail.entry && this.logDetail.entry.error_msg) || '';
      if(!msg) return '';
      if(this.logDetail.pretty){
        const formatted = this.parseLogErrorJSON(msg);
        if(formatted) return formatted;
      }
      return msg;
    },
    openLogDetail(entry, list, idx){
      if(!entry) return;
      const arr = Array.isArray(list) && list.length ? list : [entry];
      let i = typeof idx === 'number' && idx >= 0 && idx < arr.length ? idx : arr.indexOf(entry);
      if(i < 0) i = 0;
      this.logDetail = {open:true, entry:arr[i]||entry, list:arr, idx:i, pretty:true};
    },
    stepLogDetail(delta){
      const d = this.logDetail;
      if(!d.open || !Array.isArray(d.list) || d.list.length <= 1) return;
      const next = d.idx + delta;
      if(next < 0 || next >= d.list.length) return;
      d.idx = next;
      d.entry = d.list[next];
    },
    closeLogDetail(){
      this.logDetail.open = false;
    },
    copyLogJSON(){
      if(!this.logDetail.entry) return;
      this.copy(JSON.stringify(this.logDetail.entry, null, 2));
    },
    copy(text, msg){
      const okMsg = msg || '已复制到剪贴板';
      if(navigator.clipboard && navigator.clipboard.writeText){
        navigator.clipboard.writeText(text)
          .then(()=>this.toast(okMsg,'ok'))
          .catch(()=>this.fallbackCopy(text, okMsg));
        return;
      }
      this.fallbackCopy(text, okMsg);
    },
    fallbackCopy(text, okMsg){
      try{
        const ta = document.createElement('textarea');
        ta.value = text;
        ta.setAttribute('readonly', '');
        ta.style.position = 'fixed';
        ta.style.opacity = '0';
        document.body.appendChild(ta);
        ta.select();
        const ok = document.execCommand && document.execCommand('copy');
        document.body.removeChild(ta);
        if(ok){ this.toast(okMsg,'ok'); return; }
      }catch(e){}
      this.toast('当前环境不支持剪贴板复制','err');
    },
    fmt(n){ return (n||0).toLocaleString(); },
    compact(n){
      n = n||0;
      if(n>=1e9) return (n/1e9).toFixed(1).replace(/\.0$/,'')+'B';
      if(n>=1e6) return (n/1e6).toFixed(1).replace(/\.0$/,'')+'M';
      if(n>=1e3) return (n/1e3).toFixed(1).replace(/\.0$/,'')+'K';
      return String(n);
    },
    fmtCredits(v){
      const n = Number(v || 0);
      if(n === 0) return '0';
      if(n >= 1000) return n.toLocaleString('zh-CN', {maximumFractionDigits: 2});
      return n.toPrecision(6).replace(/\.?0+$/, '');
    },
    ts(unix, withSec){
      if(!unix) return '—';
      let d;
      if(typeof unix === 'number'){
        if(unix <= 0) return '—';
        d = new Date(unix > 1e12 ? unix : unix * 1000);
      }else{
        d = new Date(unix);
      }
      if(isNaN(d.getTime()) || d.getUTCFullYear() < 1971) return '—';
      const p = n=>String(n).padStart(2,'0');
      let s = d.getFullYear()+'-'+p(d.getMonth()+1)+'-'+p(d.getDate())+' '+p(d.getHours())+':'+p(d.getMinutes());
      if(withSec) s += ':'+p(d.getSeconds());
      return s;
    },
    dateStr(unix){
      if(!unix) return '—';
      const d = new Date(unix > 1e12 ? unix : unix * 1000);
      if(isNaN(d.getTime()) || d.getUTCFullYear() < 1971) return '—';
      return d.toLocaleDateString('zh-CN');
    },
    pctStr(rate){
      if(rate === null || rate === undefined || isNaN(rate)) return '—';
      return (rate * 100).toFixed(1) + '%';
    },
    regionBadge(r){
      return r === 'global' ? 'GL' : 'CN';
    },
    regionText(r){
      return r === 'global' ? '国际' : '国区';
    },

    /* ── 共享模型目录加载（主页快捷卡片与模型页共用） ── */
    applyCatalogPayload(payload){
      const regs = (payload && payload.regions) ? payload.regions : {};
      const normRegion = (key) => {
        const src = regs[key] || {};
        return {
          region: key,
          has_accounts: !!src.has_accounts,
          count: Number(src.count || (Array.isArray(src.models) ? src.models.length : 0)),
          fetched_at: src.fetched_at || '',
          last_attempt_at: src.last_attempt_at || '',
          last_error: src.last_error || '',
          inflight: !!src.inflight,
          models: Array.isArray(src.models) ? src.models : []
        };
      };
      this.catalog.regions = {
        cn: normRegion('cn'),
        global: normRegion('global')
      };
    },
    canonicalModelID(m){
      const raw = String((m && (m.id || m.display_name)) || '').trim().toLowerCase();
      if(!raw) return '';
      if(m && m.region === 'global' && !raw.startsWith('gl/')) return 'gl/' + raw;
      return raw;
    },
    modelPriceText(m, full){
      if(!m) return '—';
      if(m.is_free || (m.has_price && Number(m.price_factor) === 0)){
        return full ? '限免 (0x)' : '限免';
      }
      if(m.has_price){
        const n = Number(m.price_factor || 0);
        const s = Number(n.toFixed(4)).toString();
        return s + 'x';
      }
      return '—';
    },
    async loadModels(){
      this.catalog.loading = true;
      try{
        const r = await this.api('/admin/api/models');
        this.applyCatalogPayload(r);
      }catch(e){ this.toast(e.message,'err'); }
      finally{ this.catalog.loading = false; }
    },
    async refreshModels(){
      this.catalog.refreshing = true;
      try{
        const r = await this.api('/admin/api/models/refresh',{method:'POST'});
        this.applyCatalogPayload(r);
        const total = this.catalog.regions.cn.models.length + this.catalog.regions.global.models.length;
        this.toast('模型目录已刷新（共 '+total+' 个模型）','ok');
      }catch(e){ this.toast(e.message,'err'); }
      finally{ this.catalog.refreshing = false; }
    },

    /* ── 登录 ── */
    async doLogin(){
      if(!this.password){ this.toast('请输入密码','err'); return; }
      this.loading = true;
      try{
        await this.api('/admin/api/login',{method:'POST',body:JSON.stringify({password:this.password})});
        this.loggedIn = true; this.password = '';
        this.toast('登录成功','ok');
        this.afterLogin();
      }catch(e){ this.toast(e.message,'err'); }
      this.loading = false;
    },
    async logout(){
      try{ await this.api('/admin/api/logout',{method:'POST'}); }catch(e){}
      this.loggedIn = false;
      this.resetSession();
      location.href = '/admin';
    },
  };
}

/* ═══ 总装：共享层 + 当前页层（同名成员以页面层为准） ═══ */
function app(){
  const key = pageKey(document.body.dataset.page);
  const page = PAGES[key];
  if(!page) console.warn("未注册的页面："+key);
  const inst = appShell();
  for(const id of Object.keys(PAGES)){
    for(const k of Object.keys(PAGES[id])){
      Object.defineProperty(inst, k, Object.getOwnPropertyDescriptor(PAGES[id], k));
    }
  }
  inst.view = key;
  inst.entered = {};
  return inst;
}
