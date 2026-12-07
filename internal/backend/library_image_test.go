package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestShowsSeasonsMergeAndPreserveAdditionalInstances(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Shows/series-a/Seasons":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{
				{"Id": "season-a1", "IndexNumber": 1, "Name": "Season 1A"},
				{"Id": "season-a2", "IndexNumber": 2, "Name": "Season 2A"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Shows/series-b/Seasons":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{
				{"Id": "season-b1", "IndexNumber": 1, "Name": "Season 1B"},
				{"Id": "season-b3", "IndexNumber": 3, "Name": "Season 3B"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	config := fmt.Sprintf("server:\n  port: 8096\n  name: \"Test Server\"\n  id: \"server-1\"\n\nadmin:\n  username: \"admin\"\n  password: \"secret\"\n\nplayback:\n  mode: \"proxy\"\n\ntimeouts:\n  api: 30000\n  global: 15000\n  login: 10000\n  healthCheck: 10000\n  healthInterval: 60000\n\nproxies: []\nupstream:\n  - name: \"A\"\n    url: %q\n    username: \"u1\"\n    password: \"p1\"\n  - name: \"B\"\n    url: %q\n    username: \"u2\"\n    password: \"p2\"\n", primary.URL, secondary.URL)

	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualSeries := app.IDStore.GetOrCreateVirtualID("series-a", app.Upstream.Clients()[0].ID)
		app.IDStore.AssociateAdditionalInstance(virtualSeries, "series-b", app.Upstream.Clients()[1].ID)

		rr := doJSONRequest(t, handler, http.MethodGet, "/Shows/"+virtualSeries+"/Seasons", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("seasons status = %d, body=%s", rr.Code, rr.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal seasons: %v", err)
		}
		items, _ := payload["Items"].([]any)
		if len(items) != 3 {
			t.Fatalf("season count = %d, want 3 payload=%#v", len(items), payload)
		}
		season1 := items[0].(map[string]any)
		season1ID, _ := season1["Id"].(string)
		if season1ID == "" || season1ID == "season-a1" {
			t.Fatalf("expected virtual season id, got %#v", season1)
		}
		resolved := app.IDStore.ResolveVirtualID(season1ID)
		if resolved == nil || len(resolved.OtherInstances) != 1 || resolved.OtherInstances[0].OriginalID != "season-b1" {
			t.Fatalf("season additional instances not preserved: %#v", resolved)
		}
	})
}

func TestShowsEpisodesTranslateSeasonIDAndDeduplicate(t *testing.T) {
	var primarySeasonID atomic.Value
	var secondarySeasonID atomic.Value

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Shows/series-a/Episodes":
			primarySeasonID.Store(r.URL.Query().Get("SeasonId"))
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{
				{"Id": "ep-a1", "SeriesId": "series-a", "ParentId": "season-a1", "ParentIndexNumber": 1, "IndexNumber": 1, "Source": "primary"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Shows/series-b/Episodes":
			secondarySeasonID.Store(r.URL.Query().Get("SeasonId"))
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []map[string]any{
				{"Id": "ep-b1", "SeriesId": "series-b", "ParentId": "season-b1", "ParentIndexNumber": 1, "IndexNumber": 1, "Source": "secondary-dup"},
				{"Id": "ep-b2", "SeriesId": "series-b", "ParentId": "season-b1", "ParentIndexNumber": 1, "IndexNumber": 2, "Source": "secondary-unique"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	config := fmt.Sprintf("server:\n  port: 8096\n  name: \"Test Server\"\n  id: \"server-1\"\n\nadmin:\n  username: \"admin\"\n  password: \"secret\"\n\nplayback:\n  mode: \"proxy\"\n\ntimeouts:\n  api: 30000\n  global: 15000\n  login: 10000\n  healthCheck: 10000\n  healthInterval: 60000\n\nproxies: []\nupstream:\n  - name: \"A\"\n    url: %q\n    username: \"u1\"\n    password: \"p1\"\n  - name: \"B\"\n    url: %q\n    username: \"u2\"\n    password: \"p2\"\n", primary.URL, secondary.URL)

	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualSeries := app.IDStore.GetOrCreateVirtualID("series-a", app.Upstream.Clients()[0].ID)
		app.IDStore.AssociateAdditionalInstance(virtualSeries, "series-b", app.Upstream.Clients()[1].ID)
		virtualSeason := app.IDStore.GetOrCreateVirtualID("season-a1", app.Upstream.Clients()[0].ID)
		app.IDStore.AssociateAdditionalInstance(virtualSeason, "season-b1", app.Upstream.Clients()[1].ID)

		rr := doJSONRequest(t, handler, http.MethodGet, "/Shows/"+virtualSeries+"/Episodes?SeasonId="+virtualSeason, nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("episodes status = %d, body=%s", rr.Code, rr.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal episodes: %v", err)
		}
		items, _ := payload["Items"].([]any)
		if len(items) != 2 {
			t.Fatalf("episode count = %d, want 2 payload=%#v", len(items), payload)
		}
		if got, _ := primarySeasonID.Load().(string); got != "season-a1" {
			t.Fatalf("primary season translation = %q, want season-a1", got)
		}
		if got, _ := secondarySeasonID.Load().(string); got != "season-b1" {
			t.Fatalf("secondary season translation = %q, want season-b1", got)
		}
		first := items[0].(map[string]any)
		firstID, _ := first["Id"].(string)
		resolved := app.IDStore.ResolveVirtualID(firstID)
		if resolved == nil || len(resolved.OtherInstances) != 1 || resolved.OtherInstances[0].OriginalID != "ep-b1" {
			t.Fatalf("episode duplicate association missing: %#v", resolved)
		}
	})
}

func TestSearchHintsAggregatesAndRewritesIDs(t *testing.T) {
	var primaryUserID atomic.Value
	var secondaryUserID atomic.Value

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Search/Hints":
			primaryUserID.Store(r.URL.Query().Get("UserId"))
			_ = json.NewEncoder(w).Encode(map[string]any{"SearchHints": []map[string]any{{"Id": "series-a", "Name": "Hint A"}}, "TotalRecordCount": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Search/Hints":
			secondaryUserID.Store(r.URL.Query().Get("UserId"))
			_ = json.NewEncoder(w).Encode(map[string]any{"SearchHints": []map[string]any{{"Id": "series-b", "Name": "Hint B"}}, "TotalRecordCount": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	config := fmt.Sprintf("server:\n  port: 8096\n  name: \"Test Server\"\n  id: \"server-1\"\n\nadmin:\n  username: \"admin\"\n  password: \"secret\"\n\nplayback:\n  mode: \"proxy\"\n\ntimeouts:\n  api: 30000\n  global: 15000\n  login: 10000\n  healthCheck: 10000\n  healthInterval: 60000\n\nproxies: []\nupstream:\n  - name: \"A\"\n    url: %q\n    username: \"u1\"\n    password: \"p1\"\n  - name: \"B\"\n    url: %q\n    username: \"u2\"\n    password: \"p2\"\n", primary.URL, secondary.URL)

	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodGet, "/Search/Hints?SearchTerm=ruri", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("search hints status = %d, body=%s", rr.Code, rr.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal search hints: %v", err)
		}
		hints, _ := payload["SearchHints"].([]any)
		if len(hints) != 2 {
			t.Fatalf("hint count = %d, want 2 payload=%#v", len(hints), payload)
		}
		if payload["TotalRecordCount"].(float64) != 2 {
			t.Fatalf("unexpected total count: %#v", payload)
		}
		first := hints[0].(map[string]any)
		if id, _ := first["Id"].(string); id == "series-a" || id == "series-b" || id == "" {
			t.Fatalf("expected rewritten search hint id, got %#v", first)
		}
		if got, _ := primaryUserID.Load().(string); got != "user-a" {
			t.Fatalf("primary UserId query = %q, want user-a", got)
		}
		if got, _ := secondaryUserID.Load().(string); got != "user-b" {
			t.Fatalf("secondary UserId query = %q, want user-b", got)
		}
	})
}

func TestImageProxyStreamsBytesAndSupportsEmbyPrefix(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-a/Images/Primary/0":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("jpeg-bytes"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	config := fmt.Sprintf("server:\n  port: 8096\n  name: \"Test Server\"\n  id: \"server-1\"\n\nadmin:\n  username: \"admin\"\n  password: \"secret\"\n\nplayback:\n  mode: \"proxy\"\n\ntimeouts:\n  api: 30000\n  global: 15000\n  login: 10000\n  healthCheck: 10000\n  healthInterval: 60000\n\nproxies: []\nupstream:\n  - name: \"A\"\n    url: %q\n    username: \"u1\"\n    password: \"p1\"\n", upstream.URL)

	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)

		req := httptest.NewRequest(http.MethodGet, "/emby/Items/"+virtualItem+"/Images/Primary/0?api_key="+token, nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("image status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Cache-Control"); !strings.Contains(got, "max-age=86400") {
			t.Fatalf("unexpected cache-control: %q", got)
		}
		if got := rr.Header().Get("Content-Type"); got != "image/jpeg" {
			t.Fatalf("unexpected image content type: %q", got)
		}
		if rr.Body.String() != "jpeg-bytes" {
			t.Fatalf("unexpected image body: %q", rr.Body.String())
		}
	})
}

// TestImageProxyFollowsRedirectUnderDirectRedirect pins the poster fix for
// 123-style upstreams: with directRedirect on, the stream path stops at
// redirects so the playback handler can classify each hop — but an image
// forwarded as a Location-less 302 is just a broken poster. The image handler
// must follow the hops itself.
func TestImageProxyFollowsRedirectUnderDirectRedirect(t *testing.T) {
	var cdnURL string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-a/Images/Primary":
			http.Redirect(w, r, cdnURL+"/img.jpg", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/img.jpg" {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("cdn-jpeg-bytes"))
			return
		}
		http.NotFound(w, r)
	}))
	defer cdn.Close()
	cdnURL = cdn.URL

	config := fmt.Sprintf("server:\n  port: 8096\n  name: \"Test Server\"\n  id: \"server-1\"\n\nadmin:\n  username: \"admin\"\n  password: \"secret\"\n\nplayback:\n  mode: \"proxy\"\n\ntimeouts:\n  api: 30000\n  global: 15000\n  login: 10000\n  healthCheck: 10000\n  healthInterval: 60000\n\nproxies: []\nupstream:\n  - name: \"A\"\n    url: %q\n    username: \"u1\"\n    password: \"p1\"\n    directRedirect: true\n", upstream.URL)

	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)

		req := httptest.NewRequest(http.MethodGet, "/emby/Items/"+virtualItem+"/Images/Primary?api_key="+token, nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("image status = %d, want 200 after following the redirect; body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Content-Type"); got != "image/jpeg" {
			t.Fatalf("unexpected image content type: %q", got)
		}
		if rr.Body.String() != "cdn-jpeg-bytes" {
			t.Fatalf("unexpected image body: %q", rr.Body.String())
		}
	})
}

func TestImageProxyRoutesByRecordedTagAcrossMergedInstances(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/user-a/Items/Latest":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "item-a", "Name": "无可替代", "ImageTags": map[string]any{"Primary": "tag-a"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-a/Images/Primary":
			hitsA.Add(1)
			if r.URL.Query().Get("tag") != "tag-a" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("poster-from-a"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/user-b/Items/Latest":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "item-b", "Name": "无可替代", "ImageTags": map[string]any{"Primary": "tag-b"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-b/Images/Primary":
			hitsB.Add(1)
			if r.URL.Query().Get("tag") != "tag-b" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("poster-from-b"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvB.Close()

	withTempAppConfig(t, dualUpstreamConfig(srvA.URL, srvB.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		serverA := app.Upstream.Clients()[0].ID
		serverB := app.Upstream.Clients()[1].ID
		virtualID := app.IDStore.GetOrCreateVirtualID("item-a", serverA)
		app.IDStore.AssociateAdditionalInstance(virtualID, "item-b", serverB)

		// 触发一次跨服 Latest 查询，让响应重写自动记住 tag-a -> A 与 tag-b -> B
		latestRR := doJSONRequest(t, handler, http.MethodGet, "/Users/"+app.Auth.ProxyUserID()+"/Items/Latest", nil, token)
		if latestRR.Code != http.StatusOK {
			t.Fatalf("latest status = %d, body=%s", latestRR.Code, latestRR.Body.String())
		}

		// 带 tag-b 请求同一个虚拟 ID 时，应精准路由到 B，不打扰主实例 A
		reqB := httptest.NewRequest(http.MethodGet, "/emby/Items/"+virtualID+"/Images/Primary?tag=tag-b&api_key="+token, nil)
		rrB := httptest.NewRecorder()
		handler.ServeHTTP(rrB, reqB)
		if rrB.Code != http.StatusOK || rrB.Body.String() != "poster-from-b" {
			t.Fatalf("image tag-b: status=%d body=%q", rrB.Code, rrB.Body.String())
		}
		if hitsA.Load() != 0 || hitsB.Load() != 1 {
			t.Fatalf("after tag-b: hitsA=%d hitsB=%d, want 0/1", hitsA.Load(), hitsB.Load())
		}

		// 带 tag-a 请求时，应精准路由到 A，不请求 B
		reqA := httptest.NewRequest(http.MethodGet, "/emby/Items/"+virtualID+"/Images/Primary?tag=tag-a&api_key="+token, nil)
		rrA := httptest.NewRecorder()
		handler.ServeHTTP(rrA, reqA)
		if rrA.Code != http.StatusOK || rrA.Body.String() != "poster-from-a" {
			t.Fatalf("image tag-a: status=%d body=%q", rrA.Code, rrA.Body.String())
		}
		if hitsA.Load() != 1 || hitsB.Load() != 1 {
			t.Fatalf("after tag-a: hitsA=%d hitsB=%d, want 1/1", hitsA.Load(), hitsB.Load())
		}
	})
}

func TestImageProxyFallbackToOtherInstance(t *testing.T) {
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-a/Images/Primary":
			// 主实例缺封面
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-b/Images/Primary":
			if r.URL.Query().Get("tag") != "valid-tag" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("fallback-b-valid-tag"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvB.Close()

	withTempAppConfig(t, dualUpstreamConfig(srvA.URL, srvB.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualID := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)
		app.IDStore.AssociateAdditionalInstance(virtualID, "item-b", app.Upstream.Clients()[1].ID)

		// 未命中 tag 内存表时，主实例 A 返回 404，顺次从备用实例 B 成功拿到封面
		req := httptest.NewRequest(http.MethodGet, "/emby/Items/"+virtualID+"/Images/Primary?tag=valid-tag&api_key="+token, nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK || rr.Body.String() != "fallback-b-valid-tag" {
			t.Fatalf("fallback with tag: status=%d body=%q", rr.Code, rr.Body.String())
		}
	})
}

func TestImageProxyDoesNotCacheErrorResponses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-ok/Images/Primary":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("ok-img"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		okID := app.IDStore.GetOrCreateVirtualID("item-ok", app.Upstream.Clients()[0].ID)
		missingID := app.IDStore.GetOrCreateVirtualID("item-missing", app.Upstream.Clients()[0].ID)

		rrMissing := doJSONRequest(t, handler, http.MethodGet, "/Items/"+missingID+"/Images/Primary", nil, token)
		if rrMissing.Code != http.StatusNotFound {
			t.Fatalf("missing image status = %d, want 404", rrMissing.Code)
		}
		if got := rrMissing.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("404 Cache-Control = %q, want no-store", got)
		}

		rrOK := doJSONRequest(t, handler, http.MethodGet, "/Items/"+okID+"/Images/Primary", nil, token)
		if rrOK.Code != http.StatusOK {
			t.Fatalf("ok image status = %d, want 200", rrOK.Code)
		}
		if got := rrOK.Header().Get("Cache-Control"); !strings.Contains(got, "max-age=86400") {
			t.Fatalf("200 Cache-Control = %q, want max-age=86400", got)
		}
	})
}

func TestImageProxyFallbackRespectsAllowedServers(t *testing.T) {
	var hitsB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-a/Images/Primary":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-b/Images/Primary":
			hitsB.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("secret-b-img"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvB.Close()

	withTempAppConfig(t, dualUpstreamConfig(srvA.URL, srvB.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		serverA := app.Upstream.Clients()[0].ID
		serverB := app.Upstream.Clients()[1].ID

		rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users",
			map[string]any{"username": "bob", "password": "bob12345", "allowedServers": []string{serverA}}, adminToken)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create user: status=%d body=%s", rr.Code, rr.Body.String())
		}
		userToken := loginTokenAs(t, handler, "bob", "bob12345")

		virtualID := app.IDStore.GetOrCreateVirtualID("item-a", serverA)
		app.IDStore.AssociateAdditionalInstance(virtualID, "item-b", serverB)
		app.IDStore.RecordImageTag(virtualID, "tag-b", serverB)

		// 即便请求携带了 B 下发的 tag-b，受限用户 bob 也绝对不能访问无权服务器 B
		rrImg := doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualID+"/Images/Primary?tag=tag-b", nil, userToken)
		if rrImg.Code != http.StatusNotFound {
			t.Fatalf("restricted user image status = %d, want 404 from A only", rrImg.Code)
		}
		if hitsB.Load() != 0 {
			t.Fatalf("forbidden server B received %d request(s), want 0", hitsB.Load())
		}
	})
}

func TestIDStoreImageTagRoutesEvictionAndServerRemoval(t *testing.T) {
	store, err := NewIDStore(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewIDStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.RecordImageTag("v1", "t1", "srv-a")
	store.RecordImageTag("v1", "t2", "srv-b")

	if got, ok := store.LookupImageTagServer("v1", "t1"); !ok || got != "srv-a" {
		t.Fatalf("Lookup(v1, t1) = (%q, %v), want (srv-a, true)", got, ok)
	}
	if got, ok := store.LookupImageTagServer("v1", "t2"); !ok || got != "srv-b" {
		t.Fatalf("Lookup(v1, t2) = (%q, %v), want (srv-b, true)", got, ok)
	}

	if err := store.RemoveByServerID("srv-a"); err != nil {
		t.Fatalf("RemoveByServerID: %v", err)
	}
	if _, ok := store.LookupImageTagServer("v1", "t1"); ok {
		t.Fatalf("expected (v1, t1) removed when srv-a was deleted")
	}
	if got, ok := store.LookupImageTagServer("v1", "t2"); !ok || got != "srv-b" {
		t.Fatalf("Lookup(v1, t2) after removing srv-a = (%q, %v), want (srv-b, true)", got, ok)
	}
}

func TestAggregateUpstreamsPreservesTaskOrder(t *testing.T) {
	app := &App{}
	tasks := []upstreamTask{
		{
			index: 0,
			fn: func(ctx context.Context) upstreamItemsResult {
				time.Sleep(40 * time.Millisecond)
				return upstreamItemsResult{ServerID: "srv-first", Items: []map[string]any{{"Id": "a"}}}
			},
		},
		{
			index: 1,
			fn: func(ctx context.Context) upstreamItemsResult {
				return upstreamItemsResult{ServerID: "srv-second", Items: []map[string]any{{"Id": "b"}}}
			},
		},
	}

	got := app.aggregateUpstreams(context.Background(), aggregationConfig{globalTimeout: 2 * time.Second}, tasks)
	if len(got) != 2 {
		t.Fatalf("result count = %d, want 2", len(got))
	}
	if got[0].ServerID != "srv-first" || got[1].ServerID != "srv-second" {
		t.Fatalf("unexpected order: %q then %q, want srv-first then srv-second", got[0].ServerID, got[1].ServerID)
	}
}
