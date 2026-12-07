package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func createTestRegularUser(t *testing.T, app *App, handler http.Handler, adminToken, username, password string) (userID, token string) {
	t.Helper()
	rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users",
		map[string]any{"username": username, "password": password}, adminToken)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create user %s: status=%d body=%s", username, rr.Code, rr.Body.String())
	}
	for _, u := range app.UserStore.List() {
		if u.Username == username {
			userID = u.ID
			break
		}
	}
	if userID == "" {
		t.Fatalf("user %s not found in UserStore", username)
	}
	token = loginTokenAs(t, handler, username, password)
	return userID, token
}

func TestResumeEnrichConcurrentAcrossServersAndSingleFallback(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	trackInFlight := func() func() {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		return func() { inFlight.Add(-1) }
	}

	makeServer := func(userID, prefix string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-" + prefix, "User": map[string]any{"Id": userID}})
			case r.Method == http.MethodGet && r.URL.Path == "/Users/"+userID+"/Items":
				// 模拟上游批量查询未命中，触发单项并发补拉
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/Users/"+userID+"/Items/"):
				done := trackInFlight()
				defer done()
				time.Sleep(40 * time.Millisecond)
				origID := strings.TrimPrefix(r.URL.Path, "/Users/"+userID+"/Items/")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":           origID,
					"Name":         "Title-" + origID,
					"Type":         "Movie",
					"RunTimeTicks": int64(100000),
				})
			default:
				http.NotFound(w, r)
			}
		}))
	}

	srvA := makeServer("user-a", "a")
	defer srvA.Close()
	srvB := makeServer("user-b", "b")
	defer srvB.Close()

	withTempAppConfig(t, dualUpstreamConfig(srvA.URL, srvB.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		bobID, bobToken := createTestRegularUser(t, app, handler, adminToken, "bob", "bob12345")

		serverA := app.Upstream.Clients()[0].ID
		serverB := app.Upstream.Clients()[1].ID

		entries := []struct {
			serverID string
			origID   string
			pos      int64
		}{
			{serverA, "a-1", 10000},
			{serverB, "b-1", 20000},
			{serverA, "a-2", 30000},
			{serverB, "b-2", 40000},
		}
		virtualIDs := make([]string, len(entries))
		for i, e := range entries {
			vid := app.IDStore.GetOrCreateVirtualID(e.origID, e.serverID)
			virtualIDs[i] = vid
			if err := app.WatchStore.RecordProgress(&WatchProgress{
				ProxyUserID:    bobID,
				VirtualItemID:  vid,
				ServerID:       e.serverID,
				OriginalItemID: e.origID,
				ItemType:       "Movie",
				PositionTicks:  e.pos,
				RuntimeTicks:   100000,
			}); err != nil {
				t.Fatalf("RecordProgress: %v", err)
			}
			time.Sleep(2 * time.Millisecond)
		}

		rr := doAuthJSON(t, handler, http.MethodGet, "/Users/"+app.Auth.ProxyUserID()+"/Items/Resume?Limit=10", nil, bobToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("resume status=%d body=%s", rr.Code, rr.Body.String())
		}

		if peak := maxInFlight.Load(); peak < 2 {
			t.Fatalf("expected concurrent upstream single-item fetches, maxInFlight=%d", peak)
		}

		var payload struct {
			Items []struct {
				ID       string         `json:"Id"`
				Name     string         `json:"Name"`
				UserData map[string]any `json:"UserData"`
			} `json:"Items"`
			TotalRecordCount int `json:"TotalRecordCount"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal resume: %v", err)
		}
		if payload.TotalRecordCount != 4 || len(payload.Items) != 4 {
			t.Fatalf("got %d items (total=%d), want 4", len(payload.Items), payload.TotalRecordCount)
		}
		// GetResumeItems 按 last_played 倒序返回，最后写入的 b-2 排在首位
		for i, item := range payload.Items {
			expectedIdx := len(entries) - 1 - i
			if item.ID != virtualIDs[expectedIdx] {
				t.Fatalf("item[%d].Id = %q, want %q", i, item.ID, virtualIDs[expectedIdx])
			}
			if pos, _ := numericInt64(item.UserData["PlaybackPositionTicks"]); pos != entries[expectedIdx].pos {
				t.Fatalf("item[%d].PositionTicks = %d, want %d", i, pos, entries[expectedIdx].pos)
			}
		}
	})
}

func TestResumeEnrichMetadataCacheHitAndFreshLocalUserData(t *testing.T) {
	var upstreamMetadataHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/user-a/Items":
			upstreamMetadataHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{
						"Id":           "movie-1",
						"Name":         "Cached Movie",
						"Type":         "Movie",
						"RunTimeTicks": int64(100000),
						"MediaSources": []any{
							map[string]any{"Id": "ms-orig-1", "Name": "1080p"},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		bobID, bobToken := createTestRegularUser(t, app, handler, adminToken, "bob", "bob12345")

		serverID := app.Upstream.Clients()[0].ID
		virtualID := app.IDStore.GetOrCreateVirtualID("movie-1", serverID)
		if err := app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID:    bobID,
			VirtualItemID:  virtualID,
			ServerID:       serverID,
			OriginalItemID: "movie-1",
			ItemType:       "Movie",
			PositionTicks:  12000,
			RuntimeTicks:   100000,
		}); err != nil {
			t.Fatalf("RecordProgress: %v", err)
		}

		fetchResume := func() (int64, string) {
			rr := doAuthJSON(t, handler, http.MethodGet, fmt.Sprintf("/Users/%s/Items/Resume", app.Auth.ProxyUserID()), nil, bobToken)
			if rr.Code != http.StatusOK {
				t.Fatalf("resume status=%d body=%s", rr.Code, rr.Body.String())
			}
			var payload map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			items, _ := payload["Items"].([]any)
			if len(items) != 1 {
				t.Fatalf("expected 1 resume item, got %d", len(items))
			}
			first, _ := items[0].(map[string]any)
			ud, _ := first["UserData"].(map[string]any)
			pos, _ := numericInt64(ud["PlaybackPositionTicks"])
			sources, _ := first["MediaSources"].([]any)
			ms, _ := sources[0].(map[string]any)
			msID, _ := ms["Id"].(string)
			return pos, msID
		}

		pos1, msID1 := fetchResume()
		if pos1 != 12000 {
			t.Fatalf("first pos = %d, want 12000", pos1)
		}
		if msID1 == "" || msID1 == "ms-orig-1" {
			t.Fatalf("expected virtualized MediaSource Id, got %q", msID1)
		}
		if hits := upstreamMetadataHits.Load(); hits != 1 {
			t.Fatalf("first upstream hits = %d, want 1", hits)
		}

		// 更新本地播放进度后再次刷新 Resume：应直接命中缓存且输出最新进度、嵌套 ID 不被重复改写
		if err := app.WatchStore.UpdatePosition(bobID, virtualID, 55000, 100000); err != nil {
			t.Fatalf("UpdatePosition: %v", err)
		}
		pos2, msID2 := fetchResume()
		if pos2 != 55000 {
			t.Fatalf("second pos = %d, want 55000", pos2)
		}
		if msID2 != msID1 {
			t.Fatalf("MediaSource Id changed on cached hit: %q != %q", msID2, msID1)
		}
		if hits := upstreamMetadataHits.Load(); hits != 1 {
			t.Fatalf("expected cache hit on second call, upstream hits=%d want 1", hits)
		}
	})
}

func TestResumeMetadataCacheIsolationAndExpiry(t *testing.T) {
	var cache resumeMetadataCache
	orig := map[string]any{
		"Id": "m-1",
		"MediaSources": []any{
			map[string]any{"Id": "ms-1"},
		},
	}
	cache.set("srv-a", "m-1", orig)

	// 修改源 map 不得污染缓存内部副本
	orig["Id"] = "mutated-src"
	origSources := orig["MediaSources"].([]any)
	origSources[0].(map[string]any)["Id"] = "mutated-ms"

	got, ok := cache.get("srv-a", "m-1")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if got["Id"] != "m-1" {
		t.Fatalf("cache polluted by source mutation: Id=%v", got["Id"])
	}
	gotMS := got["MediaSources"].([]any)[0].(map[string]any)
	if gotMS["Id"] != "ms-1" {
		t.Fatalf("cache nested slice polluted by source mutation: msId=%v", gotMS["Id"])
	}

	// 修改返回值也不得污染缓存
	got["Id"] = "mutated-out"
	got2, ok := cache.get("srv-a", "m-1")
	if !ok || got2["Id"] != "m-1" {
		t.Fatalf("cache polluted by caller mutation: Id=%v", got2["Id"])
	}

	// 过期条目不应命中
	cache.mu.Lock()
	entry := cache.entries[resumeMetaKey{serverID: "srv-a", originalID: "m-1"}]
	entry.expiresAt = time.Now().Add(-time.Second)
	cache.entries[resumeMetaKey{serverID: "srv-a", originalID: "m-1"}] = entry
	cache.mu.Unlock()

	if _, ok := cache.get("srv-a", "m-1"); ok {
		t.Fatal("expected expired entry to miss")
	}
}
