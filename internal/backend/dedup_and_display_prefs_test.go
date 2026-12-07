package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDedupSeparatesMovieAndSeriesWithSameTMDBAndConflictingIMDb(t *testing.T) {
	upA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "ua"}})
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
		idA, idB := app.Upstream.Clients()[0].ID, app.Upstream.Clients()[1].ID

		// 1. 电影和剧集拥有相同的 TMDB ID 999，绝不能合并为同一条
		movieItem := map[string]any{
			"Id":             "m-999",
			"Name":           "Same Title",
			"Type":           "Movie",
			"ProductionYear": 2020,
			"ProviderIds":    map[string]any{"Tmdb": "999"},
		}
		seriesItem := map[string]any{
			"Id":             "s-999",
			"Name":           "Same Title",
			"Type":           "Series",
			"ProductionYear": 2020,
			"ProviderIds":    map[string]any{"Tmdb": "999"},
		}
		if getItemKey(movieItem) == getItemKey(seriesItem) {
			t.Fatalf("movie and series with same TMDB ID must not share dedup key: %q", getItemKey(movieItem))
		}

		// 2. 同类型同 TMDB 但 IMDb 强 ID 冲突时也不得合并
		movieImdb1 := map[string]any{
			"Id":             "m-101",
			"Name":           "Shared",
			"Type":           "Movie",
			"ProductionYear": 2021,
			"ProviderIds":    map[string]any{"Tmdb": "1234", "Imdb": "tt0000001"},
		}
		movieImdb2 := map[string]any{
			"Id":             "m-102",
			"Name":           "Shared",
			"Type":           "Movie",
			"ProductionYear": 2021,
			"ProviderIds":    map[string]any{"Tmdb": "1234", "Imdb": "tt0000002"},
		}

		merged := app.mergeRoundRobinItems([]upstreamItemsResult{
			{ServerID: idA, Items: []map[string]any{movieItem, movieImdb1}},
			{ServerID: idB, Items: []map[string]any{seriesItem, movieImdb2}},
		}, app.Auth.ProxyUserID())

		if len(merged) != 4 {
			t.Fatalf("merged count = %d, want 4 (no cross-type or IMDb-conflict merge)", len(merged))
		}
	})
}

func TestDeleteUpstreamPromotesSurvivorAndPreservesWatchHistory(t *testing.T) {
	upA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "ua"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upA.Close()

	upB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "ub"}})
		case r.URL.Path == "/Users/ub/Items/movie-b":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "movie-b", "Name": "Surviving Copy", "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upB.Close()

	withTempAppConfig(t, dualUpstreamConfig(upA.URL, upB.URL), func(app *App, handler http.Handler) {
		adminToken := loginToken(t, handler, "secret")
		idA, idB := app.Upstream.Clients()[0].ID, app.Upstream.Clients()[1].ID

		// sharedVirt 主在 A，副本在 B；onlyAVirt 仅在 A
		sharedVirt := app.IDStore.GetOrCreateVirtualID("movie-a", idA)
		app.IDStore.AssociateAdditionalInstance(sharedVirt, "movie-b", idB)
		onlyAVirt := app.IDStore.GetOrCreateVirtualID("only-a", idA)

		rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users",
			map[string]any{"username": "bob", "password": "bob12345"}, adminToken)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create user failed: %d", rr.Code)
		}
		var bob struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &bob)
		bobToken := loginTokenAs(t, handler, "bob", "bob12345")

		// 为 bob 分别写入 sharedVirt 和 onlyAVirt 的本地观看进度
		if err := app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID:    bob.ID,
			VirtualItemID:  sharedVirt,
			ServerID:       idA,
			OriginalItemID: "movie-a",
			ItemType:       "Movie",
			Name:           "Surviving Copy",
			PositionTicks:  123456,
			RuntimeTicks:   500000,
		}); err != nil {
			t.Fatalf("record shared progress: %v", err)
		}
		if err := app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID:    bob.ID,
			VirtualItemID:  onlyAVirt,
			ServerID:       idA,
			OriginalItemID: "only-a",
			ItemType:       "Movie",
			Name:           "Gone Movie",
			PositionTicks:  999,
			RuntimeTicks:   5000,
		}); err != nil {
			t.Fatalf("record onlyA progress: %v", err)
		}

		// 通过管理接口删除上游 A
		rr = doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/"+idA, nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete upstream A failed: %d body=%s", rr.Code, rr.Body.String())
		}

		// sharedVirt 虚拟 ID 保持有效，主归属已提升到 B，且观看进度无损迁移到 B
		resolved := app.IDStore.ResolveVirtualID(sharedVirt)
		if resolved == nil || resolved.ServerID != idB || resolved.OriginalID != "movie-b" {
			t.Fatalf("sharedVirt not promoted to B: %+v", resolved)
		}
		prog := app.WatchStore.GetProgress(bob.ID, sharedVirt)
		if prog == nil || prog.ServerID != idB || prog.OriginalItemID != "movie-b" || prog.PositionTicks != 123456 {
			t.Fatalf("sharedVirt watch progress lost or not migrated: %+v", prog)
		}
		// onlyAVirt 及其观看进度应已被清理
		if app.IDStore.ResolveVirtualID(onlyAVirt) != nil {
			t.Fatalf("onlyAVirt should be deleted")
		}
		if app.WatchStore.GetProgress(bob.ID, onlyAVirt) != nil {
			t.Fatalf("onlyAVirt watch progress should be deleted")
		}

		// bob 仍可通过原 sharedVirt 访问幸存副本 B
		rr = doAuthJSON(t, handler, http.MethodGet, "/Items/"+sharedVirt, nil, bobToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET promoted item status = %d body=%s", rr.Code, rr.Body.String())
		}
	})
}

func TestDisplayPreferencesSaveMergePartialAndPersistence(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "ua"}})
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		adminToken := loginToken(t, handler, "secret")

		rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users",
			map[string]any{"username": "carol", "password": "carol12345"}, adminToken)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create user failed: %d", rr.Code)
		}
		carolToken := loginTokenAs(t, handler, "carol", "carol12345")

		// 1. 首次读取返回默认布局
		rr = doAuthJSON(t, handler, http.MethodGet, "/DisplayPreferences/usersettings?client=emby", nil, carolToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET default DisplayPreferences status = %d", rr.Code)
		}
		var initial map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &initial)
		if initial["SortBy"] != "SortName" {
			t.Fatalf("unexpected default SortBy = %v", initial["SortBy"])
		}

		// 2. 全量保存偏好（支持小写兼容路由）
		rr = doAuthJSON(t, handler, http.MethodPost, "/displaypreferences/usersettings?client=Emby", map[string]any{
			"SortBy":    "DateCreated",
			"SortOrder": "Descending",
			"CustomPrefs": map[string]any{
				"homesection0": "smalllibrarytiles",
				"homesection1": "resume",
			},
		}, carolToken)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("POST DisplayPreferences status = %d body=%s", rr.Code, rr.Body.String())
		}

		// 3. Partial 增量合并（更新一个键，nil 删除另一个键）
		rr = doAuthJSON(t, handler, http.MethodPost, "/DisplayPreferences/usersettings/Partial?client=emby", map[string]any{
			"CustomPrefs": map[string]any{
				"homesection1": nil,
				"homesection2": "latestmedia",
			},
		}, carolToken)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("POST Partial status = %d body=%s", rr.Code, rr.Body.String())
		}

		// 4. 读回验证合并结果，并确认不同客户端隔离
		rr = doAuthJSON(t, handler, http.MethodGet, "/DisplayPreferences/usersettings?client=emby", nil, carolToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET saved DisplayPreferences status = %d", rr.Code)
		}
		var saved map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &saved)
		custom, _ := saved["CustomPrefs"].(map[string]any)
		if saved["SortBy"] != "DateCreated" || custom["homesection0"] != "smalllibrarytiles" || custom["homesection2"] != "latestmedia" {
			t.Fatalf("unexpected saved DisplayPreferences: %#v", saved)
		}
		if _, exists := custom["homesection1"]; exists {
			t.Fatalf("homesection1 should be deleted by Partial nil value")
		}

		rrOtherClient := doAuthJSON(t, handler, http.MethodGet, "/DisplayPreferences/usersettings?client=Infuse", nil, carolToken)
		var other map[string]any
		_ = json.Unmarshal(rrOtherClient.Body.Bytes(), &other)
		if other["SortBy"] != "SortName" {
			t.Fatalf("other client should remain default, got %#v", other)
		}

		// 5. 模拟重启：基于同一 SQLite 句柄新建 DisplayPreferencesStore 验证持久性
		reopened, err := NewDisplayPreferencesStore(app.IDStore.DB(), nil)
		if err != nil {
			t.Fatalf("reopen DisplayPreferencesStore: %v", err)
		}
		app.DisplayPrefs = reopened
		rrAfter := doAuthJSON(t, handler, http.MethodGet, "/DisplayPreferences/usersettings?client=emby", nil, carolToken)
		var after map[string]any
		_ = json.Unmarshal(rrAfter.Body.Bytes(), &after)
		if after["SortBy"] != "DateCreated" {
			t.Fatalf("DisplayPreferences did not persist across reopen: %#v", after)
		}
	})
}
