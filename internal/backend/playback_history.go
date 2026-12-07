package backend

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	playbackHistoryMaxRows       = 2000
	playbackHistoryMergeWindowMs = 30 * 60 * 1000
	playbackHistory7dMs          = 7 * 24 * 60 * 60 * 1000
	playbackHistory30dMs         = 30 * 24 * 60 * 60 * 1000
)

// PlaybackHistoryEntry 表示一条真实播放会话记录（覆盖管理员和普通用户）。
type PlaybackHistoryEntry struct {
	ID            int64  `json:"id"`
	SessionKey    string `json:"sessionKey"`
	UserID        string `json:"userId"`
	Username      string `json:"username"`
	UserRole      string `json:"userRole"`
	ServerID      string `json:"serverId"`
	ServerName    string `json:"serverName"`
	VirtualItemID string `json:"virtualItemId"`
	ItemName      string `json:"itemName"`
	SeriesName    string `json:"seriesName"`
	ItemType      string `json:"itemType"`
	Client        string `json:"client"`
	DeviceName    string `json:"deviceName"`
	IP            string `json:"ip"`
	PlayMethod    string `json:"playMethod"`
	PositionTicks int64  `json:"positionTicks"`
	RuntimeTicks  int64  `json:"runtimeTicks"`
	StartedAt     int64  `json:"startedAt"`
	LastActiveAt  int64  `json:"lastActiveAt"`
}

// PlaybackHistorySummary 汇总近期全局观影指标。
type PlaybackHistorySummary struct {
	TotalPlays      int `json:"totalPlays"`
	Plays7d         int `json:"plays7d"`
	Plays30d        int `json:"plays30d"`
	ActiveUsers7d   int `json:"activeUsers7d"`
	ActiveServers7d int `json:"activeServers7d"`
}

// UserActivityStat 统计单个用户的观影活跃度。
type UserActivityStat struct {
	UserID       string `json:"userId"`
	Username     string `json:"username"`
	Role         string `json:"role"`
	Plays7d      int    `json:"plays7d"`
	Plays30d     int    `json:"plays30d"`
	TotalPlays   int    `json:"totalPlays"`
	LastPlayedAt int64  `json:"lastPlayedAt"`
	LastItemName string `json:"lastItemName"`
}

// ServerActivityStat 统计单台上游服务器的真实播放活跃度，用于保活参考。
type ServerActivityStat struct {
	ServerID           string `json:"serverId"`
	ServerName         string `json:"serverName"`
	Online             bool   `json:"online"`
	AggregationEnabled bool   `json:"aggregationEnabled"`
	Plays7d            int    `json:"plays7d"`
	Plays30d           int    `json:"plays30d"`
	TotalPlays         int    `json:"totalPlays"`
	LastPlayedAt       int64  `json:"lastPlayedAt"`
	IdleDays           int    `json:"idleDays"`
	LastItemName       string `json:"lastItemName"`
	LastUsername       string `json:"lastUsername"`
}

// PlaybackHistoryStore 基于共享 SQLite 持久化真实播放记录。
type PlaybackHistoryStore struct {
	db     *sqliteDB
	mu     sync.Mutex
	logger *Logger
}

// NewPlaybackHistoryStore 初始化 playback_history 表及索引。
func NewPlaybackHistoryStore(db *sqliteDB, logger *Logger) (*PlaybackHistoryStore, error) {
	if db == nil {
		return nil, fmt.Errorf("playback_history: database is nil")
	}
	if err := db.exec(`
		CREATE TABLE IF NOT EXISTS playback_history (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_key TEXT NOT NULL,
			user_id TEXT NOT NULL,
			username TEXT NOT NULL DEFAULT '',
			user_role TEXT NOT NULL DEFAULT 'user',
			server_id TEXT NOT NULL,
			server_name TEXT NOT NULL DEFAULT '',
			virtual_item_id TEXT NOT NULL,
			item_name TEXT NOT NULL DEFAULT '',
			series_name TEXT NOT NULL DEFAULT '',
			item_type TEXT NOT NULL DEFAULT '',
			client TEXT NOT NULL DEFAULT '',
			device_name TEXT NOT NULL DEFAULT '',
			ip TEXT NOT NULL DEFAULT '',
			play_method TEXT NOT NULL DEFAULT '',
			position_ticks INTEGER NOT NULL DEFAULT 0,
			runtime_ticks INTEGER NOT NULL DEFAULT 0,
			started_at INTEGER NOT NULL,
			last_active_at INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_playback_history_active ON playback_history(last_active_at DESC);
		CREATE INDEX IF NOT EXISTS idx_playback_history_user ON playback_history(user_id, last_active_at DESC);
		CREATE INDEX IF NOT EXISTS idx_playback_history_server ON playback_history(server_id, last_active_at DESC);
	`); err != nil {
		return nil, fmt.Errorf("playback_history schema: %w", err)
	}
	return &PlaybackHistoryStore{db: db, logger: logger}, nil
}

// RecordPlayback 记录或合并一条播放事件；同一会话与影片在 30 分钟窗口内合并更新。
func (s *PlaybackHistoryStore) RecordPlayback(entry *PlaybackHistoryEntry) error {
	if s == nil || s.db == nil || entry == nil {
		return nil
	}
	now := entry.LastActiveAt
	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	startedAt := entry.StartedAt
	if startedAt <= 0 {
		startedAt = now
	}
	windowStart := now - playbackHistoryMergeWindowMs

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.db.withWriteTx(func() error {
		var existingID int64
		stmt, err := s.db.prepare(`
			SELECT id FROM playback_history
			WHERE session_key = ? AND virtual_item_id = ? AND server_id = ? AND last_active_at >= ?
			ORDER BY last_active_at DESC, id DESC
			LIMIT 1
		`)
		if err != nil {
			return err
		}
		if err := stmt.bindAll(entry.SessionKey, entry.VirtualItemID, entry.ServerID, windowStart); err != nil {
			stmt.finalize()
			return err
		}
		hasRow, err := stmt.step()
		if hasRow && err == nil {
			existingID = stmt.columnInt64(0)
		}
		stmt.finalize()
		if err != nil {
			return err
		}

		if existingID > 0 {
			return s.db.execParams(`
				UPDATE playback_history SET
					username = CASE WHEN ? != '' THEN ? ELSE username END,
					user_role = CASE WHEN ? != '' THEN ? ELSE user_role END,
					server_name = CASE WHEN ? != '' THEN ? ELSE server_name END,
					item_name = CASE WHEN ? != '' THEN ? ELSE item_name END,
					series_name = CASE WHEN ? != '' THEN ? ELSE series_name END,
					item_type = CASE WHEN ? != '' THEN ? ELSE item_type END,
					client = CASE WHEN ? != '' THEN ? ELSE client END,
					device_name = CASE WHEN ? != '' THEN ? ELSE device_name END,
					ip = CASE WHEN ? != '' THEN ? ELSE ip END,
					play_method = CASE WHEN ? != '' THEN ? ELSE play_method END,
					position_ticks = ?,
					runtime_ticks = CASE WHEN ? > 0 THEN ? ELSE runtime_ticks END,
					last_active_at = CASE WHEN ? > last_active_at THEN ? ELSE last_active_at END
				WHERE id = ?
			`,
				entry.Username, entry.Username,
				entry.UserRole, entry.UserRole,
				entry.ServerName, entry.ServerName,
				entry.ItemName, entry.ItemName,
				entry.SeriesName, entry.SeriesName,
				entry.ItemType, entry.ItemType,
				entry.Client, entry.Client,
				entry.DeviceName, entry.DeviceName,
				entry.IP, entry.IP,
				entry.PlayMethod, entry.PlayMethod,
				entry.PositionTicks,
				entry.RuntimeTicks, entry.RuntimeTicks,
				now, now,
				existingID,
			)
		}

		if err := s.db.execParams(`
			INSERT INTO playback_history (
				session_key, user_id, username, user_role, server_id, server_name,
				virtual_item_id, item_name, series_name, item_type,
				client, device_name, ip, play_method,
				position_ticks, runtime_ticks, started_at, last_active_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			entry.SessionKey, entry.UserID, entry.Username, entry.UserRole, entry.ServerID, entry.ServerName,
			entry.VirtualItemID, entry.ItemName, entry.SeriesName, entry.ItemType,
			entry.Client, entry.DeviceName, entry.IP, entry.PlayMethod,
			entry.PositionTicks, entry.RuntimeTicks, startedAt, now,
		); err != nil {
			return err
		}

		return s.db.execParams(`
			DELETE FROM playback_history
			WHERE id NOT IN (
				SELECT id FROM playback_history
				ORDER BY last_active_at DESC, id DESC
				LIMIT ?
			)
		`, playbackHistoryMaxRows)
	})
}

// ListRecent 按最近活跃时间倒序查询播放历史，可选按用户与上游过滤。
func (s *PlaybackHistoryStore) ListRecent(limit int, userID, serverID string) ([]PlaybackHistoryEntry, error) {
	if s == nil || s.db == nil {
		return []PlaybackHistoryEntry{}, nil
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	var conds []string
	var args []any
	if uid := strings.TrimSpace(userID); uid != "" {
		conds = append(conds, "user_id = ?")
		args = append(args, uid)
	}
	if sid := strings.TrimSpace(serverID); sid != "" {
		conds = append(conds, "server_id = ?")
		args = append(args, sid)
	}
	whereClause := ""
	if len(conds) > 0 {
		whereClause = "WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)

	s.mu.Lock()
	defer s.mu.Unlock()

	query := fmt.Sprintf(`
		SELECT id, session_key, user_id, username, user_role, server_id, server_name,
			virtual_item_id, item_name, series_name, item_type,
			client, device_name, ip, play_method,
			position_ticks, runtime_ticks, started_at, last_active_at
		FROM playback_history
		%s
		ORDER BY last_active_at DESC, id DESC
		LIMIT ?
	`, whereClause)
	stmt, err := s.db.prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(args...); err != nil {
		return nil, err
	}

	entries := []PlaybackHistoryEntry{}
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			break
		}
		entries = append(entries, PlaybackHistoryEntry{
			ID:            stmt.columnInt64(0),
			SessionKey:    stmt.columnText(1),
			UserID:        stmt.columnText(2),
			Username:      stmt.columnText(3),
			UserRole:      stmt.columnText(4),
			ServerID:      stmt.columnText(5),
			ServerName:    stmt.columnText(6),
			VirtualItemID: stmt.columnText(7),
			ItemName:      stmt.columnText(8),
			SeriesName:    stmt.columnText(9),
			ItemType:      stmt.columnText(10),
			Client:        stmt.columnText(11),
			DeviceName:    stmt.columnText(12),
			IP:            stmt.columnText(13),
			PlayMethod:    stmt.columnText(14),
			PositionTicks: stmt.columnInt64(15),
			RuntimeTicks:  stmt.columnInt64(16),
			StartedAt:     stmt.columnInt64(17),
			LastActiveAt:  stmt.columnInt64(18),
		})
	}
	return entries, nil
}

// Summary 返回全局播放汇总数据。
func (s *PlaybackHistoryStore) Summary(nowMs int64) (PlaybackHistorySummary, error) {
	if s == nil || s.db == nil {
		return PlaybackHistorySummary{}, nil
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	cutoff7d := nowMs - playbackHistory7dMs
	cutoff30d := nowMs - playbackHistory30dMs

	s.mu.Lock()
	defer s.mu.Unlock()

	stmt, err := s.db.prepare(`
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN last_active_at >= ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN last_active_at >= ? THEN 1 ELSE 0 END), 0),
			COUNT(DISTINCT CASE WHEN last_active_at >= ? THEN user_id END),
			COUNT(DISTINCT CASE WHEN last_active_at >= ? THEN server_id END)
		FROM playback_history
	`)
	if err != nil {
		return PlaybackHistorySummary{}, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(cutoff7d, cutoff30d, cutoff7d, cutoff7d); err != nil {
		return PlaybackHistorySummary{}, err
	}
	hasRow, err := stmt.step()
	if err != nil || !hasRow {
		return PlaybackHistorySummary{}, err
	}
	return PlaybackHistorySummary{
		TotalPlays:      stmt.columnInt(0),
		Plays7d:         stmt.columnInt(1),
		Plays30d:        stmt.columnInt(2),
		ActiveUsers7d:   stmt.columnInt(3),
		ActiveServers7d: stmt.columnInt(4),
	}, nil
}

// UserStats 返回以 user_id 为键的用户活跃度聚合统计。
func (s *PlaybackHistoryStore) UserStats(nowMs int64) (map[string]*UserActivityStat, error) {
	out := map[string]*UserActivityStat{}
	if s == nil || s.db == nil {
		return out, nil
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	cutoff7d := nowMs - playbackHistory7dMs
	cutoff30d := nowMs - playbackHistory30dMs

	s.mu.Lock()
	defer s.mu.Unlock()

	// 按最近活跃时间倒序遍历，首次遇到的用户行即为最近一条播放条目
	stmt, err := s.db.prepare(`
		SELECT user_id, username, user_role, item_name, series_name, last_active_at
		FROM playback_history
		ORDER BY last_active_at DESC, id DESC
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()

	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			break
		}
		uid := stmt.columnText(0)
		uname := stmt.columnText(1)
		role := stmt.columnText(2)
		itemName := stmt.columnText(3)
		seriesName := stmt.columnText(4)
		lastActive := stmt.columnInt64(5)

		displayTitle := formatHistoryDisplayTitle(itemName, seriesName)
		stat, exists := out[uid]
		if !exists {
			stat = &UserActivityStat{
				UserID:       uid,
				Username:     uname,
				Role:         role,
				LastPlayedAt: lastActive,
				LastItemName: displayTitle,
			}
			out[uid] = stat
		}
		stat.TotalPlays++
		if lastActive >= cutoff7d {
			stat.Plays7d++
		}
		if lastActive >= cutoff30d {
			stat.Plays30d++
		}
	}
	return out, nil
}

// ServerStats 返回以 server_id 为键的上游播放活跃度聚合统计。
func (s *PlaybackHistoryStore) ServerStats(nowMs int64) (map[string]*ServerActivityStat, error) {
	out := map[string]*ServerActivityStat{}
	if s == nil || s.db == nil {
		return out, nil
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	cutoff7d := nowMs - playbackHistory7dMs
	cutoff30d := nowMs - playbackHistory30dMs

	s.mu.Lock()
	defer s.mu.Unlock()

	stmt, err := s.db.prepare(`
		SELECT server_id, server_name, item_name, series_name, username, last_active_at
		FROM playback_history
		ORDER BY last_active_at DESC, id DESC
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()

	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			break
		}
		sid := stmt.columnText(0)
		sname := stmt.columnText(1)
		itemName := stmt.columnText(2)
		seriesName := stmt.columnText(3)
		uname := stmt.columnText(4)
		lastActive := stmt.columnInt64(5)

		displayTitle := formatHistoryDisplayTitle(itemName, seriesName)
		stat, exists := out[sid]
		if !exists {
			stat = &ServerActivityStat{
				ServerID:     sid,
				ServerName:   sname,
				LastPlayedAt: lastActive,
				LastItemName: displayTitle,
				LastUsername: uname,
			}
			out[sid] = stat
		}
		stat.TotalPlays++
		if lastActive >= cutoff7d {
			stat.Plays7d++
		}
		if lastActive >= cutoff30d {
			stat.Plays30d++
		}
	}
	return out, nil
}

// Clear 清空全部播放历史记录。
func (s *PlaybackHistoryStore) Clear() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.writeParams(`DELETE FROM playback_history`)
}

func formatHistoryDisplayTitle(itemName, seriesName string) string {
	if seriesName != "" && itemName != "" && seriesName != itemName {
		return seriesName + " · " + itemName
	}
	if itemName != "" {
		return itemName
	}
	return seriesName
}
