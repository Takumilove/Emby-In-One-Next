package backend

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (a *App) handleUserItemsResume(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	// 非管理员用户：从本地 WatchStore 服务继续观看列表
	if a.WatchStore != nil && reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
		a.handleLocalResume(w, r, reqCtx)
		return
	}
	query := cloneValues(r.URL.Query())
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	if parentID != "" {
		resolved := a.resolveRouteID(parentID)
		if resolved == nil {
			writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return
		}
		if !a.requireServerAccess(w, r, resolved) {
			return
		}
		instances := a.collectAllowedInstances(requestContextFrom(r.Context()), resolved)
		originalIDs := map[string]struct{}{}
		for _, inst := range instances {
			originalIDs[inst.OriginalID] = struct{}{}
		}
		for _, inst := range instances {
			instQuery := cloneValues(query)
			instQuery.Set("ParentId", inst.OriginalID)
			instQuery.Set("UserId", inst.Client.clientUserID())
			instQuery.Del("parentId")
			instQuery.Del("parentid")
			payload, err := inst.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Users/"+inst.Client.clientUserID()+"/Items/Resume", instQuery, nil)
			if err != nil {
				continue
			}
			filtered := filterSeriesItems(asItems(payload), originalIDs)
			if len(filtered) > 0 {
				a.rewriteItems(filtered, inst.ServerID, a.clientFacingUserIDFor(r))
				writeJSON(w, http.StatusOK, map[string]any{"Items": filtered, "TotalRecordCount": len(filtered), "StartIndex": 0})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}
	results := a.fetchItemsAcrossUpstreams(r.Context(), requestContextFrom(r.Context()), "/Users/%s/Items/Resume", query, nil)
	writeJSON(w, http.StatusOK, a.mergedItemsPayload(results, a.clientFacingUserIDFor(r)))
}

// handleLocalResume 为非管理员用户从本地 WatchStore 提供继续观看列表。
// 它从上游服务器拉取媒体项元数据以构建完整响应。
func (a *App) handleLocalResume(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext) {
	query := cloneValues(r.URL.Query())
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	limit := 20
	if l, ok := queryInt(query, "Limit"); ok && l > 0 {
		limit = l
	}

	var items []WatchProgress
	var err error
	if parentID != "" {
		// 若指定了 ParentId，则精准获取属于该剧集的本地未看完单集
		all, allErr := a.WatchStore.GetResumableItems(reqCtx.ProxyUser.UserID)
		if allErr != nil {
			err = allErr
		} else {
			for _, item := range all {
				if item.SeriesVirtualID == parentID || item.SeriesOriginalID == parentID {
					items = append(items, item)
					if len(items) >= limit {
						break
					}
				}
			}
		}
	} else {
		items, err = a.WatchStore.GetResumeItems(reqCtx.ProxyUser.UserID, limit)
	}

	if err != nil || len(items) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}

	enriched := a.enrichWatchItems(r, reqCtx, items)
	writeJSON(w, http.StatusOK, map[string]any{
		"Items":            toAnySlice(enriched),
		"TotalRecordCount": len(enriched),
		"StartIndex":       0,
	})
}

const (
	resumeItemFields         = "BasicSyncInfo,CanDelete,PrimaryImageAspectRatio,Overview,DateCreated,MediaSources,Path,SortName,Studios,Taglines,Genres,CommunityRating,OfficialRating,CumulativeRunTimeTicks,RunTimeTicks,SeriesPrimaryImageTag,SeriesName,SeriesId,SeasonId,Chapters,ProviderIds"
	resumeMetaCacheTTL       = 60 * time.Second
	resumeMetaCacheMaxSize   = 2000
	resumeSingleFetchWorkers = 5
)

type resumeMetaKey struct {
	serverID   string
	originalID string
}

type resumeMetaEntry struct {
	item      map[string]any
	expiresAt time.Time
}

// resumeMetadataCache 短时缓存上游媒体项静态元数据，避免连续刷新首页反复穿透上游；
// 读写均返回深拷贝，防止后续重写虚拟 ID 或覆盖本地 UserData 时污染缓存。
type resumeMetadataCache struct {
	mu      sync.RWMutex
	entries map[resumeMetaKey]resumeMetaEntry
}

func cloneJSONMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	cloned := make(map[string]any, len(src))
	for k, v := range src {
		cloned[k] = cloneJSONValue(v)
	}
	return cloned
}

func cloneJSONValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		return cloneJSONMap(typed)
	case []any:
		cloned := make([]any, len(typed))
		for i, elem := range typed {
			cloned[i] = cloneJSONValue(elem)
		}
		return cloned
	default:
		return v
	}
}

func (c *resumeMetadataCache) get(serverID, originalID string) (map[string]any, bool) {
	if serverID == "" || originalID == "" {
		return nil, false
	}
	now := time.Now()
	c.mu.RLock()
	entry, ok := c.entries[resumeMetaKey{serverID: serverID, originalID: originalID}]
	c.mu.RUnlock()
	if !ok || now.After(entry.expiresAt) {
		return nil, false
	}
	return cloneJSONMap(entry.item), true
}

func (c *resumeMetadataCache) set(serverID, originalID string, item map[string]any) {
	if serverID == "" || originalID == "" || item == nil {
		return
	}
	copied := cloneJSONMap(item)
	now := time.Now()
	expiresAt := now.Add(resumeMetaCacheTTL)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[resumeMetaKey]resumeMetaEntry{}
	}
	key := resumeMetaKey{serverID: serverID, originalID: originalID}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= resumeMetaCacheMaxSize {
		for k, entry := range c.entries {
			if now.After(entry.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= resumeMetaCacheMaxSize {
			evict := resumeMetaCacheMaxSize / 10
			if evict <= 0 {
				evict = 1
			}
			for k := range c.entries {
				delete(c.entries, k)
				evict--
				if evict <= 0 {
					break
				}
			}
		}
	}
	c.entries[key] = resumeMetaEntry{item: copied, expiresAt: expiresAt}
}

// fetchServerWatchMetadata 从单个上游拉取缺失的继续观看条目元数据：
// 先批量查询 /Users/{userId}/Items?Ids=...，再对未命中项限流并发补拉，并写入短时缓存。
func (a *App) fetchServerWatchMetadata(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, serverID string, validIDs []string) map[string]map[string]any {
	localFetched := make(map[string]map[string]any, len(validIDs))
	q := url.Values{}
	q.Set("Ids", joinComma(validIDs))
	q.Set("Recursive", "true")
	q.Set("Fields", resumeItemFields)
	path := "/Items"
	if client.clientUserID() != "" {
		path = "/Users/" + client.clientUserID() + "/Items"
		q.Set("UserId", client.clientUserID())
	}
	payload, err := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, q, nil)
	if err != nil && path != "/Items" {
		// 回退策略：若 /Users/{userId}/Items 失败（如测试模拟环境），尝试 /Items
		fallbackQ := cloneValues(q)
		fallbackQ.Del("UserId")
		payload, err = client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, "/Items", fallbackQ, nil)
	}
	if err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("[Resume] 从上游 %s (%s) 批量拉取项目元数据失败: %v", client.Name, path, redactURLInError(err))
		}
	} else {
		for _, item := range asItems(payload) {
			if id, _ := item["Id"].(string); id != "" {
				localFetched[id] = item
				a.resumeMetaCache.set(serverID, id, item)
			}
		}
	}

	// 收集批量接口未命中的条目，使用限流并发逐项补拉
	missingIDs := make([]string, 0, len(validIDs))
	for _, origID := range validIDs {
		if _, exists := localFetched[origID]; !exists {
			missingIDs = append(missingIDs, origID)
		}
	}
	if len(missingIDs) == 0 {
		return localFetched
	}

	workers := len(missingIDs)
	if workers > resumeSingleFetchWorkers {
		workers = resumeSingleFetchWorkers
	}
	sem := make(chan struct{}, workers)
	var singleMu sync.Mutex
	var singleWG sync.WaitGroup

	for _, origID := range missingIDs {
		if ctx.Err() != nil {
			break
		}
		singleWG.Add(1)
		go func(targetID string) {
			defer singleWG.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			singlePath := "/Items/" + targetID
			singleQ := url.Values{}
			if client.clientUserID() != "" {
				singlePath = "/Users/" + client.clientUserID() + "/Items/" + targetID
				singleQ.Set("UserId", client.clientUserID())
			}
			singleQ.Set("Fields", resumeItemFields)
			singlePayload, singleErr := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, singlePath, singleQ, nil)
			if singleErr != nil {
				if a.Logger != nil {
					a.Logger.Warnf("[Resume] 从上游 %s (%s) 单项兜底拉取项目 %s 失败: %v", client.Name, singlePath, targetID, redactURLInError(singleErr))
				}
				return
			}
			if singleItem, ok := singlePayload.(map[string]any); ok {
				if id, _ := singleItem["Id"].(string); id != "" {
					a.resumeMetaCache.set(serverID, id, singleItem)
					singleMu.Lock()
					localFetched[id] = singleItem
					singleMu.Unlock()
				}
			}
		}(origID)
	}
	singleWG.Wait()
	return localFetched
}

// enrichWatchItems 为 WatchProgress 列表从上游拉取最新元数据，
// 优先命中短时元数据缓存，未命中项按服务器并发批量拉取（带限流并发单项补拉），
// 并覆盖写入本地 UserData。当记录的服务器离线时，通过 IDStore 将项目重新映射至在线备用实例。
func (a *App) enrichWatchItems(r *http.Request, reqCtx *RequestContext, items []WatchProgress) []map[string]any {
	cfg := a.ConfigStore.Snapshot()
	fetched := make(map[resumeMetaKey]map[string]any, len(items))

	// 按服务器 ID 分组待回源条目，已命中短时缓存的直接填充
	type serverGroup struct {
		originalIDs []string
		seenIDs     map[string]struct{}
	}
	groups := map[string]*serverGroup{}
	for i := range items {
		serverID, originalID, ok := a.resolveWatchItemServer(&items[i])
		if !ok {
			continue // 所在实例均离线
		}
		items[i].ServerID = serverID
		items[i].OriginalItemID = originalID
		if originalID == "" {
			continue
		}

		key := resumeMetaKey{serverID: serverID, originalID: originalID}
		if _, exists := fetched[key]; exists {
			continue
		}
		if cached, hit := a.resumeMetaCache.get(serverID, originalID); hit {
			fetched[key] = cached
			continue
		}

		g, exists := groups[serverID]
		if !exists {
			g = &serverGroup{seenIDs: map[string]struct{}{}}
			groups[serverID] = g
		}
		if _, dup := g.seenIDs[originalID]; !dup {
			g.seenIDs[originalID] = struct{}{}
			g.originalIDs = append(g.originalIDs, originalID)
		}
	}

	// 多上游并发拉取未命中缓存的元数据
	if len(groups) > 0 {
		var fetchedMu sync.Mutex
		var serverWG sync.WaitGroup
		for serverID, g := range groups {
			client := a.Upstream.ClientByID(serverID)
			if client == nil || !client.IsOnline() || len(g.originalIDs) == 0 {
				continue
			}
			serverWG.Add(1)
			go func(srvID string, c *UpstreamClient, validIDs []string) {
				defer serverWG.Done()
				localFetched := a.fetchServerWatchMetadata(r.Context(), reqCtx, c, srvID, validIDs)
				if len(localFetched) == 0 {
					return
				}
				fetchedMu.Lock()
				for origID, item := range localFetched {
					fetched[resumeMetaKey{serverID: srvID, originalID: origID}] = item
				}
				fetchedMu.Unlock()
			}(serverID, client, g.originalIDs)
		}
		serverWG.Wait()
	}

	// 保持原顺序构建最终结果并覆盖本地 UserData
	var result []map[string]any
	for _, wp := range items {
		rawItem, ok := fetched[resumeMetaKey{serverID: wp.ServerID, originalID: wp.OriginalItemID}]
		if !ok {
			continue
		}
		// 深拷贝后再改写虚拟 ID，避免跨请求或并发场景下共享嵌套 map/slice
		item := cloneJSONMap(rawItem)
		// 将上游 ID 重写为代理虚拟 ID
		rewriteResponseIDs(item, wp.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		// 确保项目上存在 RunTimeTicks 运行时长
		rt, _ := numericInt64(item["RunTimeTicks"])
		if rt <= 0 && wp.RuntimeTicks > 0 {
			rt = wp.RuntimeTicks
			item["RunTimeTicks"] = rt
		}
		// 浅拷贝并覆盖本地 UserData
		ud, _ := item["UserData"].(map[string]any)
		if ud == nil {
			ud = map[string]any{}
		} else {
			clonedUD := make(map[string]any, len(ud))
			for k, v := range ud {
				clonedUD[k] = v
			}
			ud = clonedUD
		}
		ud["PlaybackPositionTicks"] = wp.PositionTicks
		ud["Played"] = wp.Played
		ud["IsFavorite"] = wp.IsFavorite
		if rt > 0 && wp.PositionTicks > 0 {
			pct := math.Round((float64(wp.PositionTicks)/float64(rt))*10000) / 100
			if pct > 100 {
				pct = 100
			}
			ud["PlayedPercentage"] = pct
		}
		item["UserData"] = ud
		result = append(result, item)
	}
	return result
}

// resolveWatchItemServer 返回用于拉取元数据的 serverID 和 originalItemID。
// 若记录的服务器离线，会尝试通过 IDStore 查找在线备用实例。
func (a *App) resolveWatchItemServer(wp *WatchProgress) (serverID string, originalItemID string, ok bool) {
	if wp.OriginalItemID != "" {
		client := a.Upstream.ClientByID(wp.ServerID)
		if client != nil && client.IsOnline() {
			return wp.ServerID, wp.OriginalItemID, true
		}
	}
	resolved := a.IDStore.ResolveVirtualID(wp.VirtualItemID)
	if resolved != nil {
		client := a.Upstream.ClientByID(resolved.ServerID)
		if client != nil && client.IsOnline() {
			return resolved.ServerID, resolved.OriginalID, true
		}
		for _, other := range resolved.OtherInstances {
			alt := a.Upstream.ClientByID(other.ServerID)
			if alt != nil && alt.IsOnline() {
				return other.ServerID, other.OriginalID, true
			}
		}
	}
	if wp.OriginalItemID != "" {
		client := a.Upstream.ClientByID(wp.ServerID)
		if client != nil && client.IsOnline() {
			return wp.ServerID, wp.OriginalItemID, true
		}
	}
	return "", "", false
}

// joinComma 用逗号连接字符串切片。
func joinComma(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	result := ss[0]
	for _, s := range ss[1:] {
		result += "," + s
	}
	return result
}

// queryInt 从 url.Values 解析整型查询参数。
func queryInt(values url.Values, key string) (int, bool) {
	s := strings.TrimSpace(values.Get(key))
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}
