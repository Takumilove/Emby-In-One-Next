package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

type indexedItem struct {
	Item     map[string]any
	ServerID string
	SortA    int
	SortB    int
}

func (a *App) registerLibraryAndImageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /Library/VirtualFolders", a.withContext(a.requireAuth(a.handleLibraryVirtualFolders)))
	mux.HandleFunc("GET /Library/SelectableRemoteLibraries", a.withContext(a.requireAuth(a.handleLibrarySelectableRemoteLibraries)))
	mux.HandleFunc("GET /Library/MediaFolders", a.withContext(a.requireAuth(a.handleLibraryMediaFolders)))
	for _, endpoint := range []string{"Genres", "MusicGenres", "Studios", "Persons", "Artists", "Artists/AlbumArtists"} {
		current := endpoint
		mux.HandleFunc("GET /"+current, a.withContext(a.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			a.handleLibraryTaxonomy(w, r, current)
		})))
		// 兼容带 userId 前缀的媒体分类请求
		mux.HandleFunc("GET /Users/{userId}/"+current, a.withContext(a.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			a.handleLibraryTaxonomy(w, r, current)
		})))
	}
	mux.HandleFunc("GET /Shows/{seriesId}/Seasons", a.withContext(a.requireAuth(a.handleShowsSeasons)))
	mux.HandleFunc("GET /Users/{userId}/Shows/{seriesId}/Seasons", a.withContext(a.requireAuth(a.handleShowsSeasons))) // 兼容带 userId 的季度列表
	mux.HandleFunc("GET /Shows/{seriesId}/Episodes", a.withContext(a.requireAuth(a.handleShowsEpisodes)))
	mux.HandleFunc("GET /Users/{userId}/Shows/{seriesId}/Episodes", a.withContext(a.requireAuth(a.handleShowsEpisodes))) // 兼容带 userId 的单集列表（跨服去重与进度覆盖）
	mux.HandleFunc("GET /Search/Hints", a.withContext(a.requireAuth(a.handleSearchHints)))
	mux.HandleFunc("GET /Users/{userId}/Search/Hints", a.withContext(a.requireAuth(a.handleSearchHints))) // 兼容带 userId 的搜索联想提示
	mux.HandleFunc("GET /Items/{itemId}/Images/{imageType}", a.withContext(a.handleItemImage))
	mux.HandleFunc("GET /Items/{itemId}/Images/{imageType}/{imageIndex}", a.withContext(a.handleItemImage))
	mux.HandleFunc("GET /Users/{userId}/Images/{imageType}", a.withContext(a.handleUserImageNotFound))
	mux.HandleFunc("GET /Users/{userId}/Images/{imageType}/{imageIndex}", a.withContext(a.handleUserImageNotFound))
}

func (a *App) handleLibraryVirtualFolders(w http.ResponseWriter, r *http.Request) {
	a.handleLibraryNamedArray(w, r, "/Library/VirtualFolders")
}

func (a *App) handleLibrarySelectableRemoteLibraries(w http.ResponseWriter, r *http.Request) {
	a.handleLibraryNamedArray(w, r, "/Library/SelectableRemoteLibraries")
}

func (a *App) handleLibraryNamedArray(w http.ResponseWriter, r *http.Request, upstreamPath string) {
	reqCtx := requestContextFrom(r.Context())
	onlineClients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	multiSource := len(onlineClients) > 1
	hidden := a.hiddenLibrariesFor(reqCtx)

	groups := fanOutClients(onlineClients, func(c *UpstreamClient) []map[string]any {
		payload, err := c.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, upstreamPath, cloneValues(r.URL.Query()), nil)
		if err != nil {
			return nil
		}
		items := asItems(payload)
		items = filterHiddenLibraryItems(items, c.ID, hidden)
		for _, item := range items {
			rewriteResponseIDs(item, c.ID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
			if multiSource {
				if name, _ := item["Name"].(string); name != "" {
					item["Name"] = name + " (" + c.Name + ")"
				}
			}
		}
		return items
	})
	writeJSON(w, http.StatusOK, flattenItems(groups))
}

func (a *App) handleLibraryMediaFolders(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	hidden := a.hiddenLibrariesFor(reqCtx)

	groups := fanOutClients(clients, func(c *UpstreamClient) []map[string]any {
		payload, err := c.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Library/MediaFolders", cloneValues(r.URL.Query()), nil)
		if err != nil {
			return nil
		}
		items := asItems(payload)
		items = filterHiddenLibraryItems(items, c.ID, hidden)
		for _, item := range items {
			rewriteResponseIDs(item, c.ID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		}
		return items
	})
	results := flattenItems(groups)
	writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(results), "TotalRecordCount": len(results), "StartIndex": 0})
}

func (a *App) handleLibraryTaxonomy(w http.ResponseWriter, r *http.Request, endpoint string) {
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()

	groups := fanOutClients(clients, func(c *UpstreamClient) []map[string]any {
		query := cloneValues(r.URL.Query())
		query.Set("UserId", c.clientUserID())
		if hasBatchIDQuery(query) {
			translated, ok := translateBatchIDQueryForServer(query, c.ID, a.IDStore)
			if !ok {
				return nil
			}
			query = translated
		}
		payload, err := c.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/"+endpoint, query, nil)
		if err != nil {
			return nil
		}
		items := asItems(payload)
		for _, item := range items {
			rewriteResponseIDs(item, c.ID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		}
		return items
	})
	results := flattenItems(groups)
	writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(results), "TotalRecordCount": len(results), "StartIndex": 0})
}
func (a *App) handleShowsSeasons(w http.ResponseWriter, r *http.Request) {
	resolved := a.resolveRouteID(r.PathValue("seriesId"))
	if resolved == nil {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	instances := a.collectAllowedInstances(requestContextFrom(r.Context()), resolved)
	cfg := a.ConfigStore.Snapshot()
	merged := map[int]*indexedItem{}
	unknown := []indexedItem{}
	for _, inst := range instances {
		query := cloneValues(r.URL.Query())
		query.Set("UserId", inst.Client.clientUserID())
		payload, err := inst.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Shows/"+inst.OriginalID+"/Seasons", query, nil)
		if err != nil {
			continue
		}
		for _, item := range asItems(payload) {
			season := deepCloneMap(item)
			idx, ok := numericInt(season["IndexNumber"])
			if !ok {
				originalID, _ := season["Id"].(string)
				season["_originalId"] = originalID
				if originalID != "" {
					season["Id"] = a.IDStore.GetOrCreateVirtualID(originalID, inst.ServerID)
				}
				unknown = append(unknown, indexedItem{Item: season, ServerID: inst.ServerID})
				continue
			}
			if existing, found := merged[idx]; found {
				virtualID, _ := existing.Item["Id"].(string)
				if virtualID == "" {
					if originalID, _ := existing.Item["_originalId"].(string); originalID != "" {
						virtualID = a.IDStore.GetOrCreateVirtualID(originalID, existing.ServerID)
					}
				}
				if originalID, _ := season["Id"].(string); virtualID != "" && originalID != "" {
					a.IDStore.AssociateAdditionalInstance(virtualID, originalID, inst.ServerID)
				}
				// Check if candidate has better metadata; if so, replace
				if isBetterMetadata(existing.Item, existing.ServerID, season, inst.ServerID, cfg) {
					season["_originalId"], _ = season["Id"].(string)
					season["Id"] = virtualID
					existing.Item = season
					existing.ServerID = inst.ServerID
				}
				continue
			}
			originalID, _ := season["Id"].(string)
			season["_originalId"] = originalID
			season["Id"] = a.IDStore.GetOrCreateVirtualID(originalID, inst.ServerID)
			merged[idx] = &indexedItem{Item: season, ServerID: inst.ServerID, SortA: idx}
		}
	}
	keys := make([]int, 0, len(merged))
	for idx := range merged {
		keys = append(keys, idx)
	}
	sort.Ints(keys)
	items := make([]map[string]any, 0, len(keys)+len(unknown))
	for _, idx := range keys {
		item := merged[idx].Item
		preservedID, _ := item["Id"].(string)
		delete(item, "_originalId")
		delete(item, "Id")
		rewriteResponseIDs(item, merged[idx].ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		item["Id"] = preservedID
		items = append(items, item)
	}
	for _, entry := range unknown {
		preservedID, _ := entry.Item["Id"].(string)
		delete(entry.Item, "_originalId")
		delete(entry.Item, "Id")
		rewriteResponseIDs(entry.Item, entry.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		entry.Item["Id"] = preservedID
		items = append(items, entry.Item)
	}
	// Seasons and episodes carry per-user UserData: for a regular user the local
	// record wins over the shared upstream account's state.
	a.overlayLocalUserDataItems(r, items)
	writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(items), "TotalRecordCount": len(items), "StartIndex": 0})
}

func (a *App) handleShowsEpisodes(w http.ResponseWriter, r *http.Request) {
	resolved := a.resolveRouteID(r.PathValue("seriesId"))
	if resolved == nil {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	instances := a.collectAllowedInstances(requestContextFrom(r.Context()), resolved)
	cfg := a.ConfigStore.Snapshot()
	merged := map[string]*indexedItem{}
	var unkeyed []indexedItem
	for _, inst := range instances {
		query := cloneValues(r.URL.Query())
		query.Set("UserId", inst.Client.clientUserID())
		if seasonID := query.Get("SeasonId"); seasonID != "" {
			if resolvedSeason := a.IDStore.ResolveVirtualID(seasonID); resolvedSeason != nil {
				mapped := ""
				if resolvedSeason.ServerID == inst.ServerID {
					mapped = resolvedSeason.OriginalID
				} else {
					for _, other := range resolvedSeason.OtherInstances {
						if other.ServerID == inst.ServerID {
							mapped = other.OriginalID
							break
						}
					}
				}
				if mapped != "" {
					query.Set("SeasonId", mapped)
				} else {
					continue
				}
			}
		}
		payload, err := inst.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Shows/"+inst.OriginalID+"/Episodes", query, nil)
		if err != nil {
			continue
		}
		for _, item := range asItems(payload) {
			episode := deepCloneMap(item)
			seasonNum, okSeason := numericInt(episode["ParentIndexNumber"])
			episodeNum, okEpisode := numericInt(episode["IndexNumber"])
			if !okSeason || !okEpisode {
				originalID, _ := episode["Id"].(string)
				episode["_originalId"] = originalID
				episode["Id"] = a.IDStore.GetOrCreateVirtualID(originalID, inst.ServerID)
				unkeyed = append(unkeyed, indexedItem{Item: episode, ServerID: inst.ServerID})
				continue
			}
			key := strconv.Itoa(seasonNum) + ":" + strconv.Itoa(episodeNum)
			if existing, found := merged[key]; found {
				virtualID, _ := existing.Item["Id"].(string)
				if virtualID == "" {
					if originalID, _ := existing.Item["_originalId"].(string); originalID != "" {
						virtualID = a.IDStore.GetOrCreateVirtualID(originalID, existing.ServerID)
					}
				}
				if originalID, _ := episode["Id"].(string); virtualID != "" && originalID != "" {
					a.IDStore.AssociateAdditionalInstance(virtualID, originalID, inst.ServerID)
				}
				// Check if candidate has better metadata; if so, replace
				if isBetterMetadata(existing.Item, existing.ServerID, episode, inst.ServerID, cfg) {
					episode["_originalId"], _ = episode["Id"].(string)
					episode["Id"] = virtualID
					existing.Item = episode
					existing.ServerID = inst.ServerID
				}
				continue
			}
			originalID, _ := episode["Id"].(string)
			episode["_originalId"] = originalID
			episode["Id"] = a.IDStore.GetOrCreateVirtualID(originalID, inst.ServerID)
			merged[key] = &indexedItem{Item: episode, ServerID: inst.ServerID, SortA: seasonNum, SortB: episodeNum}
		}
	}
	entries := make([]indexedItem, 0, len(merged))
	for _, entry := range merged {
		entries = append(entries, *entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].SortA != entries[j].SortA {
			return entries[i].SortA < entries[j].SortA
		}
		return entries[i].SortB < entries[j].SortB
	})
	items := make([]map[string]any, 0, len(entries)+len(unkeyed))
	for _, entry := range entries {
		preservedID, _ := entry.Item["Id"].(string)
		delete(entry.Item, "_originalId")
		delete(entry.Item, "Id")
		rewriteResponseIDs(entry.Item, entry.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		entry.Item["Id"] = preservedID
		items = append(items, entry.Item)
	}
	for _, entry := range unkeyed {
		preservedID, _ := entry.Item["Id"].(string)
		delete(entry.Item, "_originalId")
		delete(entry.Item, "Id")
		rewriteResponseIDs(entry.Item, entry.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		entry.Item["Id"] = preservedID
		items = append(items, entry.Item)
	}
	// Seasons and episodes carry per-user UserData: for a regular user the local
	// record wins over the shared upstream account's state.
	a.overlayLocalUserDataItems(r, items)
	writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(items), "TotalRecordCount": len(items), "StartIndex": 0})
}

func (a *App) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)

	// A failed client returns nil so its group is simply absent from the merge.
	perClient := fanOutClients(clients, func(c *UpstreamClient) *upstreamItemsResult {
		query := cloneValues(r.URL.Query())
		query.Set("UserId", c.clientUserID())
		payload, err := c.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Search/Hints", query, nil)
		if err != nil {
			return nil
		}
		block, ok := payload.(map[string]any)
		if !ok {
			return nil
		}
		items := asItems(map[string]any{"Items": block["SearchHints"]})
		if len(items) == 0 {
			items = asItems(payload)
		}
		return &upstreamItemsResult{ServerID: c.ID, Items: items}
	})

	collected := make([]upstreamItemsResult, 0, len(perClient))
	for _, result := range perClient {
		if result != nil {
			collected = append(collected, *result)
		}
	}
	merged := a.mergeRoundRobinItems(collected, a.clientFacingUserIDFor(r))

	a.overlayLocalUserDataItems(r, merged)
	writeJSON(w, http.StatusOK, map[string]any{
		"SearchHints":      toAnySlice(merged),
		"TotalRecordCount": len(merged),
	})
}

func (a *App) handleItemImage(w http.ResponseWriter, r *http.Request) {
	resolved := a.resolveRouteID(r.PathValue("itemId"))
	if resolved == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	// 封面地址经常不带 token 直接嵌在客户端里，只在已登录时校验服务器权限
	if reqCtx != nil && reqCtx.ProxyUser != nil && !a.isServerAllowed(reqCtx, resolved.ServerID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	imageType := r.PathValue("imageType")
	imageIndex := r.PathValue("imageIndex")
	imageQuery := cloneValues(r.URL.Query())
	imageQuery.Del("api_key")
	imageQuery.Del("ApiKey")

	instances := a.collectAllowedInstances(reqCtx, resolved)
	var lastResp *http.Response
	for idx, inst := range instances {
		imagePath := "/Items/" + inst.OriginalID + "/Images/" + imageType
		if imageIndex != "" {
			imagePath += "/" + imageIndex
		}
		queries := []url.Values{imageQuery}
		// 跨服共享 ID 时客户端带的 tag 可能是别家服的，备用服 404 时去掉 tag 再试一次
		if idx > 0 && hasTagQueryParam(imageQuery) {
			queries = append(queries, cloneValuesWithoutTag(imageQuery))
		}
		for qIdx, query := range queries {
			resp, err := a.fetchInstanceImage(r.Context(), reqCtx, inst, imagePath, query)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					if lastResp != nil {
						lastResp.Body.Close()
					}
					return
				}
				break
			}
			if resp.StatusCode < http.StatusBadRequest {
				if lastResp != nil {
					lastResp.Body.Close()
				}
				defer resp.Body.Close()
				writeImageResponse(w, resp)
				return
			}
			if qIdx+1 < len(queries) && resp.StatusCode == http.StatusNotFound {
				resp.Body.Close()
				continue
			}
			if lastResp != nil {
				lastResp.Body.Close()
			}
			lastResp = resp
			break
		}
	}

	if lastResp != nil {
		defer lastResp.Body.Close()
		writeImageResponse(w, lastResp)
		return
	}
	w.WriteHeader(http.StatusBadGateway)
}

func (a *App) fetchInstanceImage(ctx context.Context, reqCtx *RequestContext, inst seriesInstance, imagePath string, imageQuery url.Values) (*http.Response, error) {
	resp, err := inst.Client.Stream(ctx, reqCtx, a.Identity, imagePath, imageQuery)
	if err != nil {
		return nil, err
	}
	// 图片借用了 stream 通道，开启 302 直通时会在重定向处停下；
	// 但网盘服封面常 302 到图床 CDN，不能把无 Location 的 302 丢给客户端，这里跟完跳转直接中继。
	for hop := 0; isRedirectStatus(resp.StatusCode) && hop < maxStreamRedirectHops; hop++ {
		location := resp.Header.Get("Location")
		if location == "" {
			break
		}
		var base *url.URL
		if resp.Request != nil {
			base = resp.Request.URL
		}
		abs, rerr := resolveRedirectTarget(base, location)
		if rerr != nil || abs == nil {
			break
		}
		followed, ferr := inst.Client.fetchRedirectTarget(ctx, abs.String(), nil)
		if ferr != nil {
			resp.Body.Close()
			return nil, ferr
		}
		resp.Body.Close()
		resp = followed
	}
	return resp, nil
}

func writeImageResponse(w http.ResponseWriter, resp *http.Response) {
	if resp.StatusCode < http.StatusBadRequest {
		w.Header().Set("Cache-Control", "public, max-age=86400")
	}
	for _, header := range []string{"Content-Type", "Content-Length", "ETag", "Last-Modified", "Content-Range"} {
		if value := resp.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func hasTagQueryParam(values url.Values) bool {
	for key := range values {
		if strings.EqualFold(key, "tag") {
			return true
		}
	}
	return false
}

func cloneValuesWithoutTag(values url.Values) url.Values {
	cloned := cloneValues(values)
	for key := range cloned {
		if strings.EqualFold(key, "tag") {
			cloned.Del(key)
		}
	}
	return cloned
}

func (a *App) handleUserImageNotFound(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotFound)
}

func numericInt(value any) (int, bool) {
	switch typed := value.(type) {
	case float64:
		return int(typed), true
	case float32:
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		if err == nil {
			return int(parsed), true
		}
	case string:
		parsed, err := strconv.Atoi(typed)
		if err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func toAnySlice(items []map[string]any) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}
