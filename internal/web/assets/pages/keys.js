/* ═══ 页面层：密钥（PAGE(key, def) 注册本页专属状态与动作） ═══ */
PAGE('keys', {
  realtime: true,

  /* ── 调用卡片 ── */
  get callBase(){ return location.origin + '/v1'; },
  get callChat(){ return this.callBase + '/chat/completions'; },
  get callModels(){ return this.callBase + '/models'; },
  get callCredits(){ return this.callBase + '/credits'; },
  get callCurl(){
    return `curl ${this.callChat} \\
  -H "Authorization: Bearer sk-xxxxxxxxxxxxxxxx" \\
  -H "Content-Type: application/json" \\
  -d '{"model":"qwen4-max","messages":[{"role":"user","content":"你好"}],"stream":true}'`;
  },

  /* ── Keys ── */
  async loadKeys(){
    try{ const r = await this.api('/admin/api/keys'); this.keys = r.keys||[]; }
    catch(e){ this.toast(e.message,'err'); }
  },
  async createKey(){
    this.busy(async()=>{
      const f = this.keyForm;
      await this.api('/admin/api/keys',{method:'POST',body:JSON.stringify({
        key:(f.key||'').trim(), note:(f.note||'').trim()
      })});
      this.toast('密钥已创建','ok');
      this.keyModal = false;
      this.keyForm = {key:'',note:''};
      this.loadKeys();
    })();
  },
  editKeyNote(k){
    this.keyNoteForm = {id:k.id, note:k.note||''};
    this.keyNoteModal = true;
  },
  async saveKeyNote(){
    this.busy(async()=>{
      await this.api('/admin/api/keys/note',{method:'POST',body:JSON.stringify({
        id:this.keyNoteForm.id, note:(this.keyNoteForm.note||'').trim()
      })});
      this.toast('备注已更新','ok');
      this.keyNoteModal = false;
      this.loadKeys();
    })();
  },
  deleteKey(k){
    this.askConfirm('删除密钥','确定删除此密钥？此操作不可撤销。', ()=>{
      this.busy(async()=>{
        await this.api('/admin/api/keys?id='+encodeURIComponent(k.id),{method:'DELETE'});
        this.toast('密钥已删除','ok');
        this.loadKeys();
      })();
    });
  },

  /* ── 进场 ── */
  load(){ this.loadKeys(); },
});
