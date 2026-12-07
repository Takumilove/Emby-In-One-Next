package backend

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (a *App) handleAdminHistory(w http.ResponseWriter, r *http.Request) {
	if a.PlaybackHistory == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"summary": PlaybackHistorySummary{},
			"recent":  []any{},
			"users":   []any{},
			"servers": []any{},
		})
		return
	}

	limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	serverID := strings.TrimSpace(r.URL.Query().Get("serverId"))
	nowMs := time.Now().UnixMilli()

	summary, err := a.PlaybackHistory.Summary(nowMs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	recent, err := a.PlaybackHistory.ListRecent(limit, userID, serverID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	userStatsMap, err := a.PlaybackHistory.UserStats(nowMs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	serverStatsMap, err := a.PlaybackHistory.ServerStats(nowMs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	cfg := a.ConfigStore.Snapshot()
	serverNames := map[string]string{}
	onlineByID := map[string]bool{}
	if a.Upstream != nil {
		for _, c := range a.Upstream.Clients() {
			onlineByID[c.ID] = c.Online
		}
	}
	for _, u := range cfg.Upstream {
		serverNames[u.ID] = u.Name
	}

	userNames := map[string]string{}
	if a.Auth != nil {
		userNames[a.Auth.ProxyUserID()] = cfg.Admin.Username
	}
	if a.UserStore != nil {
		for _, u := range a.UserStore.List() {
			userNames[u.ID] = u.Username
		}
	}

	for i := range recent {
		if name, ok := serverNames[recent[i].ServerID]; ok && name != "" {
			recent[i].ServerName = name
		}
		if name, ok := userNames[recent[i].UserID]; ok && name != "" {
			recent[i].Username = name
		}
	}

	// 按配置顺序构建全部上游节点的保活与活跃统计
	serversOut := make([]ServerActivityStat, 0, len(cfg.Upstream))
	for _, u := range cfg.Upstream {
		item := ServerActivityStat{
			ServerID:           u.ID,
			ServerName:         u.Name,
			Online:             onlineByID[u.ID],
			AggregationEnabled: !u.AggregationDisabled,
			IdleDays:           -1,
		}
		if stat, ok := serverStatsMap[u.ID]; ok {
			item.Plays7d = stat.Plays7d
			item.Plays30d = stat.Plays30d
			item.TotalPlays = stat.TotalPlays
			item.LastPlayedAt = stat.LastPlayedAt
			item.LastItemName = stat.LastItemName
			item.LastUsername = stat.LastUsername
			if stat.LastPlayedAt > 0 {
				days := int((nowMs - stat.LastPlayedAt) / (24 * 60 * 60 * 1000))
				if days < 0 {
					days = 0
				}
				item.IdleDays = days
			}
		}
		serversOut = append(serversOut, item)
	}

	// 汇总管理员、全部普通用户及历史中曾存在过的账号活跃度
	mergedUsers := map[string]UserActivityStat{}
	if a.Auth != nil {
		adminID := a.Auth.ProxyUserID()
		mergedUsers[adminID] = UserActivityStat{
			UserID:   adminID,
			Username: cfg.Admin.Username,
			Role:     "admin",
		}
	}
	if a.UserStore != nil {
		for _, u := range a.UserStore.List() {
			mergedUsers[u.ID] = UserActivityStat{
				UserID:   u.ID,
				Username: u.Username,
				Role:     "user",
			}
		}
	}
	for uid, stat := range userStatsMap {
		base, exists := mergedUsers[uid]
		if !exists {
			base = UserActivityStat{
				UserID:   uid,
				Username: stat.Username,
				Role:     stat.Role,
			}
		}
		base.Plays7d = stat.Plays7d
		base.Plays30d = stat.Plays30d
		base.TotalPlays = stat.TotalPlays
		base.LastPlayedAt = stat.LastPlayedAt
		base.LastItemName = stat.LastItemName
		mergedUsers[uid] = base
	}
	usersOut := make([]UserActivityStat, 0, len(mergedUsers))
	for _, u := range mergedUsers {
		usersOut = append(usersOut, u)
	}
	sort.Slice(usersOut, func(i, j int) bool {
		if usersOut[i].LastPlayedAt != usersOut[j].LastPlayedAt {
			return usersOut[i].LastPlayedAt > usersOut[j].LastPlayedAt
		}
		if usersOut[i].Plays30d != usersOut[j].Plays30d {
			return usersOut[i].Plays30d > usersOut[j].Plays30d
		}
		return usersOut[i].Username < usersOut[j].Username
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"summary": summary,
		"recent":  recent,
		"users":   usersOut,
		"servers": serversOut,
	})
}

func (a *App) handleAdminHistoryClear(w http.ResponseWriter, r *http.Request) {
	if a.PlaybackHistory == nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
		return
	}
	if err := a.PlaybackHistory.Clear(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if a.Logger != nil {
		a.Logger.Infof("Playback history cleared by admin")
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}
