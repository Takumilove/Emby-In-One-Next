package backend

import (
	"net/http"
	"strings"
)

func (a *App) handleAdminUAList(w http.ResponseWriter, r *http.Request) {
	if a.UALibrary == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"recent":   []any{},
			"resident": []any{},
		})
		return
	}
	recent, resident := a.UALibrary.Snapshot()
	cfg := a.ConfigStore.Snapshot()

	type bindingRef struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	bindingsByProfile := map[string][]bindingRef{}
	for _, u := range cfg.Upstream {
		if u.SpoofClient == "resident" && u.UAProfileID != "" {
			bindingsByProfile[u.UAProfileID] = append(bindingsByProfile[u.UAProfileID], bindingRef{
				ID:   u.ID,
				Name: u.Name,
			})
		}
	}

	residentOut := make([]map[string]any, 0, len(resident))
	for _, item := range resident {
		bindings := bindingsByProfile[item.ID]
		if bindings == nil {
			bindings = []bindingRef{}
		}
		residentOut = append(residentOut, map[string]any{
			"id":             item.ID,
			"name":           item.Name,
			"userAgent":      item.UserAgent,
			"client":         item.Client,
			"clientVersion":  item.ClientVersion,
			"deviceName":     item.DeviceName,
			"deviceId":       item.DeviceID,
			"accept":         item.Accept,
			"acceptLanguage": item.AcceptLanguage,
			"capturedAt":     item.CapturedAt,
			"createdAt":      item.CreatedAt,
			"updatedAt":      item.UpdatedAt,
			"bindings":       bindings,
		})
	}
	if recent == nil {
		recent = []RecentUACapture{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"recent":   recent,
		"resident": residentOut,
	})
}

func (a *App) handleAdminUAResidentCreate(w http.ResponseWriter, r *http.Request) {
	if a.UALibrary == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "UA 身份库不可用"})
		return
	}
	var body struct {
		RecentID       string `json:"recentId"`
		Name           string `json:"name"`
		UserAgent      string `json:"userAgent"`
		Client         string `json:"client"`
		ClientVersion  string `json:"clientVersion"`
		DeviceName     string `json:"deviceName"`
		DeviceID       string `json:"deviceId"`
		Accept         string `json:"accept"`
		AcceptLanguage string `json:"acceptLanguage"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}

	var (
		profile *ResidentUAProfile
		err     error
	)
	if strings.TrimSpace(body.RecentID) != "" {
		profile, err = a.UALibrary.CreateResidentFromRecent(strings.TrimSpace(body.RecentID), body.Name)
	} else {
		profile, err = a.UALibrary.CreateResidentManual(body.Name, UAIdentityFields{
			UserAgent:      body.UserAgent,
			Client:         body.Client,
			ClientVersion:  body.ClientVersion,
			DeviceName:     body.DeviceName,
			DeviceID:       body.DeviceID,
			Accept:         body.Accept,
			AcceptLanguage: body.AcceptLanguage,
		})
	}
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, profile)
}

func (a *App) handleAdminUAResidentUpdate(w http.ResponseWriter, r *http.Request) {
	if a.UALibrary == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "UA 身份库不可用"})
		return
	}
	id := r.PathValue("id")
	var body struct {
		Name           *string `json:"name"`
		RecentID       string  `json:"recentId"`
		UserAgent      *string `json:"userAgent"`
		Client         *string `json:"client"`
		ClientVersion  *string `json:"clientVersion"`
		DeviceName     *string `json:"deviceName"`
		DeviceID       *string `json:"deviceId"`
		Accept         *string `json:"accept"`
		AcceptLanguage *string `json:"acceptLanguage"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}

	var manualFields *UAIdentityFields
	if body.RecentID == "" && (body.UserAgent != nil || body.Client != nil || body.ClientVersion != nil ||
		body.DeviceName != nil || body.DeviceID != nil || body.Accept != nil || body.AcceptLanguage != nil) {
		existing, ok := a.UALibrary.GetResident(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "未找到指定的常驻身份"})
			return
		}
		f := existing.UAIdentityFields
		if body.UserAgent != nil {
			f.UserAgent = *body.UserAgent
		}
		if body.Client != nil {
			f.Client = *body.Client
		}
		if body.ClientVersion != nil {
			f.ClientVersion = *body.ClientVersion
		}
		if body.DeviceName != nil {
			f.DeviceName = *body.DeviceName
		}
		if body.DeviceID != nil {
			f.DeviceID = *body.DeviceID
		}
		if body.Accept != nil {
			f.Accept = *body.Accept
		}
		if body.AcceptLanguage != nil {
			f.AcceptLanguage = *body.AcceptLanguage
		}
		manualFields = &f
	}

	updated, headersChanged, err := a.UALibrary.UpdateResident(id, body.Name, body.RecentID, manualFields)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}

	// 请求头内容变化时仅重连绑定了该常驻身份的上游节点
	if headersChanged {
		cfg := a.ConfigStore.Snapshot()
		var affected []string
		for _, u := range cfg.Upstream {
			if u.SpoofClient == "resident" && u.UAProfileID == id {
				affected = append(affected, u.ID)
			}
		}
		if len(affected) > 0 {
			go a.reconnectUpstreamIDs(affected)
		}
	}
	writeJSON(w, http.StatusOK, updated)
}

func (a *App) handleAdminUAResidentDelete(w http.ResponseWriter, r *http.Request) {
	if a.UALibrary == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "UA 身份库不可用"})
		return
	}
	id := r.PathValue("id")
	cfg := a.ConfigStore.Snapshot()
	var boundNames []string
	for _, u := range cfg.Upstream {
		if u.SpoofClient == "resident" && u.UAProfileID == id {
			boundNames = append(boundNames, u.Name)
		}
	}
	if len(boundNames) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "该常驻身份正在被服务器使用，请先解除绑定: " + strings.Join(boundNames, ", "),
			"servers": boundNames,
		})
		return
	}
	if err := a.UALibrary.DeleteResident(id); err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminUAResidentAssignments(w http.ResponseWriter, r *http.Request) {
	if a.UALibrary == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "UA 身份库不可用"})
		return
	}
	id := r.PathValue("id")
	if _, ok := a.UALibrary.GetResident(id); !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "未找到指定的常驻身份"})
		return
	}
	var body struct {
		ServerIDs []string `json:"serverIds"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}

	cfg := a.ConfigStore.Snapshot()
	existingIDs := make(map[string]bool, len(cfg.Upstream))
	for _, u := range cfg.Upstream {
		existingIDs[u.ID] = true
	}
	selected := make(map[string]bool, len(body.ServerIDs))
	for _, sid := range body.ServerIDs {
		if !existingIDs[sid] {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "未知的上游服务器 ID: " + sid})
			return
		}
		selected[sid] = true
	}

	nextCfg := cfg
	nextCfg.Upstream = append([]UpstreamConfig(nil), cfg.Upstream...)
	var affected []string
	for i := range nextCfg.Upstream {
		u := &nextCfg.Upstream[i]
		wasBound := u.SpoofClient == "resident" && u.UAProfileID == id
		wantBound := selected[u.ID]
		if wantBound && !wasBound {
			u.SpoofClient = "resident"
			u.UAProfileID = id
			affected = append(affected, u.ID)
		} else if !wantBound && wasBound {
			u.SpoofClient = "passthrough"
			u.UAProfileID = ""
			affected = append(affected, u.ID)
		}
	}

	if err := a.commitConfigSettingsOnly(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if len(affected) > 0 {
		go a.reconnectUpstreamIDs(affected)
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "reconnected": affected})
}

func (a *App) reconnectUpstreamIDs(ids []string) {
	if a.Upstream == nil {
		return
	}
	for _, id := range ids {
		a.Upstream.ReconnectByID(id)
	}
}
