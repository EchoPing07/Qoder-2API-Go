/* ═══ 页面层：主页（PAGE(key, def) 注册本页专属状态与动作） ═══ */
PAGE('home', {
  realtime: true,

  /* ── 时间范围 ── */
  get statsRanges(){
    return [
      {key:'all', label:'所有'},
      {key:'24h', label:'近24h'},
      {key:'7d',  label:'7天'},
      {key:'30d', label:'30天'},
      {key:'90d', label:'90天'},
    ];
  },
  get statsRangeLabel(){
    const m = {all:'所有时间', '24h':'近 24 小时', '7d':'近 7 天', '30d':'近 30 天', '90d':'近 90 天'};
    return m[this.statsRange] || '所有时间';
  },
  get reqMetricLabel(){
    return this.statsRange === 'all' ? '总请求' : '请求数';
  },
  get hourlyChartTitle(){
    const m = {all:'近 24 小时用量', '24h':'近 24 小时用量', '7d':'近 7 天用量', '30d':'近 30 天用量', '90d':'近 90 天用量'};
    return m[this.statsRange] || '近 24 小时用量';
  },
  setStatsRange(r){
    if(!['all','24h','7d','30d','90d'].includes(r) || r === this.statsRange) return;
    this.statsRange = r;
    localStorage.setItem('qoder2api:statsRange', r);
    this.loadStats();
  },

  /* ── 派生指标 ── */
  get totalTokens(){
    const s = this.stats||{};
    return (s.prompt_tokens||0) + (s.completion_tokens||0);
  },
  get avgOut(){
    const s = this.stats||{};
    return s.total_requests > 0 ? Math.round((s.completion_tokens||0)/s.total_requests) : 0;
  },
  get avgBucketReq(){
    const d = (this.stats||{}).hourly || [];
    if(!d.length) return 0;
    return Math.round(d.reduce((s,x)=>s+(x.total_requests||0),0)/d.length);
  },
  get reqDetail(){
    const scope = this.statsAccountLabel();
    const s = this.stats||{};
    if(this.statsRange === '24h') return scope + ' · 时均 ' + this.compact(this.avgBucketReq);
    if(this.statsRange !== 'all') return scope + ' · 日均 ' + this.compact(this.avgBucketReq);
    return scope + ' · 成功 ' + this.fmt(s.success_requests);
  },
  get tokDetail(){
    const s = this.stats||{};
    let text = '输入 ' + this.compact(s.prompt_tokens) + ' · 输出 ' + this.compact(s.completion_tokens);
    if((s.cached_tokens||0) > 0) text += ' · 缓存 ' + this.compact(s.cached_tokens);
    return text;
  },
  get tokTitle(){
    const s = this.stats||{};
    return '输入 ' + this.fmt(s.prompt_tokens) +
      ' · 输出 ' + this.fmt(s.completion_tokens) +
      ' · 缓存命中 ' + this.fmt(s.cached_tokens) +
      ' · 均输 ' + this.fmt(this.avgOut) + ' / 次';
  },
  get maxModelReq(){
    return (this.stats.by_model||[]).reduce((a,m)=>Math.max(a, m.total_requests||0), 1);
  },
  modelStatTitle(m){
    const name = String((m && m.model) || '未知').toLowerCase();
    const toks = ((m && m.prompt_tokens) || 0) + ((m && m.completion_tokens) || 0);
    let text = name + ' · 请求 ' + this.fmt(m.total_requests) +
      '（成功 ' + this.fmt(m.success_requests) + ' / 失败 ' + this.fmt(m.failed_requests) + '，成功率 ' + this.pctStr(m.success_rate) + '）' +
      ' · ' + this.fmt(toks) + ' tokens';
    if((m && m.credits) > 0){
      text += ' · 消耗 ' + this.fmtCredits(m.credits);
      if(m.billed_requests > 0) text += '（均 ' + this.fmtCredits(m.avg_credits) + '）';
    }
    return text + ' · 点击复制 ID';
  },
  get totalCredits(){
    return Number((this.stats||{}).credits || 0);
  },
  get cycleCredits(){
    return Number((this.stats||{}).cycle_credits || 0);
  },
  get billedCount(){
    return Number((this.stats||{}).billed_requests || 0);
  },
  get avgCredits(){
    const avg = Number((this.stats||{}).avg_credits || 0);
    return this.billedCount > 0 ? avg : 0;
  },
  get shownCredits(){
    return this.hasCycle ? this.cycleCredits : this.totalCredits;
  },
  get isAllAccounts(){
    return !this.statsAccountId || this.statsAccountId === 'all';
  },
  get hasCycle(){
    return !this.isAllAccounts && Number((this.stats||{}).next_reset_ms || 0) > 0;
  },
  get creditsDetail(){
    if(this.hasCycle) return '本周期 · 累计 ' + this.fmtCredits(this.totalCredits);
    if(this.billedCount === 0){
      return this.totalCredits > 0 ? '仅含本服务累计消耗' : '暂无计费请求';
    }
    return '计费请求 ' + this.fmt(this.billedCount) + ' 次 · 平均 ' + this.fmtCredits(this.avgCredits);
  },

  /* ── 额度池（单账号官方额度） ── */
  get quotaPoolsList(){
    if(this.isAllAccounts) return [];
    const acct = (this.stats||{}).account || {};
    const pools = [];
    if(Number(acct.user_total || 0) > 0){
      const total = Number(acct.user_total || 0);
      const remaining = Number(acct.user_remaining || 0);
      pools.push(this.decorateQuotaPool('套餐额度', total, remaining, true, false));
    }
    if(Number(acct.addon_total || 0) > 0){
      const total = Number(acct.addon_total || 0);
      const remaining = Number(acct.addon_remaining || 0);
      pools.push(this.decorateQuotaPool('加购额度', total, remaining, true, false));
    }
    if(Number(acct.org_cap || 0) > 0){
      const total = Number(acct.org_cap || 0);
      const remaining = Number(acct.org_remaining || 0);
      pools.push(this.decorateQuotaPool('组织资源包', total, remaining, Boolean(acct.org_available), true));
    }
    return pools;
  },
  decorateQuotaPool(name, total, remaining, available, checkAvailability){
    const used = Math.max(0, total - remaining);
    const ratio = total > 0 ? Math.min(Math.max(used / total, 0), 1) : 0;
    const statusText = available ? (remaining > 0 ? '可用' : '已用尽') : '不可用';
    const statusKind = available && remaining > 0 ? 'badge-ok' : (available ? 'badge-err' : 'badge-muted');
    return { name, used, total, remaining, ratio, available, checkAvailability, statusText, statusKind };
  },
  quotaBarClass(ratio){
    if(ratio >= 0.95) return 'err';
    if(ratio >= 0.8) return 'warn';
    return '';
  },
  get quotaSummary(){
    let totalRemaining = 0;
    this.quotaPoolsList.forEach(function(pool){
      if(pool.available) totalRemaining += pool.remaining;
    });
    const resetMs = Number((this.stats||{}).next_reset_ms || 0);
    return '合计剩余 ' + this.fmtCredits(totalRemaining) +
      (resetMs > 0 ? ' · ' + this.fmtMonthDay(resetMs) + ' 重置' : '');
  },
  get creditsHeadline(){
    const d = this.stats||{};
    const resetMs = this.hasCycle ? Number(d.next_reset_ms || 0) : 0;
    const pools = this.quotaPoolsList;
    if(this.isAllAccounts){
      return this.creditsDetail;
    }
    let text;
    if(pools.length > 0){
      const primary = pools[0];
      text = primary.name + ' 剩 ' + this.fmtCredits(primary.remaining) + ' / ' + this.fmtCredits(primary.total);
    }else if(resetMs > 0){
      text = '本周期 ' + this.fmtCredits(this.cycleCredits) + ' · 累计 ' + this.fmtCredits(this.totalCredits);
    }else{
      text = this.creditsDetail;
    }
    if(resetMs > 0){
      const left = Math.ceil((resetMs - Date.now()) / 86400000);
      text += ' · ' + this.fmtMonthDay(resetMs) + ' 重置';
      if(left > 0) text += '（剩 ' + left + ' 天）';
    }
    return text;
  },
  get creditsTitle(){
    const d = this.stats||{};
    const resetMs = this.hasCycle ? Number(d.next_reset_ms || 0) : 0;
    const self = this;
    const title = ['本服务累计实际消耗 ' + this.fmtCredits(this.totalCredits) +
      '（计费请求 ' + this.fmt(this.billedCount) + ' 次 · 平均 ' + this.fmtCredits(this.avgCredits) + ' / 次）'];
    if(this.isAllAccounts){
      title.push('当前为全部账号汇总；选择具体账号可查看该账号的官方额度池与订阅周期');
      return title.join('\n');
    }
    if(resetMs > 0){
      title.push('本服务本周期消耗 ' + this.fmtCredits(this.cycleCredits) +
        (this.cycleStartLabel ? '（周期自 ' + this.cycleStartLabel + '）' : ''));
    }
    const pools = this.quotaPoolsList;
    if(pools.length > 0){
      title.push('');
      title.push('官方账号级额度（含 IDE / CLI 等其它客户端）：');
      pools.forEach(function(pool){
        let line = pool.name + '：已用 ' + self.fmtCredits(pool.used) +
          ' / ' + self.fmtCredits(pool.total) +
          '，剩余 ' + self.fmtCredits(pool.remaining);
        if(pool.checkAvailability){
          line += pool.available ? '（可用）' : '（不可用）';
        }
        title.push(line);
      });
    }else if(resetMs > 0){
      title.push('官方额度暂不可用；上方数字仅统计本服务观察到的请求');
    }
    return title.join('\n');
  },
  get cycleStartLabel(){
    const ms = Number((this.stats||{}).cycle_start_ms || 0);
    return ms > 0 ? this.fmtMonthDay(ms) : '';
  },
  get accountExceeded(){
    if(this.isAllAccounts) return false;
    const acct = (this.stats||{}).account;
    return !!(acct && acct.is_exceeded);
  },

  /* ── 快捷模型列表卡片（按区分组） ── */
  get quickModelGroups(){
    const regs = (this.catalog && this.catalog.regions) || {};
    const cnModels = (regs.cn && Array.isArray(regs.cn.models)) ? regs.cn.models : [];
    const glModels = (regs.global && Array.isArray(regs.global.models)) ? regs.global.models : [];
    return [
      { key: 'cn', models: cnModels },
      { key: 'global', models: glModels },
    ];
  },
  get quickModelCount(){
    return this.quickModelGroups.reduce((n, g) => n + g.models.length, 0);
  },

  /* ── 统计数据加载 ── */
  async loadStatsAccounts(){
    try{
      const r = await this.api('/admin/api/accounts');
      this.statsAccounts = r.accounts||[];
      if(this.statsAccountId !== 'all' &&
         !this.statsAccounts.some(a=>a.id === this.statsAccountId)){
        this.statsAccountId = 'all';
        this.loadStats();
      }
    }catch(e){ this.toast(e.message,'err'); }
  },
  statsAccountLabel(){
    if(this.statsAccountId === 'all') return '全部账号';
    const acc = this.statsAccounts.find(a=>a.id===this.statsAccountId);
    return acc ? (acc.note || acc.pat_masked || '未命名账号') : '全部账号';
  },
  selectStatsAccount(id){
    this.statsAccountId = id || 'all';
    this.loadStats();
  },
  async loadStats(){
    const seq = ++this._statsSeq;
    const qs = new URLSearchParams();
    if(this.statsAccountId && this.statsAccountId !== 'all') qs.set('account_id', this.statsAccountId);
    if(this.statsRange && this.statsRange !== 'all') qs.set('range', this.statsRange);
    const q = qs.toString();
    this.statsLoading = true;
    try{
      const data = await this.api('/admin/api/stats' + (q ? '?' + q : ''));
      if(seq !== this._statsSeq) return;
      this.stats = data || {};
      this.$nextTick(()=>requestAnimationFrame(()=>this.renderHourly()));
    }catch(e){
      if(seq === this._statsSeq) this.toast(e.message,'err');
    }finally{
      if(seq === this._statsSeq) this.statsLoading = false;
    }
  },

  /* ── 图表：用量趋势（手写 SVG，双轴：柱=Tokens，线=请求·Catmull-Rom 平滑曲线） ── */
  renderHourly(){
    const el = document.getElementById('chartHourly');
    if(!el) return;
    const rows = (this.stats||{}).hourly || [];
    const hasAny = rows.some(h=>(h.total_requests||0) > 0 || (h.total_tokens||0) > 0);
    if(!rows.length || !hasAny){ el.innerHTML = '<div class="chart-empty">暂无数据</div>'; return; }
    const W = el.clientWidth || 600;
    if(W < 40) return;
    const H = 236, padT = 12, padB = 24;
    const maxB = rows.reduce((a,d)=>Math.max(a, d.total_tokens||0), 1);   // 柱：Tokens（左轴）
    const maxL = rows.reduce((a,d)=>Math.max(a, d.total_requests||0), 1); // 线：请求（右轴）
    const tickB = g => this.compact(Math.round(maxB*g/4));
    const tickL = g => this.compact(Math.round(maxL*g/4));
    const axisPad = (ticks, gap, min) => {
      const box = document.createElementNS('http://www.w3.org/2000/svg','svg');
      box.setAttribute('style','position:absolute;left:-9999px;top:0;width:10px;height:10px');
      const t = document.createElementNS('http://www.w3.org/2000/svg','text');
      t.setAttribute('class','axis-label');
      box.appendChild(t); el.appendChild(box);
      let ink = 0;
      ticks.forEach(v=>{ t.textContent = v; const bb = t.getBBox(); if(bb.width > ink) ink = bb.width; });
      el.removeChild(box);
      return Math.max(min, Math.ceil(ink) + gap);
    };
    const padL = axisPad([0,1,2,3,4].map(tickB), 14, 34);
    const padR = axisPad([0,1,2,3,4].map(tickL), 14, 44);
    const iw = W-padL-padR, ih = H-padT-padB;
    const step = iw/rows.length;
    const dense = rows.length > 31;
    const barW = Math.max(1.5, Math.min(16, step*(dense?0.62:0.48)));
    const cx = i => padL + step*i + step/2;
    const clampY = v => Math.max(padT+1, Math.min(padT+ih-1, v));
    const yB = v => padT + ih - v/maxB*ih;
    const yL = v => padT + ih - v/maxL*ih;
    const smoothPath = pts => {
      if(!pts.length) return '';
      if(pts.length===1) return `M${pts[0][0].toFixed(1)},${pts[0][1].toFixed(1)}`;
      let d = `M${pts[0][0].toFixed(1)},${pts[0][1].toFixed(1)}`;
      for(let i=0;i<pts.length-1;i++){
        const p0=pts[Math.max(0,i-1)], p1=pts[i], p2=pts[i+1], p3=pts[Math.min(pts.length-1,i+2)];
        d += `C${(p1[0]+(p2[0]-p0[0])/6).toFixed(1)},${clampY(p1[1]+(p2[1]-p0[1])/6).toFixed(1)}`
           + ` ${(p2[0]-(p3[0]-p1[0])/6).toFixed(1)},${clampY(p2[1]-(p3[1]-p1[1])/6).toFixed(1)}`
           + ` ${p2[0].toFixed(1)},${p2[1].toFixed(1)}`;
      }
      return d;
    };
    let s = '';
    for(let g=0; g<=4; g++){
      const gy = padT + ih - ih*g/4;
      s += `<line class="grid-line" x1="${padL}" x2="${W-padR}" y1="${gy.toFixed(1)}" y2="${gy.toFixed(1)}"/>`;
      s += `<text class="axis-label" text-anchor="end" x="${padL-7}" y="${(gy+3.5).toFixed(1)}">${tickB(g)}</text>`;
      s += `<text class="axis-label" x="${W-padR+7}" y="${(gy+3.5).toFixed(1)}">${tickL(g)}</text>`;
    }
    rows.forEach((d,i)=>{
      const y = yB(d.total_tokens||0);
      s += `<rect class="bar-c" data-i="${i}" x="${(cx(i)-barW/2).toFixed(1)}" y="${y.toFixed(1)}" width="${barW.toFixed(1)}" height="${Math.max(0,padT+ih-y).toFixed(1)}" rx="${Math.min(3,barW/2).toFixed(1)}"/>`;
    });
    const linePts = rows.map((d,i)=>[cx(i), clampY(yL(d.total_requests||0))]);
    s += `<path class="tok-line" d="${smoothPath(linePts)}"/>`;
    if(!dense){
      const dotR = rows.length > 16 ? '2.1' : '2.6';
      linePts.forEach(p=>{ s += `<circle class="tok-dot" cx="${p[0].toFixed(1)}" cy="${p[1].toFixed(1)}" r="${dotR}"/>`; });
    }else{
      s += `<circle class="tok-dot tok-dot-hl" cx="0" cy="0" r="3" opacity="0" pointer-events="none"/>`;
    }
    const k = Math.max(1, Math.ceil(rows.length/7));
    const minGap = Math.ceil(k*0.5);
    rows.forEach((d,i)=>{
      const isLast = i === rows.length-1;
      if(k===1 || isLast || (i%k===0 && (rows.length-1-i)>=minGap)){
        s += `<text class="axis-label" text-anchor="middle" x="${cx(i).toFixed(1)}" y="${H-6}">${d.label||''}</text>`;
      }
    });
    rows.forEach((d,i)=>{
      s += `<rect class="hz" data-i="${i}" x="${(padL+step*i).toFixed(1)}" y="${padT}" width="${step.toFixed(1)}" height="${ih.toFixed(1)}" fill="transparent"/>`;
    });
    s += `<g class="tip" opacity="0" pointer-events="none"><rect class="tip-bg" rx="7" width="130" height="70"/><text class="tip-t" x="10" y="16"></text><text class="tip-l" x="10" y="30"></text><text class="tip-l" x="10" y="43"></text><text class="tip-l" x="10" y="56"></text></g>`;
    el.innerHTML = `<svg width="${W}" height="${H}" viewBox="0 0 ${W} ${H}">${s}</svg>`;
    this._chartGeom = {padL, step, W};
    const svg = el.querySelector('svg');
    const tip = svg.querySelector('.tip');
    const bg = tip.querySelector('.tip-bg');
    const hlDot = svg.querySelector('.tok-dot-hl');
    const [tt, l1, l2, l3] = tip.querySelectorAll('text');
    svg.querySelectorAll('.hz').forEach(hz=>{
      hz.addEventListener('mouseenter', ()=>{
        const i = +hz.dataset.i, d = rows[i];
        const title = (d.hour||'').includes('T') ? (d.hour.replace('T', ' ') + ':00') : (d.hour || d.label || '');
        const failSuffix = (d.failed_requests||0) > 0 ? ('（失败 ' + this.fmt(d.failed_requests) + '）') : '';
        tt.textContent = title;
        l1.textContent = `请求数 ${this.fmt(d.total_requests||0)}${failSuffix}`;
        l2.textContent = `Tokens 用量 ${this.fmt(d.total_tokens||0)}`;
        l3.textContent = `Credits 消耗 ${this.fmtCredits(d.credits||0)}`;
        const w = Math.max(...[tt,l1,l2,l3].map(t=>t.getComputedTextLength())) + 20;
        bg.setAttribute('width', w.toFixed(0));
        const g = this._chartGeom;
        let tx = g.padL + g.step*i + g.step + 8;
        if(tx + w > g.W - 2) tx = Math.max(2, g.padL + g.step*i - w - 8);
        tip.setAttribute('transform', `translate(${tx.toFixed(1)},${padT+2})`);
        tip.setAttribute('opacity','1');
        const bar = svg.querySelector(`.bar-c[data-i="${i}"]`);
        if(bar) bar.classList.add('hl');
        if(hlDot && linePts[i]){
          hlDot.setAttribute('cx', linePts[i][0].toFixed(1));
          hlDot.setAttribute('cy', linePts[i][1].toFixed(1));
          hlDot.setAttribute('opacity','1');
        }
      });
      hz.addEventListener('mouseleave', ()=>{
        tip.setAttribute('opacity','0');
        svg.querySelectorAll('.bar-c.hl').forEach(b=>b.classList.remove('hl'));
        if(hlDot) hlDot.setAttribute('opacity','0');
      });
    });
  },
  rateClass(rate){
    if(rate < 0.5) return 'err';
    if(rate < 0.9) return 'warn';
    return '';
  },
  fmtMonthDay(ms){
    const t = new Date(ms);
    const m = t.getMonth() + 1;
    const day = t.getDate();
    return (m < 10 ? '0' + m : m) + '-' + (day < 10 ? '0' + day : day);
  },

  /* ── 进场 ── */
  load(){ this.loadStatsAccounts(); this.loadStats(); this.loadModels(); },
});
