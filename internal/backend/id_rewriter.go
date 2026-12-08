package backend

import "strings"

var simpleIDFields = map[string]struct{}{
	"Id":                    {},
	"ItemId":                {},
	"ParentId":              {},
	"SeriesId":              {},
	"SeasonId":              {},
	"MediaSourceId":         {},
	"PlaylistItemId":        {},
	"DisplayPreferencesId":  {},
	"ParentLogoItemId":      {},
	"ParentBackdropItemId":  {},
	"ParentThumbItemId":     {},
	"ChannelId":             {},
	"AlbumId":               {},
	"ArtistId":              {},
	"PlaylistId":            {},
	"CollectionId":          {},
	"BoxSetId":              {},
	"ThemeSongId":           {},
	"ThemeVideoId":          {},
	"InternalId":            {},
	"TopParentId":           {},
	"BaseItemId":            {},
	"CollectionItemId":      {},
	"LiveStreamId":          {},
	"LibraryItemId":         {},
	"PresentationUniqueKey": {},
	"RemoteId":              {},
	"StreamId":              {},
}

func rewriteResponseIDs(value any, serverID string, idStore *IDStore, proxyServerID, proxyUserID string) any {
	switch typed := value.(type) {
	case []any:
		for i := range typed {
			typed[i] = rewriteResponseIDs(typed[i], serverID, idStore, proxyServerID, proxyUserID)
		}
		return typed
	case map[string]any:
		for key, raw := range typed {
			switch key {
			case "ServerId":
				if _, ok := raw.(string); ok {
					typed[key] = proxyServerID
				}
				continue
			case "UserId":
				if text, ok := raw.(string); ok {
					if proxyUserID != "" {
						typed[key] = proxyUserID
					} else if text != "" {
						typed[key] = idStore.GetOrCreateVirtualID(text, serverID)
					}
				}
				continue
			case "SessionId", "PlaySessionId":
				if text, ok := raw.(string); ok && text != "" {
					typed[key] = idStore.GetOrCreateVirtualID(text, serverID)
				}
				continue
			case "ImageTags", "BackdropImageTags", "ParentBackdropImageTags", "ImageBlurHashes":
				continue
			case "UserData":
				if block, ok := raw.(map[string]any); ok {
					if itemID, ok := block["ItemId"].(string); ok && itemID != "" {
						block["ItemId"] = idStore.GetOrCreateVirtualID(itemID, serverID)
					}
				}
				// The UserData block carries a single ID field (ItemId); recursing into it would
				// rewrite the virtual ID we just minted a second time (Node reference does the same).
				continue
			}

			if _, ok := simpleIDFields[key]; ok {
				if text, ok := raw.(string); ok && text != "" && text != "0" {
					typed[key] = idStore.GetOrCreateVirtualID(text, serverID)
				}
				continue
			}

			if key == "Trickplay" {
				if block, ok := raw.(map[string]any); ok {
					rewritten := map[string]any{}
					for oldKey, blockValue := range block {
						rewritten[idStore.GetOrCreateVirtualID(oldKey, serverID)] = blockValue
					}
					typed[key] = rewritten
				}
				continue
			}

			typed[key] = rewriteResponseIDs(raw, serverID, idStore, proxyServerID, proxyUserID)
		}
		recordItemImageTags(typed, "", serverID, idStore)
		return typed
	default:
		return value
	}
}

// recordItemImageTags 将响应条目中的图片 tag 与其所属虚拟 ID、来源服务器记录到内存路由表。
func recordItemImageTags(item map[string]any, fallbackVirtualID string, serverID string, idStore *IDStore) {
	if item == nil || idStore == nil || serverID == "" {
		return
	}
	selfID, _ := item["Id"].(string)
	if selfID == "" {
		selfID = fallbackVirtualID
	}
	if selfID == "" {
		selfID, _ = item["ItemId"].(string)
	}
	if selfID != "" {
		if imageTags, ok := item["ImageTags"].(map[string]any); ok {
			for _, rawTag := range imageTags {
				if tag, ok := rawTag.(string); ok && tag != "" {
					idStore.RecordImageTag(selfID, tag, serverID)
				}
			}
		}
		for _, sliceKey := range []string{"BackdropImageTags", "ScreenshotImageTags"} {
			if tags, ok := item[sliceKey].([]any); ok {
				for _, rawTag := range tags {
					if tag, ok := rawTag.(string); ok && tag != "" {
						idStore.RecordImageTag(selfID, tag, serverID)
					}
				}
			}
		}
		if primaryTag, ok := item["PrimaryImageTag"].(string); ok && primaryTag != "" {
			idStore.RecordImageTag(selfID, primaryTag, serverID)
		}
	}

	// 单集或子条目常携带父级/剧集/专辑的虚拟 ID 与对应图片 tag，一并建表
	for _, pair := range [][2]string{
		{"SeriesId", "SeriesPrimaryImageTag"},
		{"ParentLogoItemId", "ParentLogoImageTag"},
		{"ParentThumbItemId", "ParentThumbImageTag"},
		{"AlbumId", "AlbumPrimaryImageTag"},
		{"ChannelId", "ChannelPrimaryImageTag"},
	} {
		targetID, _ := item[pair[0]].(string)
		tag, _ := item[pair[1]].(string)
		if targetID != "" && tag != "" {
			idStore.RecordImageTag(targetID, tag, serverID)
		}
	}
	if parentBackdropID, ok := item["ParentBackdropItemId"].(string); ok && parentBackdropID != "" {
		if tags, ok := item["ParentBackdropImageTags"].([]any); ok {
			for _, rawTag := range tags {
				if tag, ok := rawTag.(string); ok && tag != "" {
					idStore.RecordImageTag(parentBackdropID, tag, serverID)
				}
			}
		}
	}
}

func rewriteIDQueryValues(values map[string][]string, idStore *IDStore) (map[string][]string, string, bool) {
	return rewriteIDQueryValuesForServer(values, idStore, "")
}

// rewriteIDQueryValuesForServer 将查询参数中的虚拟 ID 重写为上游原始 ID；
// 当指定了 preferredServerID 且虚拟 ID 在该服存在多源实例时，优先使用该服对应的原始 ID。
func rewriteIDQueryValuesForServer(values map[string][]string, idStore *IDStore, preferredServerID string) (map[string][]string, string, bool) {
	if values == nil {
		return map[string][]string{}, "", false
	}
	out := map[string][]string{}
	serverID := ""
	serverDetected := false
	for key, rawValues := range values {
		cloned := append([]string(nil), rawValues...)
		for i, raw := range cloned {
			if _, ok := simpleIDFields[key]; ok || key == "PlaySessionId" || key == "SessionId" || strings.EqualFold(key, "MediaSourceId") {
				if resolved := idStore.ResolveVirtualID(raw); resolved != nil {
					origID := resolved.OriginalID
					resolvedServerID := resolved.ServerID
					if preferredServerID != "" {
						if preferredOrig, ok := originalIDForServer(resolved, preferredServerID); ok {
							origID = preferredOrig
							resolvedServerID = preferredServerID
						}
					}
					cloned[i] = origID
					if !serverDetected {
						serverID = resolvedServerID
						serverDetected = true
					}
				}
			}
		}
		out[key] = cloned
	}
	return out, serverID, serverDetected
}

func originalIDForServer(resolved *ResolvedID, serverID string) (string, bool) {
	if resolved == nil || serverID == "" {
		return "", false
	}
	if resolved.ServerID == serverID {
		return resolved.OriginalID, true
	}
	for _, other := range resolved.OtherInstances {
		if other.ServerID == serverID {
			return other.OriginalID, true
		}
	}
	return "", false
}
