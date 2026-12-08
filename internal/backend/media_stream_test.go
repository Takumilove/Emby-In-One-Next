package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// TestVideoStreamSwitchesToMediaSourceServer covers the crossover where the named
// media source lives on another upstream: the stream must be served by that server,
// using that server's own copy of the item id and its access token.
func TestVideoStreamSwitchesToMediaSourceServer(t *testing.T) {
	var primaryStreams atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		default:
			if strings.HasPrefix(r.URL.Path, "/Videos/") {
				primaryStreams.Add(1)
			}
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	var secondaryRequest atomic.Value
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Videos/episode-b/stream.mkv":
			secondaryRequest.Store(r.URL.Path + "|" + r.URL.Query().Get("api_key"))
			w.Header().Set("Content-Type", "video/x-matroska")
			_, _ = w.Write([]byte("secondary-stream"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	withTempAppConfig(t, dualUpstreamConfig(primary.URL, secondary.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualEpisode := app.IDStore.GetOrCreateVirtualID("episode-a", app.Upstream.Clients()[0].ID)
		virtualMediaSource := app.IDStore.GetOrCreateVirtualID("ms-b", app.Upstream.Clients()[1].ID)
		// Server B holds its own copy of the same episode.
		app.IDStore.AssociateAdditionalInstance(virtualEpisode, "episode-b", app.Upstream.Clients()[1].ID)

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Videos/"+virtualEpisode+"/stream.mkv?MediaSourceId="+virtualMediaSource+"&api_key="+token, nil, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("stream status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Body.String(); got != "secondary-stream" {
			t.Fatalf("stream body = %q, want the secondary server's bytes", got)
		}
		if got, _ := secondaryRequest.Load().(string); got != "/Videos/episode-b/stream.mkv|tok-b" {
			t.Fatalf("secondary request = %q, want this server's item id and access token", got)
		}
		if n := primaryStreams.Load(); n != 0 {
			t.Fatalf("primary received %d stream request(s), want 0", n)
		}
	})
}

func TestVideoStreamFailsExplicitlyWhenMediaSourceTargetServerIsUnavailable(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/episode-a/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{{
					"Id":        "ms-b",
					"Container": "mkv",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "user-b"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	withTempAppConfig(t, dualUpstreamConfig(primary.URL, secondary.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualEpisode := app.IDStore.GetOrCreateVirtualID("episode-a", app.Upstream.Clients()[0].ID)
		virtualMS := app.IDStore.GetOrCreateVirtualID("ms-b", app.Upstream.Clients()[1].ID)
		app.Upstream.GetClient(1).setOffline("test offline")

		rr := doJSONRequest(t, handler, http.MethodGet, "/Videos/"+virtualEpisode+"/stream.mkv?MediaSourceId="+virtualMS+"&api_key="+token, nil, "")
		if rr.Code == http.StatusOK {
			t.Fatalf("stream unexpectedly succeeded: %s", rr.Body.String())
		}
	})
}

// TestCrossServerStreamReusesPlaybackSessionViaProxyDeviceID 复现 Hills Windows 等无 DeviceId 客户端
// 在跨服切源（主源 A -> 副源 B）时，先由主程序带 X-Emby-Token 探测，再由内置播放器（不同 UA、仅带 api_key）
// 拉流被并发限制误判为第二台设备返回 429 的问题，并验证内部参数 _eio_did 不会泄露到上游重定向 URL。
func TestCrossServerStreamReusesPlaybackSessionViaProxyDeviceID(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodPost && r.URL.Path == "/Items/ep-a/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "ps-a",
				"MediaSources": []map[string]any{{
					"Id":              "ms-a",
					"Container":       "mp4",
					"DirectStreamUrl": "/Videos/ep-a/stream.mp4?Static=true&MediaSourceId=ms-a",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodPost && r.URL.Path == "/Items/ep-b/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "ps-b",
				"MediaSources": []map[string]any{{
					"Id":              "ms-b",
					"Container":       "mp4",
					"DirectStreamUrl": "/Videos/ep-b/stream.mp4?Static=true&MediaSourceId=ms-b",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	cfg := fmt.Sprintf(`server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "redirect"
timeouts:
  api: 30000
  global: 15000
  login: 10000
  healthCheck: 10000
  healthInterval: 60000
proxies: []
upstream:
  - name: "Cherry"
    url: %q
    username: "u1"
    password: "p1"
    maxConcurrent: 1
  - name: "UHD"
    url: %q
    username: "u2"
    password: "p2"
    maxConcurrent: 1
`, primary.URL, secondary.URL)

	withTempAppConfig(t, cfg, func(app *App, handler http.Handler) {
		userToken := createRegularUser(t, handler)
		srvA := app.Upstream.Clients()[0].ID
		srvB := app.Upstream.Clients()[1].ID

		virtualEp := app.IDStore.GetOrCreateVirtualID("ep-a", srvA)
		app.IDStore.AssociateAdditionalInstance(virtualEp, "ep-b", srvB)

		// 1. Hills 主程序发起 PlaybackInfo（不带 DeviceId，UA 为 Hills Windows）
		pbReq := httptest.NewRequest(http.MethodPost, "/Items/"+virtualEp+"/PlaybackInfo", strings.NewReader(`{}`))
		pbReq.RemoteAddr = "127.0.0.1:55352"
		pbReq.Header.Set("Content-Type", "application/json")
		pbReq.Header.Set("X-Emby-Token", userToken)
		pbReq.Header.Set("User-Agent", "Hills Windows/1.7.2 (windows)")
		pbRR := httptest.NewRecorder()
		handler.ServeHTTP(pbRR, pbReq)
		if pbRR.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo status = %d, want 200 (body=%s)", pbRR.Code, pbRR.Body.String())
		}

		var pbPayload map[string]any
		if err := json.Unmarshal(pbRR.Body.Bytes(), &pbPayload); err != nil {
			t.Fatalf("unmarshal PlaybackInfo: %v", err)
		}
		sources, _ := pbPayload["MediaSources"].([]any)
		if len(sources) != 2 {
			t.Fatalf("MediaSources count = %d, want 2", len(sources))
		}
		secondMS, _ := sources[1].(map[string]any)
		directURL, _ := secondMS["DirectStreamUrl"].(string)
		parsedDirect, err := url.Parse(directURL)
		if err != nil {
			t.Fatalf("parse DirectStreamUrl %q: %v", directURL, err)
		}
		if parsedDirect.Query().Get(proxyDeviceIDQueryParam) == "" {
			t.Fatalf("DirectStreamUrl missing %s: %q", proxyDeviceIDQueryParam, directURL)
		}

		// 2. Hills 主程序携带 X-Emby-Token 先请求副源直链，成功切源并获得 302
		probeReq := httptest.NewRequest(http.MethodGet, directURL, nil)
		probeReq.RemoteAddr = "127.0.0.1:55353"
		probeReq.Header.Set("X-Emby-Token", userToken)
		probeReq.Header.Set("User-Agent", "Hills Windows/1.7.2 (windows)")
		probeRR := httptest.NewRecorder()
		handler.ServeHTTP(probeRR, probeReq)
		if probeRR.Code != http.StatusFound {
			t.Fatalf("Hills probe stream status = %d, want 302 (body=%s)", probeRR.Code, probeRR.Body.String())
		}
		if loc := probeRR.Header().Get("Location"); strings.Contains(loc, proxyDeviceIDQueryParam) {
			t.Fatalf("redirect Location leaked %s: %q", proxyDeviceIDQueryParam, loc)
		}

		// 3. 内置播放器内核使用同一 DirectStreamUrl（仅凭 api_key，更换 User-Agent，无 X-Emby-Device-Id）
		playerReq := httptest.NewRequest(http.MethodGet, directURL, nil)
		playerReq.RemoteAddr = "127.0.0.1:55354"
		playerReq.Header.Set("User-Agent", "libmpv/0.38.0")
		playerRR := httptest.NewRecorder()
		handler.ServeHTTP(playerRR, playerReq)
		if playerRR.Code != http.StatusFound {
			t.Fatalf("player stream status = %d, want 302 (body=%s)", playerRR.Code, playerRR.Body.String())
		}
		loc := playerRR.Header().Get("Location")
		if !strings.HasPrefix(loc, secondary.URL+"/Videos/ep-b/stream.mp4") {
			t.Fatalf("player redirect Location = %q, want secondary upstream URL", loc)
		}
		if strings.Contains(loc, proxyDeviceIDQueryParam) {
			t.Fatalf("player redirect Location leaked %s: %q", proxyDeviceIDQueryParam, loc)
		}
		if got := app.PlaybackLimiter.CountForServer(srvA); got != 0 {
			t.Fatalf("CountForServer(primary) = %d, want 0 after switch", got)
		}
		if got := app.PlaybackLimiter.CountForServer(srvB); got != 1 {
			t.Fatalf("CountForServer(secondary) = %d, want 1", got)
		}

		// 4. 另一台明确声明不同 X-Emby-Device-Id 的客户端拿着同一链接仍必须被 429 拦截
		otherReq := httptest.NewRequest(http.MethodGet, directURL, nil)
		otherReq.RemoteAddr = "192.168.1.99:40000"
		otherReq.Header.Set("X-Emby-Device-Id", "another-device-id")
		otherRR := httptest.NewRecorder()
		handler.ServeHTTP(otherRR, otherReq)
		if otherRR.Code != http.StatusTooManyRequests {
			t.Fatalf("other explicit device status = %d, want 429 (body=%s)", otherRR.Code, otherRR.Body.String())
		}
	})
}

// TestCrossServerSwitchDoesNotEvictOtherDeviceOnPreviousServer 验证当用户允许多设备并发时，
// 设备 B 从主服 A 切源到副服 B，不会误杀同一用户在主服 A 上仍在播放的设备 A 会话。
func TestCrossServerSwitchDoesNotEvictOtherDeviceOnPreviousServer(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodPost && r.URL.Path == "/Items/ep-a/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{{"Id": "ms-a", "Container": "mp4"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Videos/ep-b/stream.mp4":
			_, _ = w.Write([]byte("ok"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	cfg := fmt.Sprintf(`server:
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
    url: %q
    username: "u1"
    password: "p1"
    maxConcurrent: 2
  - name: "B"
    url: %q
    username: "u2"
    password: "p2"
    maxConcurrent: 2
`, primary.URL, secondary.URL)

	withTempAppConfig(t, cfg, func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		aliceID := createTestUser(t, handler, adminToken, "alice", "alice123")
		maxConcurrent := 2
		if err := app.UserStore.UpdateWithLimit(aliceID, nil, nil, nil, nil, &maxConcurrent); err != nil {
			t.Fatalf("update MaxConcurrent: %v", err)
		}
		aliceToken := loginTokenAs(t, handler, "alice", "alice123")

		srvA := app.Upstream.Clients()[0].ID
		srvB := app.Upstream.Clients()[1].ID
		virtualEp := app.IDStore.GetOrCreateVirtualID("ep-a", srvA)
		app.IDStore.AssociateAdditionalInstance(virtualEp, "ep-b", srvB)
		virtualMSB := app.IDStore.GetOrCreateVirtualID("ms-b", srvB)

		// 设备 1 在主服 A 开始播放
		dev1Req := httptest.NewRequest(http.MethodPost, "/Items/"+virtualEp+"/PlaybackInfo", strings.NewReader(`{}`))
		dev1Req.Header.Set("Content-Type", "application/json")
		dev1Req.Header.Set("X-Emby-Token", aliceToken)
		dev1Req.Header.Set("X-Emby-Device-Id", "device-1")
		dev1RR := httptest.NewRecorder()
		handler.ServeHTTP(dev1RR, dev1Req)
		if dev1RR.Code != http.StatusOK {
			t.Fatalf("device-1 PlaybackInfo status = %d", dev1RR.Code)
		}

		// 设备 2 在主服 A 获取 PlaybackInfo 后，拉流切源到副服 B
		dev2PB := httptest.NewRequest(http.MethodPost, "/Items/"+virtualEp+"/PlaybackInfo", strings.NewReader(`{}`))
		dev2PB.Header.Set("Content-Type", "application/json")
		dev2PB.Header.Set("X-Emby-Token", aliceToken)
		dev2PB.Header.Set("X-Emby-Device-Id", "device-2")
		dev2PBRR := httptest.NewRecorder()
		handler.ServeHTTP(dev2PBRR, dev2PB)
		if dev2PBRR.Code != http.StatusOK {
			t.Fatalf("device-2 PlaybackInfo status = %d", dev2PBRR.Code)
		}

		dev2Stream := httptest.NewRequest(http.MethodGet,
			"/Videos/"+virtualEp+"/stream.mp4?MediaSourceId="+virtualMSB+"&api_key="+aliceToken, nil)
		dev2Stream.Header.Set("X-Emby-Device-Id", "device-2")
		dev2StreamRR := httptest.NewRecorder()
		handler.ServeHTTP(dev2StreamRR, dev2Stream)
		if dev2StreamRR.Code != http.StatusOK {
			t.Fatalf("device-2 switch stream status = %d, want 200 (body=%s)", dev2StreamRR.Code, dev2StreamRR.Body.String())
		}

		if got := app.PlaybackLimiter.CountForServer(srvA); got != 1 {
			t.Fatalf("CountForServer(A) = %d, want 1 (device-1 session on A must not be evicted)", got)
		}
		if got := app.PlaybackLimiter.CountForServer(srvB); got != 1 {
			t.Fatalf("CountForServer(B) = %d, want 1", got)
		}
		if got := app.PlaybackLimiter.CountForUser(aliceID); got != 2 {
			t.Fatalf("CountForUser(alice) = %d, want 2", got)
		}
	})
}
