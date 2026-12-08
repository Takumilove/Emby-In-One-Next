package backend

import (
	"context"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (a *App) handleItemsCollection(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	if !hasBatchIDQuery(query) {
		a.handleFallbackProxy(w, r)
		return
	}
	// The candidate set is the ID list the client sent, so a user-state filter can be
	// answered exactly here: no scan limit and no upstream paging to undo.
	filter, localFilter := a.localUserStateIntersect(w, r, query)
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	if len(clients) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}

	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}

	tasks := make([]upstreamTask, len(clients))
	for i, client := range clients {
		c := client
		tasks[i] = upstreamTask{
			index: i,
			fn: func(bgCtx context.Context) upstreamItemsResult {
				serverQuery, ok := translateBatchIDQueryForServer(query, c.ID, a.IDStore)
				if !ok {
					return upstreamItemsResult{Err: errBatchQueryNotTranslatable}
				}
				payload, err := c.RequestJSON(bgCtx, reqCtx, a.Identity, http.MethodGet, "/Items", serverQuery, nil)
				if err != nil {
					return upstreamItemsResult{Err: err}
				}
				return upstreamItemsResult{ServerID: c.ID, Items: asItems(payload)}
			},
		}
	}

	collected := a.aggregateUpstreams(r.Context(), aggregationConfig{
		gracePeriod:   time.Duration(cfg.Timeouts.SearchGracePeriod) * time.Millisecond,
		globalTimeout: globalTimeout,
	}, tasks)
	merged := a.mergedItemsPayload(collected, a.clientFacingUserIDFor(r))
	items := asItems(merged)
	if localFilter {
		kept, recency := a.filterItemsByLocalUserState(r, items, filter)
		localItemSort(kept, r.URL.Query(), recency)
		a.overlayLocalUserDataItems(r, kept)
		writeJSON(w, http.StatusOK, map[string]any{
			"Items":            toAnySlice(kept),
			"TotalRecordCount": len(kept),
			"StartIndex":       0,
		})
		return
	}
	a.overlayLocalUserDataItems(r, items)
	writeJSON(w, http.StatusOK, merged)
}

func (a *App) handleUserItems(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	if parentID != "" && parentID != "0" && parentID != "root" {
		resolved := a.resolveRouteID(parentID)
		if resolved == nil {
			writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return
		}
		if !a.requireServerAccess(w, r, resolved) {
			return
		}
		query.Set("ParentId", resolved.OriginalID)
		query.Del("parentId")
		query.Del("parentid")
		// A user-state filter is answered from the local record: the upstream still
		// scopes the query to the requested container, but it no longer decides which
		// of that container's items the user sees.
		filter, localFilter := a.prepareLocalUserFilter(w, r, query)
		payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Users/"+resolved.Client.clientUserID()+"/Items", query, nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": err.Error()})
			return
		}
		items := a.rewriteItems(asItems(payload), resolved.ServerID, a.clientFacingUserIDFor(r))
		if localFilter {
			kept, recency := a.filterItemsByLocalUserState(r, items, filter)
			localItemSort(kept, r.URL.Query(), recency)
			a.overlayLocalUserDataItems(r, kept)
			writeJSON(w, http.StatusOK, paginateItems(kept, r.URL.Query()))
			return
		}
		a.overlayLocalUserDataItems(r, items)
		writeJSON(w, http.StatusOK, payload)
		return
	}
	filter, localFilter := a.prepareLocalUserFilter(w, r, query)
	randomSort := !localFilter && isRandomSortQuery(r.URL.Query())
	scanBudget := mergedItemsScanLimit
	if !localFilter {
		if randomSort {
			requestRandomMergedCandidateSet(query)
		} else {
			scanBudget = pagedScanBudget(r.URL.Query())
			requestMergedCandidateSet(query)
		}
	}
	results := a.fetchItemsAcrossUpstreamsWithBudget(r.Context(), requestContextFrom(r.Context()), "/Users/%s/Items", query, nil, scanBudget)
	// Root-level listings include the library views themselves; some clients
	// browse the root through this endpoint instead of /Users/{id}/Views, so
	// hidden libraries must be dropped here too. Content items are never
	// touched — dropHiddenLibraryViews matches on the library item types only.
	if hidden := a.hiddenLibrariesFor(requestContextFrom(r.Context())); len(hidden) > 0 {
		dropHiddenLibraryViews(results, hidden)
	}
	merged := a.mergedItemsPayload(results, a.clientFacingUserIDFor(r))
	if items, ok := merged["Items"].([]any); ok {
		asMaps := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				asMaps = append(asMaps, m)
			}
		}
		if localFilter {
			kept, recency := a.filterItemsByLocalUserState(r, asMaps, filter)
			localItemSort(kept, r.URL.Query(), recency)
			a.overlayLocalUserDataItems(r, kept)
			writeJSON(w, http.StatusOK, paginateItems(kept, r.URL.Query()))
			return
		}
		if randomSort && len(asMaps) > 1 {
			rand.Shuffle(len(asMaps), func(i, j int) {
				asMaps[i], asMaps[j] = asMaps[j], asMaps[i]
			})
		}
		if !randomSort && len(asMaps) >= mergedItemsScanLimit {
			a.warnTruncatedMerge(len(asMaps))
		}
		a.overlayLocalUserDataItems(r, asMaps)
		paginated := paginateItems(asMaps, r.URL.Query())
		if !randomSort {
			if total := adjustedTruncatedTotal(results, len(asMaps)); total > len(asMaps) {
				paginated["TotalRecordCount"] = total
			}
		}
		writeJSON(w, http.StatusOK, paginated)
		return
	}
	writeJSON(w, http.StatusOK, merged)
}

func (a *App) handleUserItemsLatest(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	parentID := query.Get("ParentId")
	if parentID != "" {
		resolved := a.resolveRouteID(parentID)
		if resolved == nil {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		if !a.requireServerAccess(w, r, resolved) {
			return
		}
		query.Set("ParentId", resolved.OriginalID)
		query.Set("UserId", resolved.Client.clientUserID())
		payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Users/"+resolved.Client.clientUserID()+"/Items/Latest", query, nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": err.Error()})
			return
		}
		items := asItems(payload)
		a.rewriteItems(items, resolved.ServerID, a.clientFacingUserIDFor(r))
		a.overlayLocalUserDataItems(r, items)
		writeJSON(w, http.StatusOK, items)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}

	tasks := make([]upstreamTask, len(clients))
	for i, client := range clients {
		c := client
		tasks[i] = upstreamTask{
			index: i,
			fn: func(bgCtx context.Context) upstreamItemsResult {
				instQuery := cloneValues(query)
				instQuery.Set("UserId", c.clientUserID())
				payload, err := c.RequestJSON(bgCtx, reqCtx, a.Identity, http.MethodGet, "/Users/"+c.clientUserID()+"/Items/Latest", instQuery, nil)
				if err != nil {
					return upstreamItemsResult{Err: err}
				}
				items := asItems(payload)
				a.rewriteItems(items, c.ID, a.clientFacingUserIDFor(r))
				return upstreamItemsResult{ServerID: c.ID, Items: items}
			},
		}
	}

	collected := a.aggregateUpstreams(r.Context(), aggregationConfig{
		gracePeriod:   time.Duration(cfg.Timeouts.LatestGracePeriod) * time.Millisecond,
		globalTimeout: globalTimeout,
	}, tasks)
	allItems := make([]map[string]any, 0)
	for _, result := range collected {
		allItems = append(allItems, result.Items...)
	}
	a.overlayLocalUserDataItems(r, allItems)
	writeJSON(w, http.StatusOK, allItems)
}

func (a *App) handleUserItemByID(w http.ResponseWriter, r *http.Request) {
	resolved := a.resolveRouteID(r.PathValue("itemId"))
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	instances := a.collectAllowedInstances(reqCtx, resolved)
	if len(instances) <= 1 {
		query := cloneValues(r.URL.Query())
		path := "/Items/" + resolved.OriginalID
		if resolved.Client.clientUserID() != "" {
			path = "/Users/" + resolved.Client.clientUserID() + "/Items/" + resolved.OriginalID
			query.Set("UserId", resolved.Client.clientUserID())
		}
		payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, path, query, nil)
		if err != nil && path != "/Items/"+resolved.OriginalID {
			// 回退策略：若用户作用域端点失败，尝试通用 /Items/{id}
			fallbackQ := cloneValues(query)
			fallbackQ.Del("UserId")
			payload, err = resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Items/"+resolved.OriginalID, fallbackQ, nil)
		}
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": err.Error()})
			return
		}
		cfg := a.ConfigStore.Snapshot()
		rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		a.overlayLocalUserData(r, r.PathValue("itemId"), payload)
		writeJSON(w, http.StatusOK, payload)
		return
	}

	var base map[string]any
	var baseServerID string
	allMediaSources := []map[string]any{}

	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}
	bgCtx, bgCancel := context.WithTimeout(context.Background(), globalTimeout)

	type instanceResult struct {
		serverID     string
		data         map[string]any
		mediaSources []map[string]any
	}
	resultCh := make(chan *instanceResult, len(instances))

	for _, inst := range instances {
		go func(si seriesInstance) {
			query := cloneValues(r.URL.Query())
			query.Set("UserId", si.Client.clientUserID())
			payload, err := si.Client.RequestJSON(bgCtx, requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Users/"+si.Client.clientUserID()+"/Items/"+si.OriginalID, query, nil)
			if err != nil {
				resultCh <- nil
				return
			}
			data, ok := payload.(map[string]any)
			if !ok {
				resultCh <- nil
				return
			}
			var mediaSources []map[string]any
			for _, raw := range asItems(map[string]any{"Items": data["MediaSources"]}) {
				ms := deepCloneMap(raw)
				if originalID, _ := ms["Id"].(string); originalID != "" {
					ms["Id"] = a.IDStore.GetOrCreateVirtualID(originalID, si.ServerID)
				}
				if client := a.Upstream.ClientByID(si.ServerID); client != nil {
					name, _ := ms["Name"].(string)
					if name == "" {
						name = "Version"
					}
					ms["Name"] = name + " [" + client.Name + "]"
				}
				mediaSources = append(mediaSources, ms)
			}
			resultCh <- &instanceResult{serverID: si.ServerID, data: data, mediaSources: mediaSources}
		}(inst)
	}

	gracePeriod := time.Duration(cfg.Timeouts.MetadataGracePeriod) * time.Millisecond
	var graceTimer <-chan time.Time
	received := 0

	for received < len(instances) {
		select {
		case res := <-resultCh:
			received++
			if res != nil {
				if base == nil {
					base = deepCloneMap(res.data)
					baseServerID = res.serverID
				}
				allMediaSources = append(allMediaSources, res.mediaSources...)
				if graceTimer == nil && gracePeriod > 0 {
					graceTimer = time.After(gracePeriod)
				}
			}
		case <-graceTimer:
			goto metadataDone
		case <-r.Context().Done():
			goto metadataDone
		}
	}
metadataDone:
	bgCancel()
	if base == nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed"})
		return
	}
	mediaSources := make([]any, 0, len(allMediaSources))
	for _, mediaSource := range allMediaSources {
		mediaSources = append(mediaSources, mediaSource)
	}
	// delete-and-restore: prevent rewriteResponseIDs from double-wrapping
	// already-virtualised MediaSource IDs and creating orphan mappings
	delete(base, "MediaSources")
	rewriteResponseIDs(base, baseServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	base["MediaSources"] = mediaSources
	a.overlayLocalUserData(r, r.PathValue("itemId"), base)
	writeJSON(w, http.StatusOK, base)
}

// handleItemByID 处理通用的 GET /Items/{itemId} 查询。
// 直接复用 handleUserItemByID 逻辑，以获得完整的多版本片源合并、非管理员上游账号端点回退及本地用户数据覆盖。
func (a *App) handleItemByID(w http.ResponseWriter, r *http.Request) {
	a.handleUserItemByID(w, r)
}

func (a *App) handleItemSimilar(w http.ResponseWriter, r *http.Request) {
	resolved := a.resolveRouteID(r.PathValue("itemId"))
	if resolved == nil {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	query := cloneValues(r.URL.Query())
	query.Set("UserId", resolved.Client.clientUserID())
	payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Items/"+resolved.OriginalID+"/Similar", query, nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": err.Error()})
		return
	}
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	a.overlayLocalUserDataItems(r, asItems(payload))
	writeJSON(w, http.StatusOK, payload)
}

func (a *App) handleItemThemeMedia(w http.ResponseWriter, r *http.Request) {
	resolved := a.resolveRouteID(r.PathValue("itemId"))
	if resolved == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ThemeVideosResult":     map[string]any{"Items": []any{}, "TotalRecordCount": 0},
			"ThemeSongsResult":      map[string]any{"Items": []any{}, "TotalRecordCount": 0},
			"SoundtrackSongsResult": map[string]any{"Items": []any{}, "TotalRecordCount": 0},
		})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	query := cloneValues(r.URL.Query())
	query.Set("UserId", resolved.Client.clientUserID())
	payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Items/"+resolved.OriginalID+"/ThemeMedia", query, nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": err.Error()})
		return
	}
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, http.StatusOK, payload)
}

func (a *App) fetchItemsAcrossUpstreams(ctx context.Context, reqCtx *RequestContext, pathTemplate string, query url.Values, body any) []upstreamItemsResult {
	return a.fetchItemsAcrossUpstreamsWithBudget(ctx, reqCtx, pathTemplate, query, body, mergedItemsScanLimit)
}

func (a *App) fetchItemsAcrossUpstreamsWithBudget(ctx context.Context, reqCtx *RequestContext, pathTemplate string, query url.Values, body any, scanBudget int) []upstreamItemsResult {
	clients := a.allowedClients(reqCtx)
	if len(clients) == 0 {
		return nil
	}
	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}

	tasks := make([]upstreamTask, len(clients))
	for i, client := range clients {
		c := client
		tasks[i] = upstreamTask{
			index: i,
			fn: func(bgCtx context.Context) upstreamItemsResult {
				items, total, truncated, err := a.fetchMergedItemsFromUpstream(bgCtx, reqCtx, c, pathTemplate, query, body, scanBudget)
				if err != nil {
					return upstreamItemsResult{Err: err}
				}
				return upstreamItemsResult{
					ServerID:         c.ID,
					Items:            items,
					TotalRecordCount: total,
					Truncated:        truncated,
				}
			},
		}
	}

	return a.aggregateUpstreams(ctx, aggregationConfig{
		gracePeriod:   time.Duration(cfg.Timeouts.SearchGracePeriod) * time.Millisecond,
		globalTimeout: globalTimeout,
	}, tasks)
}

func typedTMDBKey(itemType, tmdb string) string {
	t := strings.ToLower(strings.TrimSpace(itemType))
	if t != "" {
		return t + ":tmdb:" + tmdb
	}
	return "tmdb:" + tmdb
}

// getItemKey generates a deduplication key for an item.
// Returns empty string if the item cannot be deduplicated.
func getItemKey(item map[string]any) string {
	itemType, _ := item["Type"].(string)
	// Priority 1: TMDB ID（带媒体类型前缀，避免电影与剧集同号误合）
	if providerIDs, ok := item["ProviderIds"].(map[string]any); ok {
		if tmdb, ok := providerIDs["Tmdb"].(string); ok && tmdb != "" {
			return typedTMDBKey(itemType, tmdb)
		}
	}
	// Priority 2: Movie/Series by Type + Name + Year
	if itemType == "Movie" || itemType == "Series" {
		name, _ := item["Name"].(string)
		year := ""
		if y, ok := numericInt(item["ProductionYear"]); ok {
			year = strconv.Itoa(y)
		}
		return strings.ToLower(itemType) + ":name:" + strings.ToLower(name) + ":" + year
	}
	// Priority 3: Episode by SeriesName + Season:Episode
	if itemType == "Episode" {
		seriesName, _ := item["SeriesName"].(string)
		parentIdx, okP := numericInt(item["ParentIndexNumber"])
		idx, okE := numericInt(item["IndexNumber"])
		if seriesName != "" && okP && okE {
			return "ep:" + strings.ToLower(seriesName) + ":S" + strconv.Itoa(parentIdx) + "E" + strconv.Itoa(idx)
		}
	}
	return ""
}

// dedupFacts carries the attributes a Movie/Series match is allowed on. Servers
// disagree about metadata coverage: the same title comes back from one upstream
// with a Tmdb id and from another without one, or one side has a year and the
// other does not. Strict key equality (getItemKey) misses those pairs — a copy
// keyed "tmdb:535167" can never collide with its own "name:流浪地球:2019" twin —
// so the merger matches on facts instead and only refuses clearly different items.
type dedupFacts struct {
	tmdb string
	imdb string // lower-cased
	name string // lower-cased
	year string // "" when the upstream did not send one
	typ  string // "Movie" or "Series"
}

func dedupFactsOf(item map[string]any) dedupFacts {
	f := dedupFacts{}
	f.typ, _ = item["Type"].(string)
	f.name, _ = item["Name"].(string)
	f.name = strings.ToLower(f.name)
	if y, ok := numericInt(item["ProductionYear"]); ok {
		f.year = strconv.Itoa(y)
	}
	if providerIDs, ok := item["ProviderIds"].(map[string]any); ok {
		f.tmdb, _ = providerIDs["Tmdb"].(string)
		if imdb, ok := providerIDs["Imdb"].(string); ok {
			f.imdb = strings.ToLower(strings.TrimSpace(imdb))
		}
	}
	return f
}

// movieSeriesMatch reports whether candidate and existing plausibly describe the
// same title. Distinct non-empty Tmdb/Imdb ids or mismatched media types always
// mean different titles; otherwise the name must agree and years must not contradict.
func movieSeriesMatch(a, b dedupFacts) bool {
	if a.typ != b.typ {
		return false
	}
	if a.tmdb != "" && b.tmdb != "" && a.tmdb != b.tmdb {
		return false
	}
	if a.imdb != "" && b.imdb != "" && a.imdb != b.imdb {
		return false
	}
	if a.name == "" || a.name != b.name {
		return false
	}
	return a.year == "" || b.year == "" || a.year == b.year
}

// containsChinese checks if a string contains CJK Unified Ideographs (U+4E00–U+9FA5).
func containsChinese(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FA5 {
			return true
		}
	}
	return false
}

// isBetterMetadata returns true if the candidate item from candidateServerID has
// better metadata than the existing item from existingServerID, using a 5-level
// priority: priorityMetadata flag → Primary image present → Chinese in Overview
// → longer Overview → earlier upstream order.
func isBetterMetadata(existing map[string]any, existingServerID string, candidate map[string]any, candidateServerID string, cfg Config) bool {
	// 1. priorityMetadata flag
	existingPriority := false
	candidatePriority := false
	existingOrder := len(cfg.Upstream)
	candidateOrder := len(cfg.Upstream)
	for idx, u := range cfg.Upstream {
		if u.ID == existingServerID {
			existingPriority = u.PriorityMetadata
			existingOrder = idx
		}
		if u.ID == candidateServerID {
			candidatePriority = u.PriorityMetadata
			candidateOrder = idx
		}
	}
	if candidatePriority && !existingPriority {
		return true
	}
	if existingPriority && !candidatePriority {
		return false
	}

	// 2. Primary image present. A metadata-rich copy without a poster renders
	// as a blank tile, so at equal priority the image-bearing copy wins.
	existingHasImage := hasPrimaryImage(existing)
	candidateHasImage := hasPrimaryImage(candidate)
	if candidateHasImage && !existingHasImage {
		return true
	}
	if existingHasImage && !candidateHasImage {
		return false
	}

	// 3. Chinese in Overview
	existingOverview, _ := existing["Overview"].(string)
	candidateOverview, _ := candidate["Overview"].(string)
	hasChinese1 := containsChinese(existingOverview)
	hasChinese2 := containsChinese(candidateOverview)
	if hasChinese2 && !hasChinese1 {
		return true
	}
	if hasChinese1 && !hasChinese2 {
		return false
	}

	// 4. Longer Overview
	if len(candidateOverview) > len(existingOverview) {
		return true
	}
	if len(existingOverview) > len(candidateOverview) {
		return false
	}

	// 5. Lower server index (order in cfg.Upstream)
	return candidateOrder < existingOrder
}

// hasPrimaryImage reports whether the item carries a Primary image tag, the
// marker Emby sets for a poster. Both the string-hash form and the boolean form
// appear in the wild, so accept either.
func hasPrimaryImage(item map[string]any) bool {
	tags, ok := item["ImageTags"].(map[string]any)
	if !ok {
		return false
	}
	switch v := tags["Primary"].(type) {
	case string:
		return v != ""
	case bool:
		return v
	}
	return false
}

func (a *App) mergedItemsPayload(results []upstreamItemsResult, clientUserID string) map[string]any {
	merged := a.mergeRoundRobinItems(results, clientUserID)
	return map[string]any{
		"Items":            toAnySlice(merged),
		"TotalRecordCount": len(merged),
		"StartIndex":       0,
	}
}

// mergeRoundRobinItems interleaves items from every server in turn, deduplicating
// Movies/Series by fact-compatible match (tmdb id when both sides carry one, name
// with non-contradicting year otherwise) and Episodes by series+season+episode:
// the first copy keeps the virtual id and later copies are registered as
// additional instances of it, replacing the display item only when their metadata
// is better.
func (a *App) mergeRoundRobinItems(results []upstreamItemsResult, clientUserID string) []map[string]any {
	cfg := a.ConfigStore.Snapshot()
	merged := make([]map[string]any, 0)
	type seenEntry struct {
		virtualID   string
		mergedIndex int // position in merged slice
		serverID    string
		facts       dedupFacts
	}
	// Buckets for O(1) lookup: by tmdb id and by lower-cased name. Name buckets
	// hold every candidate with that name; year/type compatibility is checked per
	// entry because a bare name is not unique across a whole library.
	seenTmdb := map[string]*seenEntry{}
	seenName := map[string][]*seenEntry{}
	seenEpisode := map[string]*seenEntry{}

	maxLen := 0
	for _, result := range results {
		if len(result.Items) > maxLen {
			maxLen = len(result.Items)
		}
	}

	for i := 0; i < maxLen; i++ {
		for _, result := range results {
			if i >= len(result.Items) {
				continue
			}
			item := result.Items[i]
			originalID, _ := item["Id"].(string)
			if originalID == "" {
				rewriteResponseIDs(item, result.ServerID, a.IDStore, cfg.Server.ID, clientUserID)
				merged = append(merged, item)
				continue
			}

			itemType, _ := item["Type"].(string)
			var entry *seenEntry
			var episodeKey string
			facts := dedupFactsOf(item)
			switch itemType {
			case "Movie", "Series":
				if facts.tmdb != "" {
					if cand := seenTmdb[typedTMDBKey(facts.typ, facts.tmdb)]; cand != nil {
						// 强 ID 冲突（例如不同的 IMDb ID）或类型不一致时不合并
						if cand.facts.typ == facts.typ && (facts.imdb == "" || cand.facts.imdb == "" || facts.imdb == cand.facts.imdb) {
							entry = cand
						}
					}
				}
				if entry == nil {
					for _, e := range seenName[facts.name] {
						if movieSeriesMatch(facts, e.facts) {
							entry = e
							break
						}
					}
				}
			case "Episode":
				episodeKey = getItemKey(item)
				if episodeKey != "" {
					entry = seenEpisode[episodeKey]
				}
			}

			if entry != nil {
				// Duplicate: associate as an additional instance of the same item.
				a.IDStore.AssociateAdditionalInstance(entry.virtualID, originalID, result.ServerID)
				if facts.tmdb != "" && entry.facts.tmdb == "" {
					seenTmdb[typedTMDBKey(entry.facts.typ, facts.tmdb)] = entry
					entry.facts.tmdb = facts.tmdb
				}
				if facts.imdb != "" && entry.facts.imdb == "" {
					entry.facts.imdb = facts.imdb
				}
				if facts.year != "" && entry.facts.year == "" {
					entry.facts.year = facts.year
				}
				if isBetterMetadata(merged[entry.mergedIndex], entry.serverID, item, result.ServerID, cfg) {
					delete(item, "Id")
					rewriteResponseIDs(item, result.ServerID, a.IDStore, cfg.Server.ID, clientUserID)
					item["Id"] = entry.virtualID
					recordItemImageTags(item, entry.virtualID, result.ServerID, a.IDStore)
					merged[entry.mergedIndex] = item
					entry.serverID = result.ServerID
					if facts.tmdb != "" {
						seenTmdb[typedTMDBKey(facts.typ, facts.tmdb)] = entry
						entry.facts.tmdb = facts.tmdb
					}
				}
				continue
			}

			// First occurrence: keep the virtual ID, rewrite everything else.
			virtualID := a.IDStore.GetOrCreateVirtualID(originalID, result.ServerID)
			entry = &seenEntry{virtualID: virtualID, mergedIndex: len(merged), serverID: result.ServerID, facts: facts}
			switch itemType {
			case "Movie", "Series":
				if facts.tmdb != "" {
					seenTmdb[typedTMDBKey(facts.typ, facts.tmdb)] = entry
				}
				seenName[facts.name] = append(seenName[facts.name], entry)
			case "Episode":
				if episodeKey != "" {
					seenEpisode[episodeKey] = entry
				}
			}
			delete(item, "Id")
			rewriteResponseIDs(item, result.ServerID, a.IDStore, cfg.Server.ID, clientUserID)
			item["Id"] = virtualID
			recordItemImageTags(item, virtualID, result.ServerID, a.IDStore)
			merged = append(merged, item)
		}
	}

	return merged
}

// mergedItemsScanLimit caps how many items one merged (no ParentId) item query may pull
// from each upstream.
const mergedItemsScanLimit = 5000

// upstreamPageLimitCeiling is the per-request item window used for an upstream marked
// pagedScan. A modified Emby deployment can answer a wider window with a bare 400
// instead of clamping it, which would make the whole merged query fail on that server
// and leave the client with the other upstreams only. Requests to such a server are
// therefore issued with this window, and the rest of the candidate set is pulled page
// by page.
const upstreamPageLimitCeiling = 200

// fallbackUpstreamPageLimit is the window used for a second attempt after a pagedScan
// upstream refused even the capped window. It is narrow enough for a server with a
// lower ceiling than the default to still answer instead of being dropped from the
// merge.
const fallbackUpstreamPageLimit = 100

// fetchMergedItemsFromUpstream collects one upstream's candidate set.
//
// By default the upstream is asked for the whole scan budget (mergedItemsScanLimit
// rows) in one request, which every stock Emby server accepts. An upstream with
// pagedScan set in its config is the exception: a modified Emby deployment answers a
// wider window with a bare 400, which would make every merged query fail on that
// server. Those are pulled with a per-request window capped at
// upstreamPageLimitCeiling, following StartIndex until the upstream runs out of rows
// or the scan budget is reached. An upstream that still refuses the capped window is
// retried once at fallbackUpstreamPageLimit, and pages already collected are kept, so
// a server with a lower ceiling is narrowed rather than dropped from the merge.
func (a *App) fetchMergedItemsFromUpstream(ctx context.Context, reqCtx *RequestContext, c *UpstreamClient, pathTemplate string, query url.Values, body any, scanBudget int) ([]map[string]any, int, bool, error) {
	if scanBudget <= 0 || scanBudget > mergedItemsScanLimit {
		scanBudget = mergedItemsScanLimit
	}
	path := strings.Replace(pathTemplate, "%s", c.clientUserID(), 1)
	collected := make([]map[string]any, 0, upstreamPageLimitCeiling)

	buildQuery := func(startIndex, window int) (url.Values, error) {
		pageQuery := cloneValues(query)
		// Clients only ever hold EIO's virtual user ID, which no upstream knows.
		pageQuery.Set("UserId", c.clientUserID())
		if hasBatchIDQuery(pageQuery) {
			translated, ok := translateBatchIDQueryForServer(pageQuery, c.ID, a.IDStore)
			if !ok {
				return nil, errBatchQueryNotTranslatable
			}
			pageQuery = translated
		}
		pageQuery.Set("StartIndex", strconv.Itoa(startIndex))
		pageQuery.Set("Limit", strconv.Itoa(window))
		return pageQuery, nil
	}

	// 随机排序每次请求上游都会重新洗牌，跨页扫描至 5000 条既无分页稳定性又会放大延迟和风控压力，
	// 因此无论是否开启 PagedScan，每个上游仅拉取单页随机样本即可。
	if isRandomSortQuery(query) {
		window := randomMergedScanLimit(query)
		randomQuery, err := buildQuery(0, window)
		if err != nil {
			return nil, 0, false, err
		}
		payload, err := c.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, randomQuery, body)
		if err != nil {
			if c.Config.PagedScan && window > fallbackUpstreamPageLimit {
				retryQuery, qErr := buildQuery(0, fallbackUpstreamPageLimit)
				if qErr != nil {
					return nil, 0, false, qErr
				}
				retryPayload, retryErr := c.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, retryQuery, body)
				if retryErr == nil {
					items := asItems(retryPayload)
					return items, payloadTotalRecordCount(retryPayload, len(items)), false, nil
				}
			}
			return nil, 0, false, err
		}
		items := asItems(payload)
		return items, payloadTotalRecordCount(payload, len(items)), false, nil
	}

	if !c.Config.PagedScan {
		// The default: one wide request, the way the upstream would be asked if the
		// proxy were not merging. Paging is opt-in per upstream for servers that
		// refuse a wide window.
		directQuery, err := buildQuery(0, mergedItemsScanLimit)
		if err != nil {
			return nil, 0, false, err
		}
		payload, err := c.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, directQuery, body)
		if err != nil {
			return nil, 0, false, err
		}
		items := asItems(payload)
		return items, payloadTotalRecordCount(payload, len(items)), false, nil
	}

	upstreamTotal := 0
	reachedEnd := false
	for len(collected) < scanBudget {
		window := upstreamPageLimitCeiling
		if remaining := scanBudget - len(collected); remaining < window {
			window = remaining
		}
		pageQuery, err := buildQuery(len(collected), window)
		if err != nil {
			return nil, 0, false, err
		}
		payload, err := c.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, pageQuery, body)
		if err != nil {
			// A server with a ceiling below the default fails the very first page. One
			// retry with a smaller window tells "refused because the window was too
			// wide" apart from a real outage, and whatever was collected so far is kept.
			if len(collected) == 0 && window > fallbackUpstreamPageLimit {
				retryQuery, qErr := buildQuery(0, fallbackUpstreamPageLimit)
				if qErr != nil {
					return nil, 0, false, qErr
				}
				retryPayload, retryErr := c.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, retryQuery, body)
				if retryErr != nil {
					return nil, 0, false, err
				}
				items := asItems(retryPayload)
				upstreamTotal = payloadTotalRecordCount(retryPayload, len(items))
				if len(items) < fallbackUpstreamPageLimit {
					return items, upstreamTotal, false, nil
				}
				collected = append(collected, items...)
				continue
			}
			if len(collected) > 0 {
				return collected, max(upstreamTotal, len(collected)), upstreamTotal > len(collected), nil
			}
			return nil, 0, false, err
		}

		items := asItems(payload)
		if upstreamTotal == 0 {
			upstreamTotal = payloadTotalRecordCount(payload, len(items))
		}
		if len(items) == 0 {
			reachedEnd = true
			break
		}
		collected = append(collected, items...)
		if len(items) < window {
			// The upstream had fewer rows than the window asked for, so this was the
			// last page. Asking again would only return an empty set.
			reachedEnd = true
			break
		}
	}

	if upstreamTotal < len(collected) {
		upstreamTotal = len(collected)
	}
	truncated := !reachedEnd && len(collected) >= scanBudget && upstreamTotal > len(collected)
	return collected, upstreamTotal, truncated, nil
}

// requestMergedCandidateSet asks the upstreams for the candidate set instead of the
// client's page. Paging belongs to the proxy on this path: the answers are merged and
// deduplicated before the page is cut, so a window forwarded upstream would be cut
// twice — once there, once by paginateItems — and the merged total would be the page
// size rather than the library size, telling the client there is no page 2. The value
// is only a default for the shared query: fetchMergedItemsFromUpstream decides the
// per-request window itself, per upstream.
// defaultRandomMergedLimit 是随机排序合并查询在客户端未显式提供 Limit 时的单服默认采样数。
const defaultRandomMergedLimit = 50

func isRandomSortQuery(query url.Values) bool {
	raw := firstQueryValue(query, "SortBy", "sortBy", "sortby")
	if raw == "" {
		return false
	}
	for _, part := range strings.Split(raw, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "Random") {
			return true
		}
	}
	return false
}

// randomMergedScanLimit 根据客户端的 StartIndex 和 Limit 计算单服随机采样窗口，上限不超过单页窗口。
func randomMergedScanLimit(query url.Values) int {
	limit := defaultRandomMergedLimit
	if raw := firstQueryValue(query, "Limit", "limit"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = v
		}
	}
	startIndex := 0
	if raw := firstQueryValue(query, "StartIndex", "startIndex", "startindex"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			startIndex = v
		}
	}
	needed := startIndex + limit
	if needed <= 0 {
		needed = defaultRandomMergedLimit
	}
	if needed > upstreamPageLimitCeiling {
		needed = upstreamPageLimitCeiling
	}
	return needed
}

func requestRandomMergedCandidateSet(query url.Values) {
	window := randomMergedScanLimit(query)
	query.Del("startIndex")
	query.Del("startindex")
	query.Del("limit")
	query.Set("StartIndex", "0")
	query.Set("Limit", strconv.Itoa(window))
}

// pagedScanBudget 根据客户端分页参数计算 pagedScan 上游的单服扫描上限。
// 至少保留单页窗口 upstreamPageLimitCeiling（200），保证跨服去重后有充足余量且兼容窄窗口降级探测；
// 客户端未传有效 Limit 时回落到全量上限 mergedItemsScanLimit。
func pagedScanBudget(query url.Values) int {
	rawLimit := firstQueryValue(query, "Limit", "limit")
	if rawLimit == "" {
		return mergedItemsScanLimit
	}
	limit, err := strconv.Atoi(rawLimit)
	if err != nil || limit <= 0 {
		return mergedItemsScanLimit
	}
	startIndex := 0
	if rawStart := firstQueryValue(query, "StartIndex", "startIndex", "startindex"); rawStart != "" {
		if v, err := strconv.Atoi(rawStart); err == nil && v > 0 {
			startIndex = v
		}
	}
	if startIndex >= mergedItemsScanLimit || limit >= mergedItemsScanLimit-startIndex {
		return mergedItemsScanLimit
	}
	needed := startIndex + limit
	if needed < upstreamPageLimitCeiling {
		return upstreamPageLimitCeiling
	}
	return needed
}

func payloadTotalRecordCount(payload any, fallback int) int {
	if m, ok := payload.(map[string]any); ok {
		if total, ok := numericInt(m["TotalRecordCount"]); ok && total >= fallback {
			return total
		}
	}
	return fallback
}

// adjustedTruncatedTotal 在任意 pagedScan 上游因按需预算提前停止翻页时，
// 取已合并数量与各被截断上游上报总数的最大值作为下界，确保客户端仍可继续翻页。
func adjustedTruncatedTotal(results []upstreamItemsResult, mergedCount int) int {
	total := mergedCount
	for _, res := range results {
		if res.Err != nil || !res.Truncated {
			continue
		}
		if res.TotalRecordCount > total {
			total = res.TotalRecordCount
		}
	}
	return total
}

func requestMergedCandidateSet(query url.Values) {
	query.Set("StartIndex", "0")
	query.Set("Limit", strconv.Itoa(mergedItemsScanLimit))
}

// warnTruncatedMerge reports that the merged candidate set hit the scan cap, so the
// reported total is a lower bound and the tail of the library is unreachable.
func (a *App) warnTruncatedMerge(count int) {
	if a.Logger == nil || !a.noticeThrottle.allow("merged-scan") {
		return
	}
	a.Logger.Warnf("merged item query scanned %d upstream items (limit %d): the total and the tail of the list may be truncated",
		count, mergedItemsScanLimit)
}

func paginateItems(merged []map[string]any, query url.Values) map[string]any {
	totalCount := len(merged)
	startIndex := 0
	if s := query.Get("StartIndex"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			startIndex = v
		}
	}
	if startIndex > len(merged) {
		startIndex = len(merged)
	}
	merged = merged[startIndex:]
	if lim := query.Get("Limit"); lim != "" {
		if v, err := strconv.Atoi(lim); err == nil && v >= 0 && v < len(merged) {
			merged = merged[:v]
		}
	}
	return map[string]any{
		"Items":            toAnySlice(merged),
		"TotalRecordCount": totalCount,
		"StartIndex":       startIndex,
	}
}

func firstQueryValue(values url.Values, keys ...string) string {
	for _, key := range keys {
		if value := values.Get(key); value != "" {
			return value
		}
	}
	return ""
}
