const { createApp } = Vue;
createApp({
  data() {
    return {
      isLoggedIn: false, loginForm: { user: '', pass: '' }, loginError: '',
      showSidebar: false,
      clientInfo: null,
      currentPage: 'dashboard', pages: [
        {id:'dashboard', name:'系统概览', icon:'layout-dashboard'},
        {id:'servers', name:'上游节点', icon:'server'},
        {id:'ua', name:'UA 管理', icon:'smartphone'},
        {id:'sessions', name:'在线播放', icon:'play-circle'},
        {id:'history', name:'观影统计', icon:'bar-chart-2'},
        {id:'users', name:'用户管理', icon:'users'},
        {id:'proxies', name:'网络代理', icon:'shield'},
        {id:'settings', name:'全局设置', icon:'settings'},
        {id:'logs', name:'运行日志', icon:'terminal'}
      ],
      stats: { upstreamCount: 0, upstreamOnline: 0, idMappings: { mappingCount: 0, persistent: true }, upstream: [] },
      upstreamList: [], proxyList: [],
      uaRecent: [], uaResident: [],
      showUAResidentModal: false, uaResidentForm: { id: null, recentId: '', name: '', userAgent: '', client: '', clientVersion: '', deviceName: '', deviceId: '', accept: '', acceptLanguage: '' },
      showUAAssignModal: false, uaAssignTarget: null, uaAssignServerIds: [],
      activeSessions: [],
      historySummary: { totalPlays: 0, plays7d: 0, plays30d: 0, activeUsers7d: 0, activeServers7d: 0 },
      historyRecent: [], historyUsers: [], historyServers: [],
      historyFilterUser: '', historyFilterServer: '',
      settings: { serverName: '', playbackMode: 'proxy', adminUsername: '', adminPassword: '', currentPassword: '', timeouts: { api: 30000, global: 15000, login: 10000, healthCheck: 10000, healthInterval: 60000, searchGracePeriod: 3000, metadataGracePeriod: 3000, latestGracePeriod: 0 } },
      adminUsernameOriginal: '',   // 服务端当前的管理员用户名，用于判断这次保存是否真的改了用户名
      logs: [], isLoadingLogs: false, saveSuccess: false,
      logLevelFilter: 'ALL', logSearch: '',
      showModal: false, editIndex: null, serverForm: {},
      showProxyModal: false, proxyForm: { name: '', url: '' },
      proxyTestState: { loading: false, result: null },
      userList: [], showUserModal: false, editUserId: null, userForm: { username: '', password: '', enabled: true, allowedServers: [], maxConcurrent: 1 },
      userLibraryGroups: [], adminHomeOpen: false, adminLibraryGroups: [], libraryGroupsLoading: false,
      globalHidden: {}
    };
  },
  computed: { pageTitle() { return this.pages.find(p => p.id === this.currentPage)?.name || '管理面板'; },
    dashStats() { return [
      {label:'上游服务器', val:this.stats.upstreamCount, icon:'server', bg:'bg-blue-50 text-blue-600'},
      {label:'在线节点', val:this.stats.upstreamOnline, icon:'activity', bg:'bg-green-50 text-green-600'},
      {label:'ID 映射数', val:this.stats.idMappings.mappingCount, icon:'link', bg:'bg-purple-50 text-purple-600'},
      {label:'存储引擎', val:this.stats.idMappings.persistent?'SQLite':'Memory', icon:'database', bg:'bg-orange-50 text-orange-600'}
    ];},
    filteredLogs() {
      return this.logs.filter(l => {
        if (this.logLevelFilter !== 'ALL' && l.level.toUpperCase() !== this.logLevelFilter) return false;
        if (this.logSearch && !l.message.toLowerCase().includes(this.logSearch.toLowerCase())) return false;
        return true;
      });
    }
  },
  watch: {
    currentPage(v) {
      if(this._refreshTimer) clearTimeout(this._refreshTimer);
      if(this._sessionsPoller) clearInterval(this._sessionsPoller);
      this._refreshTimer = setTimeout(()=>{this.refresh(); this.$nextTick(() => lucide.createIcons());}, 50);
      if (v === 'sessions') {
        this._sessionsPoller = setInterval(() => {
          if (this.currentPage === 'sessions') this.refreshSessions();
        }, 4000);
      }
    }
  },
  mounted() { const t = localStorage.getItem('eio_token'); if(t) this.checkAuth(t); this.$nextTick(() => lucide.createIcons()); },
  methods: {
    navigateTo(id) { this.currentPage = id; this.showSidebar = false; },
    async api(path, opts = {}) {
      const t = localStorage.getItem('eio_token');
      const h = { 'Content-Type': 'application/json' };
      if(t) h['X-Emby-Token'] = t;
      const r = await fetch(path, { ...opts, headers: h });
      if(r.status === 401) { this.logout(); throw new Error('Unauthorized'); }
      if(r.status === 204 || r.headers.get('content-length') === '0') return { success: true };
      const data = await r.json();
      if(!r.ok) throw new Error(data.error || data.message || ('HTTP ' + r.status));
      return data;
    },
    async checkAuth() { try { const s = await this.api('/admin/api/status'); if(!s || s.error) { this.logout(); return; } this.isLoggedIn = true; this.refresh(); this.refreshClientInfo(); } catch(e) { this.logout(); } },
    async doLogin() { try {
      const r = await fetch('/Users/AuthenticateByName', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({Username:this.loginForm.user, Pw:this.loginForm.pass}) });
      if(!r.ok) throw new Error(); const data = await r.json();
      localStorage.setItem('eio_token', data.AccessToken);
      try { await this.api('/admin/api/status'); } catch(e) { localStorage.removeItem('eio_token'); this.loginError = '需要管理员权限'; return; }
      this.isLoggedIn = true; this.refresh(); this.refreshClientInfo();
    } catch(e) { this.loginError = '用户名或密码错误'; } },
    logout() { this.isLoggedIn = false; localStorage.removeItem('eio_token'); },
    async copyClientUA() {
      if (!this.clientInfo || !this.clientInfo.userAgent) return;
      try { await navigator.clipboard.writeText(this.clientInfo.userAgent); alert('UA 已复制到剪贴板'); } catch(e) {}
    },
    refresh() {
      if(this.currentPage === 'dashboard') this.refreshDashboard();
      if(this.currentPage === 'servers') this.refreshServers();
      if(this.currentPage === 'ua') this.refreshUA();
      if(this.currentPage === 'sessions') this.refreshSessions();
      if(this.currentPage === 'history') this.refreshHistory();
      if(this.currentPage === 'users') this.refreshUsers();
      if(this.currentPage === 'proxies') this.refreshProxies();
      if(this.currentPage === 'settings') this.refreshSettings();
      if(this.currentPage === 'logs') this.refreshLogs();
    },
    async refreshSessions() {
      try {
        this.activeSessions = await this.api('/admin/api/sessions');
      } catch(e) {
        this.activeSessions = [];
      }
      this.$nextTick(() => lucide.createIcons());
    },
    async refreshHistory() {
      try {
        const params = new URLSearchParams({ limit: '100' });
        if (this.historyFilterUser) params.set('userId', this.historyFilterUser);
        if (this.historyFilterServer) params.set('serverId', this.historyFilterServer);
        const res = await this.api('/admin/api/history?' + params.toString());
        this.historySummary = res.summary || { totalPlays: 0, plays7d: 0, plays30d: 0, activeUsers7d: 0, activeServers7d: 0 };
        this.historyRecent = res.recent || [];
        this.historyUsers = res.users || [];
        this.historyServers = res.servers || [];
      } catch(e) {
        this.historyRecent = [];
      }
      this.$nextTick(() => lucide.createIcons());
    },
    async clearHistory() {
      if (!confirm('确认清空全部观影历史记录？该操作不可撤销。')) return;
      try {
        await this.api('/admin/api/history', { method: 'DELETE' });
        await this.refreshHistory();
      } catch(e) {
        alert('清空失败：' + (e.message || '未知错误'));
      }
    },
    formatRelativeTime(ms) {
      if (!ms) return '—';
      const diff = Math.max(0, Date.now() - ms);
      const min = Math.floor(diff / 60000);
      if (min < 1) return '刚刚';
      if (min < 60) return `${min} 分钟前`;
      const hour = Math.floor(min / 60);
      if (hour < 24) return `${hour} 小时前`;
      const day = Math.floor(hour / 24);
      if (day < 30) return `${day} 天前`;
      return new Date(ms).toLocaleDateString();
    },
    formatIdleBadge(s) {
      if (!s || !s.lastPlayedAt) return '暂无播放';
      if (s.idleDays <= 0) return '今天活跃';
      return `${s.idleDays} 天未播`;
    },
    idleBadgeClass(s) {
      if (!s || !s.lastPlayedAt) return 'bg-slate-50 text-slate-500 border-slate-200';
      if (s.idleDays >= 14) return 'bg-amber-50 text-amber-700 border-amber-200';
      return 'bg-emerald-50 text-emerald-700 border-emerald-200';
    },
    historyProgressPct(h) {
      if (!h || !h.runtimeTicks || h.runtimeTicks <= 0) return 0;
      return Math.min(100, Math.round((h.positionTicks / h.runtimeTicks) * 100));
    },
    async kickSession(s) {
      const name = s.username || '该用户';
      const dev = s.deviceName || s.client || '该设备';
      if (!confirm(`确定要强制将 ${name}（${dev}）踢出下线吗？`)) return;
      try {
        await this.api('/admin/api/sessions/' + s.id, { method: 'DELETE' });
        await this.refreshSessions();
      } catch(e) {
        alert('踢出失败：' + (e.message || '未知错误'));
      }
    },
    formatTicks(ticks) {
      if (!ticks || ticks <= 0) return '00:00:00';
      const totalSec = Math.floor(ticks / 10000000);
      const h = Math.floor(totalSec / 3600);
      const m = Math.floor((totalSec % 3600) / 60);
      const s = totalSec % 60;
      const pad = n => String(n).padStart(2, '0');
      return h > 0 ? `${pad(h)}:${pad(m)}:${pad(s)}` : `${pad(m)}:${pad(s)}`;
    },
    async refreshDashboard() { try { this.stats = await this.api('/admin/api/status'); } catch(e) {} this.refreshClientInfo(); this.$nextTick(()=>lucide.createIcons()); },
    async refreshClientInfo() { try { this.clientInfo = await this.api('/admin/api/client-info'); } catch(e) {} this.$nextTick(()=>lucide.createIcons()); },
    async refreshServers() {
      try { this.upstreamList = await this.api('/admin/api/upstream'); } catch(e) { this.upstreamList = []; }
      try { await this.refreshProxies(); } catch(e) {}
      try { await this.refreshUA(); } catch(e) {}
      this.$nextTick(()=>lucide.createIcons());
    },
    async refreshUA() {
      try {
        const res = await this.api('/admin/api/ua');
        this.uaRecent = res.recent || [];
        this.uaResident = res.resident || [];
      } catch(e) {
        this.uaRecent = [];
        this.uaResident = [];
      }
      this.$nextTick(()=>lucide.createIcons());
    },
    formatLatency(ms) {
      if (ms === null || ms === undefined) return '—';
      return `${ms} ms`;
    },
    latencyClass(ms) {
      if (ms === null || ms === undefined) return 'text-slate-400';
      if (ms < 300) return 'text-emerald-600';
      if (ms <= 1000) return 'text-amber-600';
      return 'text-red-600';
    },
    formatConcurrency(s) {
      const active = (s && s.activeStreams) ? s.activeStreams : 0;
      const max = (s && s.maxConcurrent) ? s.maxConcurrent : 0;
      return max > 0 ? `${active} / ${max}` : `${active} / 不限`;
    },
    getResidentName(id) {
      const item = this.uaResident.find(x => x.id === id);
      return item ? item.name : (id || '未绑定');
    },
    async toggleAggregation(s) {
      const nextEnabled = !(s.aggregationEnabled !== false);
      try {
        await this.api('/admin/api/upstream/' + (s.id || s.index) + '/aggregation', {
          method: 'PATCH',
          body: JSON.stringify({ aggregationEnabled: nextEnabled })
        });
        s.aggregationEnabled = nextEnabled;
        s.aggregationDisabled = !nextEnabled;
        await this.refreshDashboard();
      } catch(e) {
        alert('切换节点状态失败：' + (e.message || '未知错误'));
      }
    },
    async saveRecentAsResident(r) {
      const defaultName = [r.client, r.deviceName].filter(Boolean).join(' - ') || '常驻身份';
      const name = prompt('请输入常驻身份名称：', defaultName);
      if (!name || !name.trim()) return;
      try {
        await this.api('/admin/api/ua/resident', { method: 'POST', body: JSON.stringify({ recentId: r.id, name: name.trim() }) });
        await this.refreshUA();
      } catch(e) { alert('保存失败：' + (e.message || '未知错误')); }
    },
    openNewResident() {
      this.uaResidentForm = { id: null, recentId: '', name: '', userAgent: '', client: '', clientVersion: '', deviceName: '', deviceId: '', accept: 'application/json', acceptLanguage: '' };
      this.showUAResidentModal = true;
      this.$nextTick(()=>lucide.createIcons());
    },
    openEditResident(p) {
      this.uaResidentForm = { id: p.id, recentId: '', name: p.name || '', userAgent: p.userAgent || '', client: p.client || '', clientVersion: p.clientVersion || '', deviceName: p.deviceName || '', deviceId: p.deviceId || '', accept: p.accept || '', acceptLanguage: p.acceptLanguage || '' };
      this.showUAResidentModal = true;
      this.$nextTick(()=>lucide.createIcons());
    },
    async replaceResidentWithRecent(p, recentId) {
      if (!confirm(`确定使用最新采集的客户端头替换「${p.name}」吗？绑定服务器将自动重连。`)) return;
      try {
        await this.api('/admin/api/ua/resident/' + p.id, { method: 'PATCH', body: JSON.stringify({ recentId }) });
        await this.refreshUA();
      } catch(e) { alert('替换失败：' + (e.message || '未知错误')); }
    },
    async saveResident() {
      const f = this.uaResidentForm;
      if (!f.name || !f.name.trim()) { alert('请填写身份名称'); return; }
      if (!f.userAgent || !f.userAgent.trim()) { alert('请填写 User-Agent'); return; }
      try {
        const body = { name: f.name.trim(), userAgent: f.userAgent.trim(), client: f.client, clientVersion: f.clientVersion, deviceName: f.deviceName, deviceId: f.deviceId, accept: f.accept, acceptLanguage: f.acceptLanguage };
        if (f.id) {
          await this.api('/admin/api/ua/resident/' + f.id, { method: 'PATCH', body: JSON.stringify(body) });
        } else {
          await this.api('/admin/api/ua/resident', { method: 'POST', body: JSON.stringify(body) });
        }
        this.showUAResidentModal = false;
        await this.refreshUA();
      } catch(e) { alert('保存失败：' + (e.message || '未知错误')); }
    },
    async deleteResident(p) {
      if (!confirm(`确定删除常驻身份「${p.name}」？`)) return;
      try {
        await this.api('/admin/api/ua/resident/' + p.id, { method: 'DELETE' });
        await this.refreshUA();
      } catch(e) { alert('删除失败：' + (e.message || '未知错误')); }
    },
    async openAssignResident(p) {
      if (!this.upstreamList || this.upstreamList.length === 0) {
        try { this.upstreamList = await this.api('/admin/api/upstream'); } catch(e) {}
      }
      this.uaAssignTarget = p;
      this.uaAssignServerIds = (p.bindings || []).map(b => b.id);
      this.showUAAssignModal = true;
      this.$nextTick(()=>lucide.createIcons());
    },
    async saveResidentAssignments() {
      if (!this.uaAssignTarget) return;
      try {
        await this.api('/admin/api/ua/resident/' + this.uaAssignTarget.id + '/assignments', {
          method: 'POST',
          body: JSON.stringify({ serverIds: this.uaAssignServerIds })
        });
        this.showUAAssignModal = false;
        await this.refreshUA();
        await this.refreshServers();
      } catch(e) { alert('分配失败：' + (e.message || '未知错误')); }
    },
    async refreshProxies() { try { this.proxyList = await this.api('/admin/api/proxies'); } catch(e) { this.proxyList = []; } this.$nextTick(()=>lucide.createIcons()); },
    async refreshSettings() { try { const s = await this.api('/admin/api/settings'); this.settings = { ...this.settings, ...s, adminPassword: '', currentPassword: '', timeouts: s.timeouts || this.settings.timeouts }; this.adminUsernameOriginal = s.adminUsername || ''; } catch(e) {} },
    async saveSettings() {
      const nextUsername = (this.settings.adminUsername || '').trim();
      const usernameChanged = !!nextUsername && nextUsername !== this.adminUsernameOriginal;
      const passwordChanged = !!this.settings.adminPassword;
      if ((usernameChanged || passwordChanged) && !this.settings.currentPassword) { alert('修改管理员用户名或密码时，必须输入当前密码'); return; }
      if (passwordChanged && (this.settings.adminPassword.length < 8 || this.settings.adminPassword.length > 128)) { alert('密码长度必须介于 8 和 128 之间'); return; }
      try {
        const res = await this.api('/admin/api/settings', { method:'PUT', body:JSON.stringify(this.settings) });
        this.saveSuccess = true;
        this.adminUsernameOriginal = this.settings.adminUsername || this.adminUsernameOriginal;
        this.settings.adminPassword = ''; this.settings.currentPassword = '';
        setTimeout(()=>this.saveSuccess=false,3000);
      } catch(e) { alert('保存失败：' + (e.message || '未知错误')); }
    },
    async refreshLogs() { this.isLoadingLogs = true; try { this.logs = await this.api('/admin/api/logs?limit=500'); this.$nextTick(() => { const b=this.$refs.logBox; if(b) b.scrollTop=b.scrollHeight; lucide.createIcons(); }); } catch(e) { this.logs = []; } finally { this.isLoadingLogs=false; } },
    async downloadLogs() {
      const t = localStorage.getItem('eio_token');
      const res = await fetch('/admin/api/logs/download', { headers: t ? { 'X-Emby-Token': t } : {} });
      if (!res.ok) { alert('下载失败'); return; }
      const blob = await res.blob();
      const a = document.createElement('a');
      a.href = URL.createObjectURL(blob);
      a.download = 'emby-in-one.log';
      a.click();
      URL.revokeObjectURL(a.href);
    },
    async clearLogs() { if(!confirm('确认清空所有日志？')) return; try { await this.api('/admin/api/logs', { method:'DELETE' }); this.logs = []; } catch(e) { alert('清空失败：' + (e.message || '未知错误')); } },
    getProxyName(id) { const p = this.proxyList.find(x => x.id === id); return p ? p.name : '不使用'; },
    openAddServer() { this.editID = null; this.editIndex = null; this.refreshUA(); this.serverForm = { name:'', url:'', streamingUrlsText:'', authType:'password', spoofClient:'passthrough', uaProfileId:'', followRedirects:true, proxyId:null, priorityMetadata:false, aggregationDisabled:false, directRedirect:false, pagedScan:false, maxConcurrent:0, customUserAgent:'', customClient:'', customClientVersion:'', customDeviceName:'', customDeviceId:'' }; this.showModal = true; },
    editServer(s) { this.editID = s.id || s.index; this.editIndex = s.index; this.refreshUA(); this.serverForm = { ...s, password:'', apiKey:'', uaProfileId: s.uaProfileId || '', maxConcurrent: s.maxConcurrent || 0, streamingUrlsText: (s.streamingUrls && s.streamingUrls.length ? s.streamingUrls : (s.streamingUrl ? [s.streamingUrl] : [])).join('\n'), customUserAgent: s.customUserAgent || '', customClient: s.customClient || '', customClientVersion: s.customClientVersion || '', customDeviceName: s.customDeviceName || '', customDeviceId: s.customDeviceId || '' }; this.showModal = true; },
    async saveServer() {
      const target = this.editID !== null && this.editID !== undefined ? this.editID : this.editIndex;
      const m = target === null || target === undefined ? 'POST' : 'PUT';
      const payload = { ...this.serverForm, streamingUrls: (this.serverForm.streamingUrlsText || '').split(/[\n,]/).map(x => x.trim()).filter(x => x !== '') };
      delete payload.streamingUrlsText;
      try {
        const res = await this.api('/admin/api/upstream' + (target===null||target===undefined?'':'/'+target), { method:m, body:JSON.stringify(payload) });
        if (res.warning) { alert('提示：' + res.warning); }
        this.showModal = false;
        await this.refreshServers();
        await this.refreshDashboard();
      } catch (e) {
        alert('保存失败：' + (e.message || '未知错误'));
      }
    },
    async deleteServer(id) { if(!confirm('删除服务器？')) return; try { await this.api('/admin/api/upstream/'+id, { method:'DELETE' }); await this.refreshServers(); } catch(e) { alert('删除失败：' + (e.message || '未知错误')); } },
    async reconnectServer(id) { try { await this.api('/admin/api/upstream/'+id+'/reconnect', { method:'POST' }); await this.refreshServers(); } catch(e) { alert('重连失败：' + (e.message || '未知错误')); } },
    async reorder(from, to) { try { await this.api('/admin/api/upstream/reorder', { method:'POST', body:JSON.stringify({fromIndex:from, toIndex:to}) }); await this.refreshServers(); } catch(e) { alert('排序失败：' + (e.message || '未知错误')); } },
    openAddProxy() { this.proxyForm = { name:'', url:'' }; this.proxyTestState = { loading: false, result: null }; this.showProxyModal = true; },
    async testProxy(proxyUrl, targetUrl) {
      try {
        const res = await this.api('/admin/api/proxies/test', { method:'POST', body:JSON.stringify({ proxyUrl, targetUrl }) });
        return res;
      } catch(e) {
        return { success: false, latency: 0, error: (e && e.message) ? e.message : '请求失败' };
      }
    },
    async testProxyById(proxyId, targetUrl) {
      try {
        const res = await this.api('/admin/api/proxies/test', { method:'POST', body:JSON.stringify({ proxyId, targetUrl }) });
        return res;
      } catch(e) {
        return { success: false, latency: 0, error: (e && e.message) ? e.message : '请求失败' };
      }
    },
    async testProxyModal() {
      if (!this.proxyForm.url) { alert('请先填写代理 URL'); return; }
      this.proxyTestState.loading = true;
      this.proxyTestState.result = null;
      const r = await this.testProxy(this.proxyForm.url, 'https://www.google.com');
      this.proxyTestState.loading = false;
      this.proxyTestState.result = r;
    },
    async testProxyCard(p) {
      p.testing = true;
      const r1 = await this.testProxyById(p.id, 'https://www.google.com');
      const bound = this.upstreamList.find(s => s.proxyId === p.id);
      let msg = r1.success ? `谷歌连通: ✓ ${r1.latency}ms` : `谷歌连通: ✗ ${r1.error || 'HTTP '+r1.statusCode}`;
      if (bound) {
        const r2 = await this.testProxyById(p.id, bound.url);
        msg += '\n' + (r2.success ? `${bound.name}: ✓ ${r2.latency}ms` : `${bound.name}: ✗ ${r2.error || 'HTTP '+r2.statusCode}`);
      }
      p.testing = false;
      alert(msg);
    },
    async saveProxy() { try { await this.api('/admin/api/proxies', { method:'POST', body:JSON.stringify(this.proxyForm) }); this.showProxyModal = false; await this.refreshProxies(); } catch(e) { alert('添加失败：' + (e.message || '未知错误')); } },
    async deleteProxy(id) { if(!confirm('删除代理？')) return; try { await this.api('/admin/api/proxies/'+id, { method:'DELETE' }); await this.refreshProxies(); } catch(e) { alert('删除失败：' + (e.message || '未知错误')); } },
    async refreshUsers() {
      try { this.userList = await this.api('/admin/api/users'); } catch(e) { this.userList = []; }
      try { this.upstreamList = await this.api('/admin/api/upstream'); } catch(e) {}
      try { const gh = await this.api('/admin/api/home-libraries'); this.globalHidden = gh.hidden || {}; } catch(e) { this.globalHidden = {}; }
      this.$nextTick(()=>lucide.createIcons());
    },
    openAddUser() { this.editUserId = null; this.userForm = { username:'', password:'', enabled:true, allowedServers:[], maxConcurrent: 1 }; this.userLibraryGroups = []; this.showUserModal = true; this.$nextTick(()=>lucide.createIcons()); },
    async editUser(u) {
      this.editUserId = u.id;
      this.userForm = { username:u.username, password:'', enabled:u.enabled, allowedServers: u.allowedServers ? [...u.allowedServers] : [], maxConcurrent: u.maxConcurrent !== undefined ? u.maxConcurrent : 1 };
      this.showUserModal = true;
      this.userLibraryGroups = [];
      this.libraryGroupsLoading = true;
      try {
        // 只列出该用户有权访问的服务器；未限制（全部）时列出全部。
        const scope = this.userForm.allowedServers.length > 0
          ? this.upstreamList.filter(s => this.userForm.allowedServers.includes(s.id))
          : this.upstreamList;
        this.userLibraryGroups = await this.loadLibraryGroups(scope, u.hiddenLibraries);
      } finally {
        this.libraryGroupsLoading = false;
        this.$nextTick(()=>lucide.createIcons());
      }
    },
    async saveUser() {
      try {
        const maxConcurrent = this.userForm.maxConcurrent !== undefined && this.userForm.maxConcurrent !== null && this.userForm.maxConcurrent !== '' ? Number(this.userForm.maxConcurrent) : 1;
        if (this.editUserId) {
          const body = {};
          if (this.userForm.username) body.username = this.userForm.username;
          if (this.userForm.password && (this.userForm.password.length < 8 || this.userForm.password.length > 128)) { alert('密码长度必须介于 8 和 128 之间'); return; }
          if (this.userForm.password) body.password = this.userForm.password;
          body.enabled = this.userForm.enabled;
          body.allowedServers = this.userForm.allowedServers || [];
          body.maxConcurrent = maxConcurrent;
          // 离线服务器不提交 key（后端保持原配置），在线服务器提交勾选结果（含空数组 = 全部显示）。
          body.hiddenLibraries = this.groupHiddenPayload(this.userLibraryGroups);
          await this.api('/admin/api/users/' + this.editUserId, { method:'PUT', body:JSON.stringify(body) });
        } else {
          if (!this.userForm.username || !this.userForm.password) { alert('用户名和密码不能为空'); return; }
          if (this.userForm.password.length < 8 || this.userForm.password.length > 128) { alert('密码长度必须介于 8 和 128 之间'); return; }
          const body = { username:this.userForm.username, password:this.userForm.password, allowedServers: this.userForm.allowedServers || [], maxConcurrent: maxConcurrent };
          await this.api('/admin/api/users', { method:'POST', body:JSON.stringify(body) });
        }
        this.showUserModal = false; await this.refreshUsers();
      } catch(e) { alert('保存失败：' + (e.message || '未知错误')); }
    },
    async loadLibraryGroups(servers, hidden) {
      hidden = hidden || {};
      return Promise.all(servers.map(async (s) => {
        const stored = (hidden[s.id] || []).slice();
        try {
          const libraries = await this.api('/admin/api/upstream/' + (s.id || s.index) + '/libraries');
          // 在线服务器只保留仍存在的库 ID：上游已删除的库在保存时自然清除。
          return { serverId: s.id, name: s.name, online: true, libraries: libraries, hiddenIds: stored.filter(id => libraries.some(l => l.id === id)) };
        } catch (e) {
          // 离线服务器保留已存 ID 供显示计数；保存时不提交该组 key。
          return { serverId: s.id, name: s.name, online: false, libraries: [], hiddenIds: stored };
        }
      }));
    },
    isGlobalHidden(serverId, libId) {
      return !!(this.globalHidden && this.globalHidden[serverId] && this.globalHidden[serverId].includes(libId));
    },
    getSelectableLibraries(g) {
      return (g.libraries || []).filter(l => !this.isGlobalHidden(g.serverId, l.id));
    },
    toggleGroupAll(g, val) {
      const selectable = this.getSelectableLibraries(g);
      if (val) {
        const current = new Set(g.hiddenIds);
        selectable.forEach(l => current.add(l.id));
        g.hiddenIds = Array.from(current);
      } else {
        const selectableIds = new Set(selectable.map(l => l.id));
        g.hiddenIds = g.hiddenIds.filter(id => !selectableIds.has(id));
      }
    },
    isGroupAllHidden(g) {
      const selectable = this.getSelectableLibraries(g);
      return selectable.length > 0 && selectable.every(l => g.hiddenIds.includes(l.id));
    },
    toggleGlobalGroupAll(g, val) { g.hiddenIds = val ? g.libraries.map(l => l.id) : []; },
    isGlobalGroupAllHidden(g) { return g.libraries.length > 0 && g.libraries.every(l => g.hiddenIds.includes(l.id)); },
    groupHiddenPayload(groups) {
      const payload = {};
      for (const g of groups) {
        if (!g.online) continue; // 离线组不提交 key，后端不触碰其已存配置
        payload[g.serverId] = g.hiddenIds.slice();
      }
      return payload;
    },
    async openAdminHome() {
      this.adminHomeOpen = true;
      this.adminLibraryGroups = [];
      this.libraryGroupsLoading = true;
      try {
        const hidden = (await this.api('/admin/api/home-libraries')).hidden || {};
        this.adminLibraryGroups = await this.loadLibraryGroups(this.upstreamList, hidden);
      } finally {
        this.libraryGroupsLoading = false;
        this.$nextTick(()=>lucide.createIcons());
      }
    },
    async saveAdminHome() {
      try {
        const hidden = this.groupHiddenPayload(this.adminLibraryGroups);
        await this.api('/admin/api/home-libraries', { method:'PUT', body:JSON.stringify({ hidden }) });
        this.globalHidden = hidden;
        this.adminHomeOpen = false;
        await this.refreshUsers();
      } catch(e) { alert('保存失败：' + (e.message || '未知错误')); }
    },
    async toggleUser(u) { try { const enabled = !u.enabled; await this.api('/admin/api/users/' + u.id, { method:'PUT', body:JSON.stringify({enabled}) }); await this.refreshUsers(); } catch(e) { alert('操作失败：' + (e.message || '未知错误')); } },
    async deleteUser(id) { if(!confirm('删除用户？该操作不可撤销。')) return; try { await this.api('/admin/api/users/' + id, { method:'DELETE' }); await this.refreshUsers(); } catch(e) { alert('删除失败：' + (e.message || '未知错误')); } }
  }
}).mount('#app');
