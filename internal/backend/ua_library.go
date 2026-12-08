package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const maxRecentUACaptures = 10

// UAIdentityFields 描述完整的一组客户端身份请求头字段。
type UAIdentityFields struct {
	UserAgent      string `json:"userAgent"`
	Client         string `json:"client"`
	ClientVersion  string `json:"clientVersion"`
	DeviceName     string `json:"deviceName"`
	DeviceID       string `json:"deviceId"`
	Accept         string `json:"accept"`
	AcceptLanguage string `json:"acceptLanguage"`
}

// RecentUACapture 记录最近采集到的真实客户端身份。
type RecentUACapture struct {
	ID string `json:"id"`
	UAIdentityFields
	CapturedAt string `json:"capturedAt"`
}

// ResidentUAProfile 表示由管理员维护、可绑定到多台上游的常驻身份。
type ResidentUAProfile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	UAIdentityFields
	CapturedAt string `json:"capturedAt,omitempty"`
	CreatedAt  string `json:"createdAt"`
	UpdatedAt  string `json:"updatedAt"`
}

type uaLibrarySnapshot struct {
	Version    int                 `json:"version"`
	AutoSeeded bool                `json:"autoSeeded"`
	Recent     []RecentUACapture   `json:"recent"`
	Resident   []ResidentUAProfile `json:"resident"`
}

// UALibraryService 管理最近采集历史与常驻客户端身份库，并在 data/ua-library.json 持久化。
type UALibraryService struct {
	mu         sync.RWMutex
	path       string
	logger     *Logger
	autoSeeded bool
	recent     []RecentUACapture
	resident   []ResidentUAProfile
}

// NewUALibraryService 初始化 UA 身份库并从磁盘加载历史数据。
func NewUALibraryService(dataDir string, logger *Logger) *UALibraryService {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = defaultDataDir()
	}
	svc := &UALibraryService{
		path:   filepath.Join(dataDir, "ua-library.json"),
		logger: logger,
	}
	if err := svc.load(); err != nil && logger != nil {
		logger.Warnf("加载 UA 身份库失败，将使用空库启动: %v", err)
	}
	return svc
}

// ToHeader 将常驻身份转换为出站 HTTP 请求头。
func (p *ResidentUAProfile) ToHeader() http.Header {
	headers := http.Header{}
	if p == nil {
		return headers
	}
	setIfNotEmpty := func(k, v string) {
		if v != "" {
			headers.Set(k, v)
		}
	}
	setIfNotEmpty("User-Agent", p.UserAgent)
	setIfNotEmpty("X-Emby-Client", p.Client)
	setIfNotEmpty("X-Emby-Client-Version", p.ClientVersion)
	setIfNotEmpty("X-Emby-Device-Name", p.DeviceName)
	setIfNotEmpty("X-Emby-Device-Id", p.DeviceID)
	setIfNotEmpty("Accept", p.Accept)
	setIfNotEmpty("Accept-Language", p.AcceptLanguage)
	return headers
}

func extractUAIdentityFields(headers http.Header) UAIdentityFields {
	normalized := normalizeCapturedHeaders(headers)
	return UAIdentityFields{
		UserAgent:      strings.TrimSpace(normalized.Get("User-Agent")),
		Client:         strings.TrimSpace(normalized.Get("X-Emby-Client")),
		ClientVersion:  strings.TrimSpace(normalized.Get("X-Emby-Client-Version")),
		DeviceName:     strings.TrimSpace(normalized.Get("X-Emby-Device-Name")),
		DeviceID:       strings.TrimSpace(normalized.Get("X-Emby-Device-Id")),
		Accept:         strings.TrimSpace(normalized.Get("Accept")),
		AcceptLanguage: strings.TrimSpace(normalized.Get("Accept-Language")),
	}
}

func sanitizeUAIdentityFields(fields UAIdentityFields) UAIdentityFields {
	return UAIdentityFields{
		UserAgent:      strings.TrimSpace(fields.UserAgent),
		Client:         strings.TrimSpace(fields.Client),
		ClientVersion:  strings.TrimSpace(fields.ClientVersion),
		DeviceName:     strings.TrimSpace(fields.DeviceName),
		DeviceID:       strings.TrimSpace(fields.DeviceID),
		Accept:         strings.TrimSpace(fields.Accept),
		AcceptLanguage: strings.TrimSpace(fields.AcceptLanguage),
	}
}

func uaFingerprint(f UAIdentityFields) string {
	return strings.Join([]string{
		f.UserAgent, f.Client, f.ClientVersion, f.DeviceName, f.DeviceID, f.Accept, f.AcceptLanguage,
	}, "\x00")
}

func defaultResidentName(f UAIdentityFields) string {
	parts := make([]string, 0, 2)
	if f.Client != "" {
		parts = append(parts, f.Client)
	}
	if f.DeviceName != "" {
		parts = append(parts, f.DeviceName)
	}
	if len(parts) > 0 {
		return strings.Join(parts, " - ")
	}
	return "默认常驻身份"
}

// RecordCapture 记录已认证账号使用真实客户端登录时的完整身份；按 7 字段指纹去重最多保留 10 条，首次采集时自动种子化一条常驻身份。
func (s *UALibraryService) RecordCapture(headers http.Header) {
	if s == nil {
		return
	}
	normalized := normalizeCapturedHeaders(headers)
	if !isRealClientIdentity(normalized) {
		return
	}
	fields := extractUAIdentityFields(normalized)
	if fields.UserAgent == "" && fields.Client == "" && fields.DeviceID == "" {
		return
	}
	now := nowRFC3339()
	fp := uaFingerprint(fields)

	s.mu.Lock()
	defer s.mu.Unlock()

	filtered := make([]RecentUACapture, 0, len(s.recent)+1)
	newID := randomHex(8)
	for _, item := range s.recent {
		if uaFingerprint(item.UAIdentityFields) == fp {
			newID = item.ID
			continue
		}
		filtered = append(filtered, item)
	}
	entry := RecentUACapture{
		ID:               newID,
		UAIdentityFields: fields,
		CapturedAt:       now,
	}
	s.recent = append([]RecentUACapture{entry}, filtered...)
	if len(s.recent) > maxRecentUACaptures {
		s.recent = s.recent[:maxRecentUACaptures]
	}

	if !s.autoSeeded && len(s.resident) == 0 {
		s.resident = append(s.resident, ResidentUAProfile{
			ID:               randomHex(8),
			Name:             defaultResidentName(fields),
			UAIdentityFields: fields,
			CapturedAt:       now,
			CreatedAt:        now,
			UpdatedAt:        now,
		})
		s.autoSeeded = true
	}

	if err := s.saveLocked(); err != nil && s.logger != nil {
		s.logger.Warnf("保存 UA 采集记录失败: %v", err)
	}
}

// Snapshot 返回最近采集列表与常驻身份列表的只读拷贝。
func (s *UALibraryService) Snapshot() ([]RecentUACapture, []ResidentUAProfile) {
	if s == nil {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	recent := append([]RecentUACapture(nil), s.recent...)
	resident := append([]ResidentUAProfile(nil), s.resident...)
	return recent, resident
}

// GetResident 按 ID 查询常驻身份副本。
func (s *UALibraryService) GetResident(id string) (*ResidentUAProfile, bool) {
	if s == nil || strings.TrimSpace(id) == "" {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.resident {
		if s.resident[i].ID == id {
			cp := s.resident[i]
			return &cp, true
		}
	}
	return nil, false
}

// CreateResidentFromRecent 将一条最近采集记录保存为常驻身份。
func (s *UALibraryService) CreateResidentFromRecent(recentID, name string) (*ResidentUAProfile, error) {
	if s == nil {
		return nil, errors.New("UA library unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var target *RecentUACapture
	for i := range s.recent {
		if s.recent[i].ID == recentID {
			target = &s.recent[i]
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("recent capture %s not found", recentID)
	}
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		trimmedName = defaultResidentName(target.UAIdentityFields)
	}
	now := nowRFC3339()
	profile := ResidentUAProfile{
		ID:               randomHex(8),
		Name:             trimmedName,
		UAIdentityFields: target.UAIdentityFields,
		CapturedAt:       target.CapturedAt,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	s.resident = append(s.resident, profile)
	if err := s.saveLocked(); err != nil {
		s.resident = s.resident[:len(s.resident)-1]
		return nil, err
	}
	cp := profile
	return &cp, nil
}

// CreateResidentManual 手动创建一条常驻身份。
func (s *UALibraryService) CreateResidentManual(name string, fields UAIdentityFields) (*ResidentUAProfile, error) {
	if s == nil {
		return nil, errors.New("UA library unavailable")
	}
	trimmedName := strings.TrimSpace(name)
	cleanFields := sanitizeUAIdentityFields(fields)
	if trimmedName == "" {
		return nil, errors.New("常驻身份名称不能为空")
	}
	if cleanFields.UserAgent == "" {
		return nil, errors.New("User-Agent 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := nowRFC3339()
	profile := ResidentUAProfile{
		ID:               randomHex(8),
		Name:             trimmedName,
		UAIdentityFields: cleanFields,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	s.resident = append(s.resident, profile)
	if err := s.saveLocked(); err != nil {
		s.resident = s.resident[:len(s.resident)-1]
		return nil, err
	}
	cp := profile
	return &cp, nil
}

// UpdateResident 更新常驻身份的名称，或使用指定最近采集记录/手动字段替换其请求头内容。
func (s *UALibraryService) UpdateResident(id string, name *string, recentID string, fields *UAIdentityFields) (*ResidentUAProfile, bool, error) {
	if s == nil {
		return nil, false, errors.New("UA library unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i := range s.resident {
		if s.resident[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, false, fmt.Errorf("resident profile %s not found", id)
	}

	prev := s.resident[idx]
	next := prev
	headersChanged := false

	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return nil, false, errors.New("常驻身份名称不能为空")
		}
		next.Name = trimmed
	}
	if strings.TrimSpace(recentID) != "" {
		var foundRecent *RecentUACapture
		for i := range s.recent {
			if s.recent[i].ID == recentID {
				foundRecent = &s.recent[i]
				break
			}
		}
		if foundRecent == nil {
			return nil, false, fmt.Errorf("recent capture %s not found", recentID)
		}
		if uaFingerprint(next.UAIdentityFields) != uaFingerprint(foundRecent.UAIdentityFields) {
			headersChanged = true
		}
		next.UAIdentityFields = foundRecent.UAIdentityFields
		next.CapturedAt = foundRecent.CapturedAt
	} else if fields != nil {
		cleanFields := sanitizeUAIdentityFields(*fields)
		if cleanFields.UserAgent == "" {
			return nil, false, errors.New("User-Agent 不能为空")
		}
		if uaFingerprint(next.UAIdentityFields) != uaFingerprint(cleanFields) {
			headersChanged = true
		}
		next.UAIdentityFields = cleanFields
	}

	next.UpdatedAt = nowRFC3339()
	s.resident[idx] = next
	if err := s.saveLocked(); err != nil {
		s.resident[idx] = prev
		return nil, false, err
	}
	cp := next
	return &cp, headersChanged, nil
}

// DeleteResident 删除指定的常驻身份（调用方需先检查绑定关系）。
func (s *UALibraryService) DeleteResident(id string) error {
	if s == nil {
		return errors.New("UA library unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i := range s.resident {
		if s.resident[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("resident profile %s not found", id)
	}
	prev := append([]ResidentUAProfile(nil), s.resident...)
	s.resident = append(s.resident[:idx], s.resident[idx+1:]...)
	if err := s.saveLocked(); err != nil {
		s.resident = prev
		return err
	}
	return nil
}

func (s *UALibraryService) load() error {
	if s == nil || strings.TrimSpace(s.path) == "" {
		return nil
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	chmodPrivate(s.path)
	if len(raw) == 0 {
		return nil
	}
	var snap uaLibrarySnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.autoSeeded = snap.AutoSeeded
	s.recent = snap.Recent
	s.resident = snap.Resident
	return nil
}

func (s *UALibraryService) saveLocked() error {
	if s == nil || strings.TrimSpace(s.path) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	snap := uaLibrarySnapshot{
		Version:    1,
		AutoSeeded: s.autoSeeded,
		Recent:     s.recent,
		Resident:   s.resident,
	}
	encoded, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(s.path, encoded, PrivateFileMode())
}
