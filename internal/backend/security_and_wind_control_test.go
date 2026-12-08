package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpstreamAuthBackoffAndHealthCheckSkip(t *testing.T) {
	var loginHits atomic.Int32
	var forceMode atomic.Int32 // 0=401, 1=429, 2=200

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			loginHits.Add(1)
			switch forceMode.Load() {
			case 0:
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			case 1:
				w.Header().Set("Retry-After", "120")
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": "recovered-token",
					"User":        map[string]any{"Id": "up-user-1"},
				})
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		client := app.Upstream.GetClient(0)
		if client == nil {
			t.Fatalf("missing upstream 0")
		}
		if client.IsOnline() {
			t.Fatalf("upstream should be offline on 401")
		}
		until, reason := client.backoffState(time.Now())
		if until.IsZero() || reason != "auth" {
			t.Fatalf("expected auth backoff, got until=%v reason=%q", until, reason)
		}

		hitsAfterInit := loginHits.Load()
		app.Upstream.runHealthCheckCycle(context.Background())
		if got := loginHits.Load(); got != hitsAfterInit {
			t.Fatalf("health check hit upstream during backoff: got=%d want=%d", got, hitsAfterInit)
		}

		// 验证 429 Retry-After 解析与限流退避记录
		client.clearAuthBackoff()
		forceMode.Store(1)
		client.Login(context.Background(), nil, app.Identity)
		until429, reason429 := client.backoffState(time.Now())
		if until429.IsZero() || reason429 != "rate_limit" {
			t.Fatalf("expected rate_limit backoff on 429, got until=%v reason=%q", until429, reason429)
		}

		// 手动重连应清除退避并立即恢复在线
		forceMode.Store(2)
		reconnected := app.Upstream.ReconnectByID(client.ID)
		if reconnected == nil || !reconnected.IsOnline() {
			t.Fatalf("manual reconnect should clear backoff and bring upstream online")
		}
		if untilAfter, _ := reconnected.backoffState(time.Now()); !untilAfter.IsZero() {
			t.Fatalf("backoff should be cleared after successful login")
		}
	})
}

func TestUpstreamAggregationToggleNoReloginAndFallback(t *testing.T) {
	var loginHitsA, loginHitsB atomic.Int32

	upA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			loginHitsA.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "ua"}})
		case r.URL.Path == "/Items/shared-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "shared-1", "Name": "From A", "Type": "Movie"})
		case r.Method == http.MethodPost && r.URL.Path == "/Sessions/Playing/Stopped":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upA.Close()

	upB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			loginHitsB.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "ub"}})
		case r.URL.Path == "/Items/shared-2":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "shared-2", "Name": "From B", "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upB.Close()

	withTempAppConfig(t, dualUpstreamConfig(upA.URL, upB.URL), func(app *App, handler http.Handler) {
		adminToken := loginToken(t, handler, "secret")
		clients := app.Upstream.Clients()
		idA, idB := clients[0].ID, clients[1].ID

		virtualID := app.IDStore.GetOrCreateVirtualID("shared-1", idA)
		app.IDStore.AssociateAdditionalInstance(virtualID, "shared-2", idB)

		beforeA, beforeB := loginHitsA.Load(), loginHitsB.Load()

		// 暂停节点 A 参与聚合：不得触发 A/B 重新登录
		rr := doJSONRequest(t, handler, http.MethodPatch, "/admin/api/upstream/"+idA+"/aggregation",
			map[string]any{"aggregationEnabled": false}, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("toggle aggregation status = %d body=%s", rr.Code, rr.Body.String())
		}
		if loginHitsA.Load() != beforeA || loginHitsB.Load() != beforeB {
			t.Fatalf("toggling aggregation triggered re-login: A(%d->%d) B(%d->%d)", beforeA, loginHitsA.Load(), beforeB, loginHitsB.Load())
		}

		// allowedClients 不再包含 A
		reqCtx := &RequestContext{ProxyUser: &tokenInfo{UserID: app.Auth.ProxyUserID(), Role: "admin"}}
		allowed := app.allowedClients(reqCtx)
		if len(allowed) != 1 || allowed[0].ID != idB {
			t.Fatalf("allowedClients = %#v, want only B", allowed)
		}

		// 访问详情应自动切到在线且开启聚合的副本 B
		rr = doJSONRequest(t, handler, http.MethodGet, "/Items/"+virtualID, nil, adminToken)
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "From B") {
			t.Fatalf("expected fallback to B when A paused, got status=%d body=%s", rr.Code, rr.Body.String())
		}

		// 正在播放的会话停止上报在节点暂停聚合后仍应成功处理
		rr = doJSONRequest(t, handler, http.MethodPost, "/Sessions/Playing/Stopped",
			map[string]any{"ItemId": virtualID}, adminToken)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("stopped report on paused server status = %d, want 204", rr.Code)
		}
	})
}

func TestUALibraryResidentLifecycleAndFixedOutboundHeaders(t *testing.T) {
	var seenMu sync.Mutex
	var seenUA, seenClient, seenDeviceID string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			seenMu.Lock()
			seenUA = r.Header.Get("User-Agent")
			seenClient = r.Header.Get("X-Emby-Client")
			seenDeviceID = r.Header.Get("X-Emby-Device-Id")
			seenMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-ua", "User": map[string]any{"Id": "u-ua"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID

		// 用 Hills Lite 作为管理员首个真实客户端登录，触发采集并自动种子化常驻身份
		loginReq := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName",
			strings.NewReader(`{"Username":"admin","Pw":"secret"}`))
		loginReq.Header.Set("Content-Type", "application/json")
		loginReq.Header.Set("User-Agent", "HillsLite/1.9.0")
		loginReq.Header.Set("X-Emby-Client", "Hills Lite")
		loginReq.Header.Set("X-Emby-Client-Version", "1.9.0")
		loginReq.Header.Set("X-Emby-Device-Name", "Desktop-PC")
		loginReq.Header.Set("X-Emby-Device-Id", "hills-dev-001")
		loginRR := httptest.NewRecorder()
		handler.ServeHTTP(loginRR, loginReq)
		if loginRR.Code != http.StatusOK {
			t.Fatalf("admin client login failed: %d body=%s", loginRR.Code, loginRR.Body.String())
		}
		var loginResp struct {
			AccessToken string `json:"AccessToken"`
		}
		if err := json.Unmarshal(loginRR.Body.Bytes(), &loginResp); err != nil || loginResp.AccessToken == "" {
			t.Fatalf("missing admin AccessToken in login response: err=%v body=%s", err, loginRR.Body.String())
		}
		adminToken := loginResp.AccessToken

		// 检查自动种子化的常驻身份和最近采集记录
		rr := doJSONRequest(t, handler, http.MethodGet, "/admin/api/ua", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /admin/api/ua status = %d body=%s", rr.Code, rr.Body.String())
		}
		var uaResp struct {
			Recent   []RecentUACapture `json:"recent"`
			Resident []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"resident"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &uaResp); err != nil {
			t.Fatalf("unmarshal ua list: %v", err)
		}
		if len(uaResp.Recent) == 0 || len(uaResp.Resident) == 0 {
			t.Fatalf("expected captured recent and seeded resident UA, got %+v", uaResp)
		}
		residentID := uaResp.Resident[0].ID

		// 分配常驻身份到上游服务器并校验出站请求头
		rr = doJSONRequest(t, handler, http.MethodPost, "/admin/api/ua/resident/"+residentID+"/assignments",
			map[string]any{"serverIds": []string{serverID}}, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("assign resident UA failed: %d body=%s", rr.Code, rr.Body.String())
		}
		waitForCondition(t, 2*time.Second, func() bool {
			seenMu.Lock()
			defer seenMu.Unlock()
			return seenClient == "Hills Lite" && seenDeviceID == "hills-dev-001"
		}, "resident UA headers applied on upstream reconnect")
		seenMu.Lock()
		gotUA := seenUA
		seenMu.Unlock()
		if gotUA != "HillsLite/1.9.0" {
			t.Fatalf("upstream User-Agent = %q, want HillsLite/1.9.0", gotUA)
		}

		// 绑定期间禁止删除，返回 409
		rr = doJSONRequest(t, handler, http.MethodDelete, "/admin/api/ua/resident/"+residentID, nil, adminToken)
		if rr.Code != http.StatusConflict {
			t.Fatalf("expected 409 deleting bound resident UA, got %d body=%s", rr.Code, rr.Body.String())
		}

		// 解绑后切回 passthrough 模式（跳过上游重登），此时应允许删除常驻身份
		rr = doJSONRequest(t, handler, http.MethodPost, "/admin/api/ua/resident/"+residentID+"/assignments",
			map[string]any{"serverIds": []string{}}, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("unassign resident UA failed: %d", rr.Code)
		}
		rr = doJSONRequest(t, handler, http.MethodDelete, "/admin/api/ua/resident/"+residentID, nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete unassigned resident UA failed: %d body=%s", rr.Code, rr.Body.String())
		}
	})
}

func TestRegularUserClientLoginCapturesUAAndIdentity(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-ua", "User": map[string]any{"Id": "u-ua"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		// 管理员仅以浏览器身份登录后台创建普通用户，不触发 Emby 客户端 UA 采集
		adminLoginReq := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName",
			strings.NewReader(`{"Username":"admin","Pw":"secret"}`))
		adminLoginReq.Header.Set("Content-Type", "application/json")
		adminLoginReq.Header.Set("User-Agent", "Mozilla/5.0 Chrome/130.0")
		adminLoginRR := httptest.NewRecorder()
		handler.ServeHTTP(adminLoginRR, adminLoginReq)
		if adminLoginRR.Code != http.StatusOK {
			t.Fatalf("admin browser login failed: %d body=%s", adminLoginRR.Code, adminLoginRR.Body.String())
		}
		var adminLoginResp struct {
			AccessToken string `json:"AccessToken"`
		}
		if err := json.Unmarshal(adminLoginRR.Body.Bytes(), &adminLoginResp); err != nil || adminLoginResp.AccessToken == "" {
			t.Fatalf("missing admin token: %v", err)
		}
		adminToken := adminLoginResp.AccessToken

		_ = createTestUser(t, handler, adminToken, "rao", "rao123456")

		// 普通用户 rao 使用 Hills Windows 登录（即使不带 X-Emby-Device-Id / X-Emby-Client 头）
		userLoginReq := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName",
			strings.NewReader(`{"Username":"rao","Pw":"rao123456"}`))
		userLoginReq.Header.Set("Content-Type", "application/json")
		userLoginReq.Header.Set("User-Agent", "Hills Windows/1.7.2 (windows; 26100)")
		userLoginRR := httptest.NewRecorder()
		handler.ServeHTTP(userLoginRR, userLoginReq)
		if userLoginRR.Code != http.StatusOK {
			t.Fatalf("regular user Hills login failed: %d body=%s", userLoginRR.Code, userLoginRR.Body.String())
		}
		var userLoginResp struct {
			AccessToken string `json:"AccessToken"`
		}
		if err := json.Unmarshal(userLoginRR.Body.Bytes(), &userLoginResp); err != nil || userLoginResp.AccessToken == "" {
			t.Fatalf("missing user token: %v", err)
		}

		// 验证 Identity 已按普通用户 token 捕获请求头
		captured := app.Identity.GetCaptured(userLoginResp.AccessToken)
		if got := captured.Get("User-Agent"); got != "Hills Windows/1.7.2 (windows; 26100)" {
			t.Fatalf("captured User-Agent = %q, want Hills Windows/1.7.2 (windows; 26100)", got)
		}

		// 验证管理后台 UA 管理能看到最近采集记录与自动种子化的常驻身份
		rr := doJSONRequest(t, handler, http.MethodGet, "/admin/api/ua", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /admin/api/ua status = %d body=%s", rr.Code, rr.Body.String())
		}
		var uaResp struct {
			Recent   []RecentUACapture `json:"recent"`
			Resident []struct {
				ID        string `json:"id"`
				UserAgent string `json:"userAgent"`
			} `json:"resident"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &uaResp); err != nil {
			t.Fatalf("unmarshal ua list: %v", err)
		}
		if len(uaResp.Recent) == 0 || uaResp.Recent[0].UserAgent != "Hills Windows/1.7.2 (windows; 26100)" {
			t.Fatalf("expected Hills Windows in recent captures, got %+v", uaResp.Recent)
		}
		if len(uaResp.Resident) == 0 || uaResp.Resident[0].UserAgent != "Hills Windows/1.7.2 (windows; 26100)" {
			t.Fatalf("expected seeded resident UA from regular user login, got %+v", uaResp.Resident)
		}
	})
}

func TestLiveGrantsPasswordRevocationAndDiagnosticFields(t *testing.T) {
	upA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "ua"}})
		case r.URL.Path == "/Items/item-a":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item-a", "Name": "Item A", "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upA.Close()

	upB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "ub"}})
		case r.URL.Path == "/Items/item-b":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item-b", "Name": "Item B", "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upB.Close()

	withTempAppConfig(t, dualUpstreamConfig(upA.URL, upB.URL), func(app *App, handler http.Handler) {
		adminToken := loginToken(t, handler, "secret")
		idA, idB := app.Upstream.Clients()[0].ID, app.Upstream.Clients()[1].ID
		itemA := app.IDStore.GetOrCreateVirtualID("item-a", idA)
		itemB := app.IDStore.GetOrCreateVirtualID("item-b", idB)

		// 创建允许全部服务器的用户，登录后立即收窄到仅 A
		rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users",
			map[string]any{"username": "alice", "password": "alice12345"}, adminToken)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create user failed: %d", rr.Code)
		}
		var created struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &created)
		aliceToken := loginTokenAs(t, handler, "alice", "alice12345")

		// 1. LiveGrants 实时收窄服务器权限，无需重登立刻生效
		rr = doAuthJSON(t, handler, http.MethodPut, "/admin/api/users/"+created.ID,
			map[string]any{"allowedServers": []string{idA}}, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("update allowedServers failed: %d", rr.Code)
		}
		rr = doAuthJSON(t, handler, http.MethodGet, "/Items/"+itemB, nil, aliceToken)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 on narrowed server without re-login, got %d", rr.Code)
		}
		rr = doAuthJSON(t, handler, http.MethodGet, "/Items/"+itemA, nil, aliceToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on allowed server A, got %d", rr.Code)
		}

		// 2. 节点诊断接口应返回延迟与并发字段
		rr = doJSONRequest(t, handler, http.MethodGet, "/admin/api/upstream", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /admin/api/upstream status = %d", rr.Code)
		}
		var list []map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &list)
		if len(list) == 0 || list[0]["lastLatencyMs"] == nil {
			t.Fatalf("expected non-nil lastLatencyMs after item request, got %#v", list)
		}

		// 3. 修改普通用户密码应立即吊销其现有令牌
		rr = doAuthJSON(t, handler, http.MethodPut, "/admin/api/users/"+created.ID,
			map[string]any{"password": "newpass12345"}, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("update password failed: %d", rr.Code)
		}
		rr = doAuthJSON(t, handler, http.MethodGet, "/Items/"+itemA, nil, aliceToken)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 after password change revoked token, got %d", rr.Code)
		}
	})
}

func TestPlaybackInfoAndDirectRedirectCredentialLeakGuards(t *testing.T) {
	const upstreamToken = "SECRET-UPSTREAM-TOKEN"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": upstreamToken, "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Items/movie-1/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []any{
					map[string]any{
						"Id":              "ms-1",
						"Protocol":        "Http",
						"Container":       "mkv",
						"Path":            "https://openlist.internal.test/d/movie.mkv?api_key=" + upstreamToken,
						"DirectStreamUrl": "/Videos/movie-1/stream.mkv?MediaSourceId=ms-1&api_key=" + upstreamToken,
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/Videos/movie-1/"):
			// 模拟外域 302 Location 意外携带了上游共享 AccessToken
			http.Redirect(w, r, "https://cdn.example.net/video.mkv?api_key="+upstreamToken, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cfg := fmtUpstreamDirectRedirectConfig(upstream.URL)
	withTempAppConfig(t, cfg, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		serverID := app.Upstream.Clients()[0].ID
		itemID := app.IDStore.GetOrCreateVirtualID("movie-1", serverID)

		// 1. PlaybackInfo 不得返回携带上游凭据的原始 Http Path
		rr := doJSONRequest(t, handler, http.MethodPost, "/Items/"+itemID+"/PlaybackInfo", map[string]any{}, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo status = %d body=%s", rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), upstreamToken) || strings.Contains(rr.Body.String(), "openlist.internal.test") {
			t.Fatalf("PlaybackInfo leaked upstream path or credential: %s", rr.Body.String())
		}

		// 2. directRedirect 外域 302 Location 携带上游 AccessToken 时应拦截并返回 502
		req := httptest.NewRequest(http.MethodGet, "/Videos/"+itemID+"/stream.mkv", nil)
		req.Header.Set("X-Emby-Token", token)
		streamRR := httptest.NewRecorder()
		handler.ServeHTTP(streamRR, req)
		if streamRR.Code != http.StatusBadGateway {
			t.Fatalf("expected 502 blocking unsafe redirect credential, got %d location=%q", streamRR.Code, streamRR.Header().Get("Location"))
		}
	})
}

func fmtUpstreamDirectRedirectConfig(url string) string {
	return `server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "proxy"
timeouts:
  api: 30000
  global: 15000
  login: 10000
  healthCheck: 10000
  healthInterval: 60000
proxies: []
upstream:
  - name: "A"
    url: "` + url + `"
    username: "u1"
    password: "p1"
    directRedirect: true
`
}
