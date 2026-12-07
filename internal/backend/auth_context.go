package backend

import (
	"context"
	"net/http"
	"strings"
)

type requestContextKey struct{}

type RequestContext struct {
	Headers    http.Header
	ProxyToken string
	ProxyUser  *tokenInfo
	// LegacyProxyUserID is the single global virtual user ID that older responses
	// handed to every client. It is kept only so requests that still carry it are
	// recognised as the current user; the identity of the request itself always
	// comes from ProxyUser.
	LegacyProxyUserID string
	// Identifiers is the read-only signing/registration view for this request. It
	// is built once and shared by the identity predicates.
	Identifiers *IdentifierLookup
}

func (a *App) withContext(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := extractToken(r)
		var proxyUser *tokenInfo
		if token != "" {
			proxyUser = a.Auth.ValidateToken(token)
			// 普通用户每次请求实时核对启用状态与允许访问的服务器列表
			if proxyUser != nil && proxyUser.Role == "user" && a.UserStore != nil {
				enabled, allowedServers, found := a.UserStore.LiveGrants(proxyUser.UserID)
				if !found || !enabled {
					proxyUser = nil
				} else {
					proxyUser.AllowedServers = allowedServers
				}
			}
		}
		ctx := context.WithValue(r.Context(), requestContextKey{}, &RequestContext{
			Headers:           r.Header.Clone(),
			ProxyToken:        token,
			ProxyUser:         proxyUser,
			LegacyProxyUserID: a.Auth.ProxyUserID(),
			Identifiers:       a.newRequestIdentifierLookup(),
		})
		next(w, r.WithContext(ctx))
	}
}

func (a *App) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if reqCtx := requestContextFrom(r.Context()); reqCtx == nil || reqCtx.ProxyUser == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "Authentication required"})
			return
		}
		next(w, r)
	}
}

func (a *App) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reqCtx := requestContextFrom(r.Context())
		if reqCtx == nil || reqCtx.ProxyUser == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "Authentication required"})
			return
		}
		if reqCtx.ProxyUser.Role != "admin" {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "需要管理员权限"})
			return
		}
		next(w, r)
	}
}

func requestContextFrom(ctx context.Context) *RequestContext {
	reqCtx, _ := ctx.Value(requestContextKey{}).(*RequestContext)
	return reqCtx
}

// isServerAggregationEnabled 判断指定上游节点是否开启参与聚合。
func (a *App) isServerAggregationEnabled(serverID string) bool {
	if serverID == "" || a.ConfigStore == nil {
		return true
	}
	cfg := a.ConfigStore.Snapshot()
	for _, u := range cfg.Upstream {
		if u.ID == serverID {
			return !u.AggregationDisabled
		}
	}
	return true
}

// isServerAuthorizedOnly 仅校验用户对该上游节点的访问授权（不检查聚合开关），用于清理已在途会话。
func (a *App) isServerAuthorizedOnly(reqCtx *RequestContext, serverID string) bool {
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return false
	}
	if len(reqCtx.ProxyUser.AllowedServers) == 0 {
		return true
	}
	for _, id := range reqCtx.ProxyUser.AllowedServers {
		if id == serverID {
			return true
		}
	}
	return false
}

// allowedClients returns only the online upstream clients that the
// current user is permitted to access and that participate in aggregation.
func (a *App) allowedClients(reqCtx *RequestContext) []*UpstreamClient {
	all := a.Upstream.OnlineClients()
	if reqCtx == nil || reqCtx.ProxyUser == nil {
		return nil
	}
	var allowed map[string]bool
	if len(reqCtx.ProxyUser.AllowedServers) > 0 {
		allowed = make(map[string]bool, len(reqCtx.ProxyUser.AllowedServers))
		for _, id := range reqCtx.ProxyUser.AllowedServers {
			allowed[id] = true
		}
	}
	filtered := make([]*UpstreamClient, 0, len(all))
	for _, c := range all {
		if !a.isServerAggregationEnabled(c.ID) {
			continue
		}
		if allowed == nil || allowed[c.ID] {
			filtered = append(filtered, c)
		}
	}
	return filtered
}

// isServerAllowed checks whether the current user is allowed to access the
// upstream server with the given ID and whether that server participates in aggregation.
func (a *App) isServerAllowed(reqCtx *RequestContext, serverID string) bool {
	return a.isServerAuthorizedOnly(reqCtx, serverID) && a.isServerAggregationEnabled(serverID)
}

// requireServerAccess writes a 403 response and returns false when the current
// user is not allowed to access the upstream server that owns resolved.
// A nil resolution returns true so each caller keeps its own not-found response.
func (a *App) requireServerAccess(w http.ResponseWriter, r *http.Request, resolved *routeResolution) bool {
	if resolved == nil || a.isServerAllowed(requestContextFrom(r.Context()), resolved.ServerID) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
	return false
}

func extractToken(r *http.Request) string {
	if token := r.Header.Get("X-Emby-Token"); token != "" {
		return token
	}
	if token := r.URL.Query().Get("api_key"); token != "" {
		return token
	}
	if token := r.URL.Query().Get("ApiKey"); token != "" {
		return token
	}
	for _, headerName := range []string{"X-Emby-Authorization", "Authorization"} {
		if auth := r.Header.Get(headerName); auth != "" {
			if token := extractTokenFromAuthHeader(auth); token != "" {
				return token
			}
		}
	}
	return ""
}

func extractTokenFromAuthHeader(header string) string {
	for _, marker := range []string{"Token=\"", "Token=", "token=\"", "token="} {
		idx := strings.Index(header, marker)
		if idx < 0 {
			continue
		}
		rest := header[idx+len(marker):]
		if marker == "Token=\"" || marker == "token=\"" {
			if end := strings.Index(rest, "\""); end >= 0 {
				return rest[:end]
			}
		}
		end := strings.IndexAny(rest, ", ")
		if end >= 0 {
			return rest[:end]
		}
		return rest
	}
	return ""
}
