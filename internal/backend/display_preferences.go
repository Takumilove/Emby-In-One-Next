package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// DisplayPreferencesStore 在共享 SQLite 中持久化每位用户在各客户端的界面显示偏好（首页布局、排序等）。
type DisplayPreferencesStore struct {
	db     *sqliteDB
	mu     sync.Mutex
	logger *Logger
}

// NewDisplayPreferencesStore 初始化 display_preferences 表。
func NewDisplayPreferencesStore(db *sqliteDB, logger *Logger) (*DisplayPreferencesStore, error) {
	if db == nil {
		return nil, fmt.Errorf("display_preferences: database is nil")
	}
	if err := db.exec(`
		CREATE TABLE IF NOT EXISTS display_preferences (
			user_id TEXT NOT NULL,
			prefs_id TEXT NOT NULL,
			client TEXT NOT NULL,
			payload TEXT NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (user_id, prefs_id, client)
		);
	`); err != nil {
		return nil, fmt.Errorf("display_preferences schema: %w", err)
	}
	return &DisplayPreferencesStore{db: db, logger: logger}, nil
}

func normalizePrefsKey(prefsID, client string) (string, string) {
	pid := strings.ToLower(strings.TrimSpace(prefsID))
	if pid == "" {
		pid = "usersettings"
	}
	cl := strings.ToLower(strings.TrimSpace(client))
	if cl == "" {
		cl = "default"
	}
	return pid, cl
}

// Get 读取指定用户与客户端的显示偏好配置。
func (s *DisplayPreferencesStore) Get(userID, prefsID, client string) (map[string]any, bool, error) {
	if s == nil || s.db == nil || userID == "" {
		return nil, false, nil
	}
	pid, cl := normalizePrefsKey(prefsID, client)

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getLocked(userID, pid, cl)
}

func (s *DisplayPreferencesStore) getLocked(userID, pid, cl string) (map[string]any, bool, error) {
	stmt, err := s.db.prepare(`SELECT payload FROM display_preferences WHERE user_id = ? AND prefs_id = ? AND client = ?`)
	if err != nil {
		return nil, false, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(userID, pid, cl); err != nil {
		return nil, false, err
	}
	hasRow, err := stmt.step()
	if err != nil {
		return nil, false, err
	}
	if !hasRow {
		return nil, false, nil
	}
	raw := stmt.columnText(0)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return nil, false, err
	}
	return decoded, true, nil
}

// Save 全量保存显示偏好配置。
func (s *DisplayPreferencesStore) Save(userID, prefsID, client string, payload map[string]any) error {
	if s == nil || s.db == nil || userID == "" {
		return nil
	}
	pid, cl := normalizePrefsKey(prefsID, client)
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.writeParams(`
		INSERT INTO display_preferences (user_id, prefs_id, client, payload, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(user_id, prefs_id, client) DO UPDATE SET
			payload = excluded.payload,
			updated_at = excluded.updated_at
	`, userID, pid, cl, string(encoded), now)
}

// MergePartial 对已有显示偏好做增量合并（包括 CustomPrefs 子键的更新与 nil 删除）。
func (s *DisplayPreferencesStore) MergePartial(userID, prefsID, client, rawPrefsID, rawClient string, patch map[string]any) error {
	if s == nil || s.db == nil || userID == "" {
		return nil
	}
	pid, cl := normalizePrefsKey(prefsID, client)

	s.mu.Lock()
	defer s.mu.Unlock()

	existing, found, err := s.getLocked(userID, pid, cl)
	if err != nil {
		return err
	}
	if !found || existing == nil {
		existing = defaultDisplayPreferences(rawPrefsID, rawClient)
	}
	for k, v := range patch {
		if k == "CustomPrefs" {
			patchCustom, ok := v.(map[string]any)
			if !ok {
				continue
			}
			curCustom, _ := existing["CustomPrefs"].(map[string]any)
			if curCustom == nil {
				curCustom = map[string]any{}
			}
			for ck, cv := range patchCustom {
				if cv == nil {
					delete(curCustom, ck)
				} else {
					curCustom[ck] = cv
				}
			}
			existing["CustomPrefs"] = curCustom
			continue
		}
		existing[k] = v
	}
	if existing["Id"] == nil || existing["Id"] == "" {
		existing["Id"] = rawPrefsID
	}
	if existing["Client"] == nil || existing["Client"] == "" {
		existing["Client"] = rawClient
	}

	encoded, err := json.Marshal(existing)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	return s.db.writeParams(`
		INSERT INTO display_preferences (user_id, prefs_id, client, payload, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(user_id, prefs_id, client) DO UPDATE SET
			payload = excluded.payload,
			updated_at = excluded.updated_at
	`, userID, pid, cl, string(encoded), now)
}

// DeleteUser 清理被删除用户的所有显示偏好数据。
func (s *DisplayPreferencesStore) DeleteUser(userID string) error {
	if s == nil || s.db == nil || userID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.writeParams(`DELETE FROM display_preferences WHERE user_id = ?`, userID)
}

func defaultDisplayPreferences(displayPrefsID, client string) map[string]any {
	if displayPrefsID == "" {
		displayPrefsID = "usersettings"
	}
	if client == "" {
		client = "default"
	}
	return map[string]any{
		"Id":                 displayPrefsID,
		"SortBy":             "SortName",
		"SortOrder":          "Ascending",
		"RememberIndexing":   false,
		"PrimaryImageHeight": 250,
		"PrimaryImageWidth":  250,
		"CustomPrefs":        map[string]any{},
		"ScrollDirection":    "Horizontal",
		"ShowBackdrop":       true,
		"RememberSorting":    false,
		"ShowSidebar":        false,
		"Client":             client,
	}
}

func extractDisplayPrefsClient(r *http.Request) string {
	for key, values := range r.URL.Query() {
		if strings.EqualFold(key, "client") && len(values) > 0 && strings.TrimSpace(values[0]) != "" {
			return strings.TrimSpace(values[0])
		}
	}
	if c := strings.TrimSpace(r.Header.Get("X-Emby-Client")); c != "" {
		return c
	}
	return "default"
}

func (a *App) handleDisplayPreferencesGet(w http.ResponseWriter, r *http.Request) {
	rawPrefsID := r.PathValue("displayPreferencesId")
	rawClient := extractDisplayPrefsClient(r)
	userID := a.clientFacingUserIDFor(r)

	if a.DisplayPrefs == nil || userID == "" {
		writeJSON(w, http.StatusOK, defaultDisplayPreferences(rawPrefsID, rawClient))
		return
	}
	prefs, found, err := a.DisplayPrefs.Get(userID, rawPrefsID, rawClient)
	if err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("读取 DisplayPreferences 失败: %v", err)
		}
		writeJSON(w, http.StatusOK, defaultDisplayPreferences(rawPrefsID, rawClient))
		return
	}
	if !found || prefs == nil {
		writeJSON(w, http.StatusOK, defaultDisplayPreferences(rawPrefsID, rawClient))
		return
	}
	if prefs["Id"] == nil || prefs["Id"] == "" {
		prefs["Id"] = rawPrefsID
	}
	if prefs["Client"] == nil || prefs["Client"] == "" {
		prefs["Client"] = rawClient
	}
	if prefs["CustomPrefs"] == nil {
		prefs["CustomPrefs"] = map[string]any{}
	}
	writeJSON(w, http.StatusOK, prefs)
}

func (a *App) handleDisplayPreferencesPost(w http.ResponseWriter, r *http.Request) {
	rawPrefsID := r.PathValue("displayPreferencesId")
	rawClient := extractDisplayPrefsClient(r)
	userID := a.clientFacingUserIDFor(r)

	var body map[string]any
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	if body == nil {
		body = map[string]any{}
	}
	if body["Id"] == nil || body["Id"] == "" {
		body["Id"] = rawPrefsID
	}
	if body["Client"] == nil || body["Client"] == "" {
		body["Client"] = rawClient
	}
	if body["CustomPrefs"] == nil {
		body["CustomPrefs"] = map[string]any{}
	}

	if a.DisplayPrefs != nil && userID != "" {
		if err := a.DisplayPrefs.Save(userID, rawPrefsID, rawClient, body); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleDisplayPreferencesPartial(w http.ResponseWriter, r *http.Request) {
	rawPrefsID := r.PathValue("displayPreferencesId")
	rawClient := extractDisplayPrefsClient(r)
	userID := a.clientFacingUserIDFor(r)

	var patch map[string]any
	if err := decodeJSONBody(r, &patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	if a.DisplayPrefs != nil && userID != "" {
		if err := a.DisplayPrefs.MergePartial(userID, rawPrefsID, rawClient, rawPrefsID, rawClient, patch); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
