package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPlaybackHistoryRecordingMergeAndAdminAPI(t *testing.T) {
	upA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "ua"}})
		case r.URL.Path == "/Users/ua/Items/movie-a":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":           "movie-a",
				"Name":         "Inception",
				"Type":         "Movie",
				"RunTimeTicks": int64(80000000000),
			})
		case r.Method == http.MethodPost && (r.URL.Path == "/Sessions/Playing" || r.URL.Path == "/Sessions/Playing/Progress" || r.URL.Path == "/Sessions/Playing/Stopped"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/Users/ua/FavoriteItems/movie-a":
			_ = json.NewEncoder(w).Encode(map[string]any{"IsFavorite": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upA.Close()

	upB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "ub"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upB.Close()

	withTempAppConfig(t, dualUpstreamConfig(upA.URL, upB.URL), func(app *App, handler http.Handler) {
		adminToken := loginToken(t, handler, "secret")
		idA, idB := app.Upstream.Clients()[0].ID, app.Upstream.Clients()[1].ID
		movieA := app.IDStore.GetOrCreateVirtualID("movie-a", idA)

		// 创建普通用户 alice
		rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users",
			map[string]any{"username": "alice", "password": "alice12345"}, adminToken)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create user failed: %d", rr.Code)
		}
		var alice struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &alice)
		aliceToken := loginTokenAs(t, handler, "alice", "alice12345")

		// 1. 普通用户起播、进度上报、停止应合并为同一条历史记录
		rr = doAuthJSON(t, handler, http.MethodPost, "/Sessions/Playing", map[string]any{
			"ItemId":        movieA,
			"DeviceId":      "dev-alice-1",
			"PositionTicks": int64(1000),
			"RunTimeTicks":  int64(10000),
			"PlayMethod":    "DirectStream",
		}, aliceToken)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("alice Playing status = %d", rr.Code)
		}
		rr = doAuthJSON(t, handler, http.MethodPost, "/Sessions/Playing/Progress", map[string]any{
			"ItemId":        movieA,
			"DeviceId":      "dev-alice-1",
			"PositionTicks": int64(5000),
			"RunTimeTicks":  int64(10000),
		}, aliceToken)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("alice Progress status = %d", rr.Code)
		}
		rr = doAuthJSON(t, handler, http.MethodPost, "/Sessions/Playing/Stopped", map[string]any{
			"ItemId":        movieA,
			"DeviceId":      "dev-alice-1",
			"PositionTicks": int64(6000),
			"RunTimeTicks":  int64(10000),
		}, aliceToken)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("alice Stopped status = %d", rr.Code)
		}

		// 2. 收藏操作不应写入播放历史
		rr = doAuthJSON(t, handler, http.MethodPost, "/Users/"+alice.ID+"/FavoriteItems/"+movieA, nil, aliceToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("favorite failed: %d", rr.Code)
		}

		// 3. 管理员播放也应纳入历史统计
		rr = doJSONRequest(t, handler, http.MethodPost, "/Sessions/Playing", map[string]any{
			"ItemId":        movieA,
			"DeviceId":      "dev-admin-1",
			"PositionTicks": int64(2000),
			"RunTimeTicks":  int64(10000),
		}, adminToken)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("admin Playing status = %d", rr.Code)
		}

		// 4. 校验 /admin/api/history 返回结果
		rr = doJSONRequest(t, handler, http.MethodGet, "/admin/api/history", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /admin/api/history status = %d body=%s", rr.Code, rr.Body.String())
		}
		var hist struct {
			Summary PlaybackHistorySummary `json:"summary"`
			Recent  []PlaybackHistoryEntry `json:"recent"`
			Users   []UserActivityStat     `json:"users"`
			Servers []ServerActivityStat   `json:"servers"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &hist); err != nil {
			t.Fatalf("unmarshal history: %v", err)
		}
		if hist.Summary.TotalPlays != 2 || hist.Summary.ActiveUsers7d != 2 || hist.Summary.ActiveServers7d != 1 {
			t.Fatalf("unexpected summary: %+v", hist.Summary)
		}
		if len(hist.Recent) != 2 {
			t.Fatalf("recent len = %d, want 2 (merged session)", len(hist.Recent))
		}
		// 检查上游统计：A 应为 0 天未播，B 应为从未播放 (-1)
		var statA, statB *ServerActivityStat
		for i := range hist.Servers {
			if hist.Servers[i].ServerID == idA {
				statA = &hist.Servers[i]
			} else if hist.Servers[i].ServerID == idB {
				statB = &hist.Servers[i]
			}
		}
		if statA == nil || statA.TotalPlays != 2 || statA.IdleDays != 0 {
			t.Fatalf("unexpected server A stat: %+v", statA)
		}
		if statB == nil || statB.TotalPlays != 0 || statB.IdleDays != -1 || statB.LastPlayedAt != 0 {
			t.Fatalf("unexpected server B stat: %+v", statB)
		}

		// 5. 按 userId 过滤
		rr = doJSONRequest(t, handler, http.MethodGet, "/admin/api/history?userId="+alice.ID, nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("filtered history status = %d", rr.Code)
		}
		var filtered struct {
			Recent []PlaybackHistoryEntry `json:"recent"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &filtered)
		if len(filtered.Recent) != 1 || filtered.Recent[0].PositionTicks != 6000 || filtered.Recent[0].ItemName != "Inception" {
			t.Fatalf("filtered recent = %+v", filtered.Recent)
		}

		// 6. 校验不同时间跨度的 7d / 30d 统计
		oldMs := time.Now().Add(-15 * 24 * time.Hour).UnixMilli()
		if err := app.PlaybackHistory.RecordPlayback(&PlaybackHistoryEntry{
			SessionKey:    "old-sess",
			UserID:        alice.ID,
			Username:      "alice",
			UserRole:      "user",
			ServerID:      idB,
			ServerName:    "B",
			VirtualItemID: "old-item",
			ItemName:      "Old Movie",
			StartedAt:     oldMs,
			LastActiveAt:  oldMs,
		}); err != nil {
			t.Fatalf("record historical entry: %v", err)
		}
		rr = doJSONRequest(t, handler, http.MethodGet, "/admin/api/history", nil, adminToken)
		_ = json.Unmarshal(rr.Body.Bytes(), &hist)
		if hist.Summary.TotalPlays != 3 || hist.Summary.Plays7d != 2 || hist.Summary.Plays30d != 3 {
			t.Fatalf("unexpected windowed summary: %+v", hist.Summary)
		}

		// 7. 清空历史
		rr = doJSONRequest(t, handler, http.MethodDelete, "/admin/api/history", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("clear history status = %d", rr.Code)
		}
		rr = doJSONRequest(t, handler, http.MethodGet, "/admin/api/history", nil, adminToken)
		_ = json.Unmarshal(rr.Body.Bytes(), &hist)
		if hist.Summary.TotalPlays != 0 || len(hist.Recent) != 0 {
			t.Fatalf("history not cleared: summary=%+v recent=%d", hist.Summary, len(hist.Recent))
		}
	})
}
