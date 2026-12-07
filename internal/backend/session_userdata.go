package backend

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
)

func (a *App) registerSessionAndUserStateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /Sessions/Playing", a.withContext(a.requireAuth(a.handleSessionPlaying)))
	mux.HandleFunc("POST /Sessions/Playing/Progress", a.withContext(a.requireAuth(a.handleSessionPlayingProgress)))
	mux.HandleFunc("POST /Sessions/Playing/Stopped", a.withContext(a.requireAuth(a.handleSessionPlayingStopped)))
	mux.HandleFunc("POST /Sessions/Capabilities", a.withContext(a.requireAuth(a.handleSessionsCapabilities)))
	mux.HandleFunc("POST /Sessions/Capabilities/Full", a.withContext(a.requireAuth(a.handleSessionsCapabilitiesFull)))
	mux.HandleFunc("POST /Users/{userId}/PlayingItems/{itemId}", a.withContext(a.requireAuth(a.handleUserPlayingItemStart)))
	mux.HandleFunc("DELETE /Users/{userId}/PlayingItems/{itemId}", a.withContext(a.requireAuth(a.handleUserPlayingItemStop)))
	mux.HandleFunc("POST /Users/{userId}/Items/{itemId}/UserData", a.withContext(a.requireAuth(a.handleUserItemUserData)))
	mux.HandleFunc("POST /Users/{userId}/FavoriteItems/{itemId}", a.withContext(a.requireAuth(a.handleFavoriteItemAdd)))
	mux.HandleFunc("DELETE /Users/{userId}/FavoriteItems/{itemId}", a.withContext(a.requireAuth(a.handleFavoriteItemRemove)))
	mux.HandleFunc("POST /Users/{userId}/PlayedItems/{itemId}", a.withContext(a.requireAuth(a.handlePlayedItemAdd)))
	mux.HandleFunc("DELETE /Users/{userId}/PlayedItems/{itemId}", a.withContext(a.requireAuth(a.handlePlayedItemRemove)))
	mux.HandleFunc("POST /Users/{userId}/PlayedItems/{itemId}/Delete", a.withContext(a.requireAuth(a.handlePlayedItemRemove)))
	mux.HandleFunc("POST /Users/{userId}/Items/{itemId}/HideFromResume", a.withContext(a.requireAuth(a.handleHideFromResumeAdd)))
	mux.HandleFunc("DELETE /Users/{userId}/Items/{itemId}/HideFromResume", a.withContext(a.requireAuth(a.handleHideFromResumeRemove)))
	mux.HandleFunc("POST /Users/{userId}/Items/{itemId}/HideFromResume/Delete", a.withContext(a.requireAuth(a.handleHideFromResumeRemove)))
}

func decodeOptionalJSON(r *http.Request) (any, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, nil
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func (a *App) translateSessionBodyIDs(body map[string]any) (string, bool) {
	// Resolve each ID independently to its OWN server's original value.
	// This matches the Node.js reference implementation where each virtual ID
	// is translated to its own server's original regardless of the target server.
	//
	// Target server priority: ItemId → MediaSourceId → PlaySessionId → ActiveStream.
	// This ensures session events are routed to the server that owns the episode
	// (ItemId), not the server that owns the media source. The upstream Emby
	// associates resume/progress data with ItemId, so the ItemId must be valid
	// on the target server.

	type resolvedID struct {
		OriginalID string
		ServerID   string
	}

	resolutions := map[string]*resolvedID{} // key → resolved
	for _, key := range []string{"ItemId", "MediaSourceId", "PlaySessionId"} {
		text, _ := body[key].(string)
		if text == "" {
			continue
		}
		resolved := a.IDStore.ResolveVirtualID(text)
		if resolved == nil {
			resolved = a.IDStore.ResolveByOriginalID(text)
		}
		if resolved != nil {
			resolutions[key] = &resolvedID{
				OriginalID: resolved.OriginalID,
				ServerID:   resolved.ServerID,
			}
			body[key] = resolved.OriginalID
		}
	}

	// Determine target server: prefer ItemId's server (matches Node.js)
	serverID := ""
	for _, key := range []string{"ItemId", "MediaSourceId", "PlaySessionId"} {
		if r, ok := resolutions[key]; ok {
			serverID = r.ServerID
			break
		}
	}

	if serverID == "" {
		// Last resort: check which server last served a PlaybackInfo for ItemId
		if itemID, _ := body["ItemId"].(string); itemID != "" {
			if idx, ok := a.IDStore.GetActiveStream(itemID); ok {
				serverID = idx
			}
		}
	}

	if a.Logger != nil {
		a.Logger.Debugf("Session translation: TargetServer=%s, MediaSourceId=%v, ItemId=%v, PlaySessionId=%v",
			serverID, body["MediaSourceId"], body["ItemId"], body["PlaySessionId"])
	}
	return serverID, serverID != ""
}

// recordSessionToWatchStore writes playback progress to the local WatchStore
// for non-admin users. virtualItemID is the pre-translation virtual ID.
// isStopped indicates whether the playback has ended (Stopped event).
func (a *App) recordSessionToWatchStore(r *http.Request, virtualItemID string, body map[string]any, serverID string, isStopped bool) {
	if a.WatchStore == nil || virtualItemID == "" {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.ProxyUser.Role == "admin" {
		return
	}
	positionTicks, _ := numericInt64(body["PositionTicks"])
	runtimeTicks, _ := numericInt64(body["RunTimeTicks"])
	originalItemID, _ := body["ItemId"].(string)

	p := &WatchProgress{
		ProxyUserID:    reqCtx.ProxyUser.UserID,
		VirtualItemID:  virtualItemID,
		ServerID:       serverID,
		OriginalItemID: originalItemID,
		PositionTicks:  positionTicks,
		RuntimeTicks:   runtimeTicks,
	}

	// Auto-mark played if stopped near end (>= 90% of runtime)
	if isStopped && runtimeTicks > 0 && positionTicks > 0 {
		ratio := float64(positionTicks) / float64(runtimeTicks)
		if ratio >= 0.90 {
			p.Played = true
			p.PositionTicks = 0
		}
	}

	// Enrich with item metadata if not already stored
	existing := a.WatchStore.GetProgress(reqCtx.ProxyUser.UserID, virtualItemID)
	if existing == nil || existing.ItemType == "" {
		a.enrichWatchProgressMetadata(r, reqCtx, p, originalItemID, serverID)
	}

	if err := a.WatchStore.RecordProgress(p); err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("WatchStore record error: %s", redactURLInError(err))
		}
	}
}

// recordPlaybackHistory 将真实播放/进度/停止事件写入 playback_history（管理员与普通用户均记录）。
func (a *App) recordPlaybackHistory(r *http.Request, reqCtx *RequestContext, virtualItemID, serverID, sessionKey, clientName, deviceName, itemName, itemType string, body map[string]any) {
	if a.PlaybackHistory == nil || virtualItemID == "" || serverID == "" || reqCtx == nil || reqCtx.ProxyUser == nil {
		return
	}
	serverName := serverID
	if a.ConfigStore != nil {
		for _, u := range a.ConfigStore.Snapshot().Upstream {
			if u.ID == serverID {
				serverName = u.Name
				break
			}
		}
	}
	seriesName := ""
	if itemObj, ok := body["Item"].(map[string]any); ok {
		if itemName == "" {
			itemName, _ = itemObj["Name"].(string)
		}
		if itemType == "" {
			itemType, _ = itemObj["Type"].(string)
		}
		seriesName, _ = itemObj["SeriesName"].(string)
	}
	if seriesName == "" && a.WatchStore != nil && reqCtx.ProxyUser.Role != "admin" {
		if p := a.WatchStore.GetProgress(reqCtx.ProxyUser.UserID, virtualItemID); p != nil {
			if seriesName == "" {
				seriesName = p.SeriesName
			}
			if itemName == "" {
				itemName = p.Name
			}
			if itemType == "" {
				itemType = p.ItemType
			}
		}
	}

	positionTicks, _ := numericInt64(body["PositionTicks"])
	runtimeTicks, _ := numericInt64(body["RunTimeTicks"])
	playMethod, _ := body["PlayMethod"].(string)
	ip := ""
	if a.ConfigStore != nil {
		ip = clientIP(r, a.ConfigStore.Snapshot().Server.TrustProxy)
	}
	if err := a.PlaybackHistory.RecordPlayback(&PlaybackHistoryEntry{
		SessionKey:    sessionKey,
		UserID:        reqCtx.ProxyUser.UserID,
		Username:      reqCtx.ProxyUser.Username,
		UserRole:      reqCtx.ProxyUser.Role,
		ServerID:      serverID,
		ServerName:    serverName,
		VirtualItemID: virtualItemID,
		ItemName:      itemName,
		SeriesName:    seriesName,
		ItemType:      itemType,
		Client:        clientName,
		DeviceName:    deviceName,
		IP:            ip,
		PlayMethod:    playMethod,
		PositionTicks: positionTicks,
		RuntimeTicks:  runtimeTicks,
	}); err != nil && a.Logger != nil {
		a.Logger.Warnf("记录播放历史失败: %s", redactURLInError(err))
	}
}

// enrichWatchProgressMetadata fetches item details from upstream and populates
// metadata fields on the WatchProgress (type, series info, name, etc.).
func (a *App) enrichWatchProgressMetadata(r *http.Request, reqCtx *RequestContext, p *WatchProgress, originalItemID string, serverID string) {
	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() || originalItemID == "" {
		return
	}
	q := url.Values{}
	q.Set("Fields", "ProviderIds")
	payload, err := client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Users/"+client.clientUserID()+"/Items/"+originalItemID, q, nil)
	if err != nil {
		return
	}
	item, ok := payload.(map[string]any)
	if !ok {
		return
	}
	p.ItemType, _ = item["Type"].(string)
	p.Name, _ = item["Name"].(string)
	if year, ok := numericInt(item["ProductionYear"]); ok {
		p.ProductionYear = year
	}
	if providerIDs, ok := item["ProviderIds"].(map[string]any); ok {
		p.ProviderTmdb, _ = providerIDs["Tmdb"].(string)
	}
	if rt, ok := numericInt64(item["RunTimeTicks"]); ok && rt > 0 && p.RuntimeTicks == 0 {
		p.RuntimeTicks = rt
	}

	// Episode-specific: series info
	if p.ItemType == "Episode" {
		p.SeriesName, _ = item["SeriesName"].(string)
		if parentIdx, ok := numericInt(item["ParentIndexNumber"]); ok {
			p.ParentIndexNumber = parentIdx
		}
		if idx, ok := numericInt(item["IndexNumber"]); ok {
			p.IndexNumber = idx
		}
		// Map seriesId to virtual
		if seriesID, _ := item["SeriesId"].(string); seriesID != "" {
			p.SeriesOriginalID = seriesID
			p.SeriesVirtualID = a.IDStore.GetOrCreateVirtualID(seriesID, serverID)
		}
	}
}

// numericInt64 extracts an int64 from a JSON number (float64) or returns 0.
func numericInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(math.Round(n)), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

func (a *App) translateMediaSourceQuery(values url.Values) {
	if mediaSourceID := values.Get("MediaSourceId"); mediaSourceID != "" {
		if resolved := a.IDStore.ResolveVirtualID(mediaSourceID); resolved != nil {
			values.Set("MediaSourceId", resolved.OriginalID)
		}
	}
}

func (a *App) performUpstream(ctx *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) (*http.Response, error) {
	reqCtx := requestContextFrom(ctx.Context())
	return client.doRequest(ctx.Context(), reqCtx, method, path, query, body, client.requestHeaders(reqCtx, a.Identity), false)
}

func readUpstreamJSONOrNoContent(resp *http.Response) (int, any, error) {
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		payload, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, nil, fmt.Errorf("upstream request failed: %s %s", resp.Status, string(bytes.TrimSpace(payload)))
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil, nil
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, payload, nil
}

func (a *App) forwardNoContent(r *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) error {
	resp, err := a.performUpstream(r, client, method, path, query, body)
	if err != nil {
		return err
	}
	_, _, err = readUpstreamJSONOrNoContent(resp)
	return err
}

func (a *App) forwardJSONOrNoContent(r *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) (int, any, error) {
	resp, err := a.performUpstream(r, client, method, path, query, body)
	if err != nil {
		return 0, nil, err
	}
	return readUpstreamJSONOrNoContent(resp)
}

func asBodyMap(payload any) (map[string]any, bool) {
	if payload == nil {
		return map[string]any{}, true
	}
	body, ok := payload.(map[string]any)
	return body, ok
}

func (a *App) resolveItemTitle(r *http.Request, reqCtx *RequestContext, virtualItemID, originalItemID, serverID string, body map[string]any) (itemName, itemType string) {
	if itemObj, ok := body["Item"].(map[string]any); ok {
		if name, ok := itemObj["Name"].(string); ok && name != "" {
			itemName = name
		}
		if t, ok := itemObj["Type"].(string); ok && t != "" {
			itemType = t
		}
	}
	if itemName != "" {
		return itemName, itemType
	}
	if a.WatchStore != nil && reqCtx != nil && reqCtx.ProxyUser != nil {
		if p := a.WatchStore.GetProgress(reqCtx.ProxyUser.UserID, virtualItemID); p != nil && p.Name != "" {
			return p.Name, p.ItemType
		}
	}
	client := a.Upstream.ClientByID(serverID)
	if client != nil && client.IsOnline() && originalItemID != "" {
		q := url.Values{}
		q.Set("Fields", "ProviderIds")
		if payload, err := client.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Users/"+client.clientUserID()+"/Items/"+originalItemID, q, nil); err == nil {
			if item, ok := payload.(map[string]any); ok {
				if n, ok := item["Name"].(string); ok {
					itemName = n
				}
				if t, ok := item["Type"].(string); ok {
					itemType = t
				}
			}
		}
	}
	return itemName, itemType
}

func (a *App) handleSessionPlaying(w http.ResponseWriter, r *http.Request) {
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid session payload"})
		return
	}
	virtualItemID, _ := body["ItemId"].(string) // capture before translation
	serverID, found := a.translateSessionBodyIDs(body)
	if !found {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Cannot determine target server"})
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if !a.isServerAllowed(reqCtx, serverID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}

	clientName, clientVer, deviceName, deviceID := extractClientDeviceInfo(r)
	if dev, ok := body["DeviceId"].(string); ok && dev != "" {
		deviceID = dev
	}
	userID := ""
	username := ""
	if reqCtx != nil && reqCtx.ProxyUser != nil {
		userID = reqCtx.ProxyUser.UserID
		username = reqCtx.ProxyUser.Username
	}
	sessionKey := buildSessionKey(userID, deviceID)

	if a.PlaybackLimiter != nil && a.PlaybackLimiter.IsKicked(sessionKey) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "会话已被管理员终止"})
		return
	}

	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Server not found"})
		return
	}
	if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing", nil, body); err != nil {
		if status, ok := preparationErrorStatus(err); ok {
			writeJSON(w, status, preparationErrorBody(err))
			return
		}
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing upstream error (server %s): %v", serverID, redactURLInError(err))
		}
	}
	a.recordSessionToWatchStore(r, virtualItemID, body, serverID, false)
	if a.PlaybackLimiter != nil {
		var serverMaxConcurrent int
		var serverName string
		for _, u := range a.ConfigStore.Snapshot().Upstream {
			if u.ID == serverID {
				serverMaxConcurrent = u.MaxConcurrent
				serverName = u.Name
				break
			}
		}
		userMaxConcurrent := 1
		isAdmin := reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role == "admin"
		if isAdmin {
			userMaxConcurrent = 0
		} else if a.UserStore != nil && userID != "" {
			if u := a.UserStore.Get(userID); u != nil {
				userMaxConcurrent = u.MaxConcurrent
			}
		}

		positionTicks, _ := numericInt64(body["PositionTicks"])
		runtimeTicks, _ := numericInt64(body["RunTimeTicks"])
		isPaused, _ := body["IsPaused"].(bool)
		playMethod, _ := body["PlayMethod"].(string)
		originalItemID, _ := body["ItemId"].(string)
		itemName, itemType := a.resolveItemTitle(r, reqCtx, virtualItemID, originalItemID, serverID, body)

		if !isAdmin && userID != "" {
			_, _ = a.PlaybackLimiter.TryStartSession(&ActiveSession{
				SessionKey:    sessionKey,
				UserID:        userID,
				Username:      username,
				Client:        clientName,
				ClientVersion: clientVer,
				DeviceName:    deviceName,
				DeviceID:      deviceID,
				IP:            clientIP(r, a.ConfigStore.Snapshot().Server.TrustProxy),
				ServerID:      serverID,
				ServerName:    serverName,
				ItemID:        virtualItemID,
				ItemName:      itemName,
				ItemType:      itemType,
				PositionTicks: positionTicks,
				RunTimeTicks:  runtimeTicks,
				IsPaused:      isPaused,
				PlayMethod:    playMethod,
			}, serverMaxConcurrent, userMaxConcurrent)
		} else if isAdmin {
			a.PlaybackLimiter.RecordAdminSession(&ActiveSession{
				SessionKey:    sessionKey,
				UserID:        userID,
				Username:      username,
				Client:        clientName,
				ClientVersion: clientVer,
				DeviceName:    deviceName,
				DeviceID:      deviceID,
				IP:            clientIP(r, a.ConfigStore.Snapshot().Server.TrustProxy),
				ServerID:      serverID,
				ServerName:    serverName,
				ItemID:        virtualItemID,
				ItemName:      itemName,
				ItemType:      itemType,
				PositionTicks: positionTicks,
				RunTimeTicks:  runtimeTicks,
				IsPaused:      isPaused,
				PlayMethod:    playMethod,
			})
		}
		a.PlaybackLimiter.UpdateSessionProgress(sessionKey, positionTicks, runtimeTicks, isPaused, itemName, itemType)
		if userID != "" && !isAdmin {
			a.PlaybackLimiter.Heartbeat(userID, serverID)
		}
		a.recordPlaybackHistory(r, reqCtx, virtualItemID, serverID, sessionKey, clientName, deviceName, itemName, itemType, body)
	} else {
		originalItemID, _ := body["ItemId"].(string)
		itemName, itemType := a.resolveItemTitle(r, reqCtx, virtualItemID, originalItemID, serverID, body)
		a.recordPlaybackHistory(r, reqCtx, virtualItemID, serverID, sessionKey, clientName, deviceName, itemName, itemType, body)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSessionPlayingProgress(w http.ResponseWriter, r *http.Request) {
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	virtualItemID, _ := body["ItemId"].(string)
	serverID, found := a.translateSessionBodyIDs(body)
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if !a.isServerAuthorizedOnly(reqCtx, serverID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}

	clientName, _, deviceName, deviceID := extractClientDeviceInfo(r)
	if dev, ok := body["DeviceId"].(string); ok && dev != "" {
		deviceID = dev
	}
	userID := ""
	if reqCtx != nil && reqCtx.ProxyUser != nil {
		userID = reqCtx.ProxyUser.UserID
	}
	sessionKey := buildSessionKey(userID, deviceID)

	if a.PlaybackLimiter != nil && a.PlaybackLimiter.IsKicked(sessionKey) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "会话已被管理员终止"})
		return
	}

	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing/Progress", nil, body); err != nil {
		if status, ok := preparationErrorStatus(err); ok {
			writeJSON(w, status, preparationErrorBody(err))
			return
		}
	}
	a.recordSessionToWatchStore(r, virtualItemID, body, serverID, false)
	a.recordPlaybackHistory(r, reqCtx, virtualItemID, serverID, sessionKey, clientName, deviceName, "", "", body)
	if a.PlaybackLimiter != nil {
		positionTicks, _ := numericInt64(body["PositionTicks"])
		runtimeTicks, _ := numericInt64(body["RunTimeTicks"])
		isPaused, _ := body["IsPaused"].(bool)
		a.PlaybackLimiter.UpdateSessionProgress(sessionKey, positionTicks, runtimeTicks, isPaused, "", "")
		if reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
			a.PlaybackLimiter.Heartbeat(reqCtx.ProxyUser.UserID, serverID)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSessionPlayingStopped(w http.ResponseWriter, r *http.Request) {
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	virtualItemID, _ := body["ItemId"].(string)
	serverID, found := a.translateSessionBodyIDs(body)
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if !a.isServerAuthorizedOnly(reqCtx, serverID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}

	clientName, _, deviceName, deviceID := extractClientDeviceInfo(r)
	if dev, ok := body["DeviceId"].(string); ok && dev != "" {
		deviceID = dev
	}
	userID := ""
	if reqCtx != nil && reqCtx.ProxyUser != nil {
		userID = reqCtx.ProxyUser.UserID
	}
	sessionKey := buildSessionKey(userID, deviceID)

	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing/Stopped", nil, body); err != nil {
		if status, ok := preparationErrorStatus(err); ok {
			a.recordSessionToWatchStore(r, virtualItemID, body, serverID, true)
			a.recordPlaybackHistory(r, reqCtx, virtualItemID, serverID, sessionKey, clientName, deviceName, "", "", body)
			if a.PlaybackLimiter != nil {
				a.PlaybackLimiter.StopSession(sessionKey)
				if reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
					a.PlaybackLimiter.Stop(reqCtx.ProxyUser.UserID, serverID)
				}
			}
			writeJSON(w, status, preparationErrorBody(err))
			return
		}
	}
	a.recordSessionToWatchStore(r, virtualItemID, body, serverID, true)
	a.recordPlaybackHistory(r, reqCtx, virtualItemID, serverID, sessionKey, clientName, deviceName, "", "", body)
	if a.PlaybackLimiter != nil {
		a.PlaybackLimiter.StopSession(sessionKey)
		if reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
			a.PlaybackLimiter.Stop(reqCtx.ProxyUser.UserID, serverID)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSessionsCapabilities(w http.ResponseWriter, r *http.Request) {
	a.broadcastCapabilities(w, r, "/Sessions/Capabilities", true)
}

func (a *App) handleSessionsCapabilitiesFull(w http.ResponseWriter, r *http.Request) {
	a.broadcastCapabilities(w, r, "/Sessions/Capabilities/Full", false)
}

// broadcastCapabilities relays a capabilities broadcast to every allowed
// upstream. Each upstream gets its own copy of the body, so preparing one
// upstream's identity can never modify the body another upstream will receive.
// A preparation failure is reported with its own status instead of being hidden
// behind the best-effort 204.
func (a *App) broadcastCapabilities(w http.ResponseWriter, r *http.Request, path string, forwardQuery bool) {
	body, err := decodeOptionalJSON(r)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	reqCtx := requestContextFrom(r.Context())
	var query url.Values
	if forwardQuery {
		query = cloneValues(r.URL.Query())
	}
	for _, client := range a.allowedClients(reqCtx) {
		if err := a.forwardNoContent(r, client, http.MethodPost, path, query, body); err != nil {
			if status, ok := preparationErrorStatus(err); ok {
				writeJSON(w, status, preparationErrorBody(err))
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleUserPlayingItemStart(w http.ResponseWriter, r *http.Request) {
	a.handleUserPlayingItem(w, r, http.MethodPost)
}

func (a *App) handleUserPlayingItemStop(w http.ResponseWriter, r *http.Request) {
	a.handleUserPlayingItem(w, r, http.MethodDelete)
}

func (a *App) handleUserPlayingItem(w http.ResponseWriter, r *http.Request, method string) {
	resolved := a.resolveRouteID(r.PathValue("itemId"))
	if resolved == nil {
		// 若原节点已暂停聚合，停止播放清理请求仍需按纯授权查找节点以释放会话
		if method == http.MethodDelete {
			if raw := a.IDStore.ResolveVirtualID(r.PathValue("itemId")); raw != nil {
				if c := a.Upstream.ClientByID(raw.ServerID); c != nil && c.IsOnline() && a.isServerAuthorizedOnly(requestContextFrom(r.Context()), raw.ServerID) {
					resolved = &routeResolution{OriginalID: raw.OriginalID, ServerID: raw.ServerID, Client: c}
				}
			}
		}
		if resolved == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
			return
		}
	} else if method != http.MethodDelete && !a.requireServerAccess(w, r, resolved) {
		return
	} else if method == http.MethodDelete && !a.isServerAuthorizedOnly(requestContextFrom(r.Context()), resolved.ServerID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	query := cloneValues(r.URL.Query())
	a.translateMediaSourceQuery(query)
	path := "/Users/" + resolved.Client.clientUserID() + "/PlayingItems/" + resolved.OriginalID
	_ = a.forwardNoContent(r, resolved.Client, method, path, query, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleUserItemUserData(w http.ResponseWriter, r *http.Request) {
	virtualItemID := r.PathValue("itemId")
	resolved := a.resolveRouteID(virtualItemID)
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	body, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	var playedValue *bool
	if bodyMap, ok := body.(map[string]any); ok {
		if played, ok := bodyMap["Played"].(bool); ok {
			playedValue = &played
		}
	}
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, http.MethodPost, fmt.Sprintf("/Users/%s/Items/%s/UserData", resolved.Client.clientUserID(), resolved.OriginalID), nil, body)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
		return
	}
	// Dual-write: record played status to WatchStore for non-admin users. This runs
	// only after the upstream accepted the change, matching handleFavoriteItemAdd and
	// handleFavoriteItemRemove. Writing first left the local state permanently ahead of
	// the upstream whenever the forward failed — and MarkPlayed inserts a skeleton row
	// (server_index = 0) even for an item that was never watched.
	if a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" && playedValue != nil {
			_ = a.WatchStore.MarkPlayed(reqCtx.ProxyUser.UserID, virtualItemID, *playedValue)
		}
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	// Overlay local UserData for non-admin users
	a.overlayLocalUserData(r, virtualItemID, payload)
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

func (a *App) handleFavoriteItemAdd(w http.ResponseWriter, r *http.Request) {
	virtualItemID := r.PathValue("itemId")
	resolved := a.resolveRouteID(virtualItemID)
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	body, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, http.MethodPost, fmt.Sprintf("/Users/%s/FavoriteItems/%s", resolved.Client.clientUserID(), resolved.OriginalID), nil, body)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
		return
	}
	// Dual-write favorite
	if a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
			_ = a.WatchStore.SetFavorite(reqCtx.ProxyUser.UserID, virtualItemID, true)
		}
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	a.overlayLocalUserData(r, virtualItemID, payload)
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

func (a *App) handleFavoriteItemRemove(w http.ResponseWriter, r *http.Request) {
	virtualItemID := r.PathValue("itemId")
	resolved := a.resolveRouteID(virtualItemID)
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	body, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, http.MethodDelete, fmt.Sprintf("/Users/%s/FavoriteItems/%s", resolved.Client.clientUserID(), resolved.OriginalID), nil, body)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
		return
	}
	// Dual-write favorite removal
	if a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
			_ = a.WatchStore.SetFavorite(reqCtx.ProxyUser.UserID, virtualItemID, false)
		}
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	a.overlayLocalUserData(r, virtualItemID, payload)
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

func (a *App) handlePlayedItemAdd(w http.ResponseWriter, r *http.Request) {
	a.handlePlayedItemChange(w, r, http.MethodPost, true)
}

func (a *App) handlePlayedItemRemove(w http.ResponseWriter, r *http.Request) {
	a.handlePlayedItemChange(w, r, http.MethodDelete, false)
}

func (a *App) handlePlayedItemChange(w http.ResponseWriter, r *http.Request, upstreamMethod string, played bool) {
	virtualItemID := r.PathValue("itemId")
	resolved := a.resolveRouteID(virtualItemID)
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	body, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	query := cloneValues(r.URL.Query())
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, upstreamMethod, fmt.Sprintf("/Users/%s/PlayedItems/%s", resolved.Client.clientUserID(), resolved.OriginalID), query, body)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
		return
	}
	// 双写：针对非管理员用户同步更新本地 WatchStore
	if a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
			_ = a.WatchStore.MarkPlayed(reqCtx.ProxyUser.UserID, virtualItemID, played)
		}
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusOK
		}
		// 若上游未返回响应体，则构造基础 UserData 响应，以便客户端立即获取最新状态
		payload = map[string]any{
			"ItemId":                virtualItemID,
			"Played":                played,
			"PlaybackPositionTicks": int64(0),
		}
	}
	a.overlayLocalUserData(r, virtualItemID, payload)
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

func (a *App) handleHideFromResumeAdd(w http.ResponseWriter, r *http.Request) {
	a.handleHideFromResumeChange(w, r, http.MethodPost)
}

func (a *App) handleHideFromResumeRemove(w http.ResponseWriter, r *http.Request) {
	a.handleHideFromResumeChange(w, r, http.MethodDelete)
}

func (a *App) handleHideFromResumeChange(w http.ResponseWriter, r *http.Request, upstreamMethod string) {
	virtualItemID := r.PathValue("itemId")
	resolved := a.resolveRouteID(virtualItemID)
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	body, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	query := cloneValues(r.URL.Query())
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, upstreamMethod, fmt.Sprintf("/Users/%s/Items/%s/HideFromResume", resolved.Client.clientUserID(), resolved.OriginalID), query, body)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
		return
	}
	// 针对非管理员用户从本地 WatchStore 清空该项目的继续观看进度
	if a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
			_ = a.WatchStore.HideFromResume(reqCtx.ProxyUser.UserID, virtualItemID)
		}
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	a.overlayLocalUserData(r, virtualItemID, payload)
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

// overlayLocalUserData patches the UserData fields in a response payload
// to reflect the local per-user state (for non-admin users only).
// overlayLocalUserDataItems overlays local UserData on each item in a list.
// Items must have an "Id" field with the virtual item ID.
func (a *App) overlayLocalUserDataItems(r *http.Request, items []map[string]any) {
	if a.WatchStore == nil {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.ProxyUser.Role == "admin" {
		return
	}
	for _, item := range items {
		if id, _ := item["Id"].(string); id != "" {
			a.overlayLocalUserData(r, id, item)
		}
	}
}

func (a *App) overlayLocalUserData(r *http.Request, virtualItemID string, payload any) {
	if a.WatchStore == nil {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || reqCtx.ProxyUser.Role == "admin" {
		return
	}
	progress := a.WatchStore.GetProgress(reqCtx.ProxyUser.UserID, virtualItemID)
	if progress == nil {
		// No local record → clear upstream admin's UserData to avoid leaking
		clearUpstreamUserData(payload)
		return
	}
	m, ok := payload.(map[string]any)
	if !ok {
		return
	}
	rt := progress.RuntimeTicks
	if rt <= 0 {
		if r, ok := numericInt64(m["RunTimeTicks"]); ok {
			rt = r
		}
	}
	var playedPct float64
	if progress.Played {
		playedPct = 100.0
	} else if rt > 0 && progress.PositionTicks > 0 {
		playedPct = math.Round((float64(progress.PositionTicks)/float64(rt))*10000) / 100
		if playedPct > 100 {
			playedPct = 100
		}
	}

	// Overlay top-level fields if this IS a UserData object
	if _, hasPlayPos := m["PlaybackPositionTicks"]; hasPlayPos {
		m["PlaybackPositionTicks"] = progress.PositionTicks
		m["Played"] = progress.Played
		m["IsFavorite"] = progress.IsFavorite
		if playedPct > 0 {
			m["PlayedPercentage"] = playedPct
		}
	}
	// Overlay nested UserData if present
	if ud, ok := m["UserData"].(map[string]any); ok {
		ud["PlaybackPositionTicks"] = progress.PositionTicks
		ud["Played"] = progress.Played
		ud["IsFavorite"] = progress.IsFavorite
		if playedPct > 0 {
			ud["PlayedPercentage"] = playedPct
		}
	}
}

// clearUpstreamUserData resets UserData fields to a clean state, preventing
// the upstream admin's watch history from leaking to non-admin users.
func clearUpstreamUserData(payload any) {
	m, ok := payload.(map[string]any)
	if !ok {
		return
	}
	// Top-level UserData fields (when payload IS a UserData object)
	if _, hasPlayPos := m["PlaybackPositionTicks"]; hasPlayPos {
		m["PlaybackPositionTicks"] = 0
		m["Played"] = false
		m["IsFavorite"] = false
		m["PlayedPercentage"] = 0
		delete(m, "LastPlayedDate")
	}
	// Nested UserData (when payload is an item with UserData sub-object)
	if ud, ok := m["UserData"].(map[string]any); ok {
		ud["PlaybackPositionTicks"] = 0
		ud["Played"] = false
		ud["IsFavorite"] = false
		ud["PlayedPercentage"] = 0
		delete(ud, "LastPlayedDate")
	}
}
