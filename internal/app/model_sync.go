package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

var (
	modelsMu sync.RWMutex

	// officialHexNames 记录从 Google otAQ7b 实时同步的 HexID -> 官方显示名映射，
	// 供 extractUpstreamModel 动态反查，避免 Google 模型更名后判读错误。
	officialHexNames = map[string]string{
		hexFlashLite:       "Auto",
		hexFlash38:         "4 Hydrogen",
		hexPro31:           "4 Neon",
		hexArgon:           "4 Carbon",
		hexFlash36:         "3.6 Flash",
		"cf41b0e0dd7d53e5": "Auto",
	}
	officialHexLocked = map[string]bool{}
	officialModels    []OfficialModelItem

	acctCapsMu sync.RWMutex
	acctCaps   = map[int64]AccountCapabilities{}
)

// AccountCapabilities 记录单个账号经 otAQ7b 探针及真实调用反馈确认的可用模型能力。
type AccountCapabilities struct {
	AutoOnly        bool             `json:"auto_only"`
	HasCarbon       bool             `json:"has_carbon"`
	HasNeon         bool             `json:"has_neon"`
	LockedHexes     map[string]bool  `json:"locked_hexes,omitempty"`
	DowngradedUntil map[string]int64 `json:"downgraded_until,omitempty"`
	DowngradeStreak map[string]int   `json:"downgrade_streak,omitempty"`
	ProbedAt        int64            `json:"probed_at"`
}

func saveAccountCapabilities(acctID int64, items []OfficialModelItem) AccountCapabilities {
	hasManualModel := false
	hasCarbon := false
	hasNeon := false
	lockedHexes := map[string]bool{}
	for _, it := range items {
		if it.Locked {
			lockedHexes[it.HexID] = true
			continue
		}
		isAutoHex := it.HexID == hexFlashLite || it.HexID == "cf41b0e0dd7d53e5" || strings.EqualFold(strings.TrimSpace(it.Name), "Auto")
		if !isAutoHex {
			hasManualModel = true
		}
		switch it.HexID {
		case hexArgon:
			hasCarbon = true
		case hexPro31:
			hasNeon = true
		}
	}
	caps := AccountCapabilities{
		AutoOnly:    !hasManualModel,
		HasCarbon:   hasCarbon,
		HasNeon:     hasNeon,
		LockedHexes: lockedHexes,
		ProbedAt:    time.Now().Unix(),
	}
	acctCapsMu.Lock()
	acctCaps[acctID] = caps
	acctCapsMu.Unlock()

	if b, err := json.Marshal(caps); err == nil {
		_ = kvSet(fmt.Sprintf("cap_acct_%d", acctID), string(b))
	}
	return caps
}

func getAccountCapabilities(acctID int64) (AccountCapabilities, bool) {
	acctCapsMu.RLock()
	c, ok := acctCaps[acctID]
	acctCapsMu.RUnlock()
	if ok {
		return c, true
	}
	raw := kvGet(fmt.Sprintf("cap_acct_%d", acctID))
	if raw != "" {
		var parsed AccountCapabilities
		if json.Unmarshal([]byte(raw), &parsed) == nil && parsed.ProbedAt > 0 {
			acctCapsMu.Lock()
			acctCaps[acctID] = parsed
			acctCapsMu.Unlock()
			return parsed, true
		}
	}
	return AccountCapabilities{}, false
}

// accountSupportsModel 判断指定账号是否能在不触发静默降级的前提下承载该模型。
// 若为 Auto-only 受限账号（如仅有 Auto 选单、无 Helium/Neon/Carbon 的账号），
// 只允许用于无 Thinking、无媒体工具的 Auto / Flash 请求。
// 注意：otAQ7b 中的 item[7] (如 "Helium4p0") 是阶梯徽章标记而非“不可用”，
// 已出现在 Pro 账号选单中的 Helium / Neon 可以正常调度。
func accountSupportsModel(acctID int64, mc ModelConfig) bool {
	caps, ok := getAccountCapabilities(acctID)
	if !ok {
		return true
	}
	if until, downgraded := caps.DowngradedUntil[mc.HexID]; downgraded && time.Now().Unix() < until {
		return false
	}
	if !caps.AutoOnly {
		return true
	}
	if mc.Thinking || mc.Tool > 0 {
		return false
	}
	return mc.HexID == hexFlash36 || mc.HexID == hexFlashLite || mc.HexID == "cf41b0e0dd7d53e5"
}

// recordModelFeedback 根据每次真实请求的上游回传模型，自动学习并更新该账号的模型可用性：
// 若某个账号连续 2 次请求非 Flash-Lite 模型却被 Google 静默降级为 3.5 Flash-Lite，则自动冷却 5 分钟不再派发该模型。
func recordModelFeedback(acctID int64, requestedHex, upstreamModel string) {
	if acctID <= 0 || requestedHex == "" || upstreamModel == "" {
		return
	}
	if requestedHex == hexFlashLite || requestedHex == "cf41b0e0dd7d53e5" {
		return
	}
	isDowngraded := strings.Contains(upstreamModel, "3.5 Flash-Lite")

	acctCapsMu.Lock()
	caps := acctCaps[acctID]
	if isDowngraded {
		if caps.DowngradeStreak == nil {
			caps.DowngradeStreak = map[string]int{}
		}
		caps.DowngradeStreak[requestedHex]++
		if caps.DowngradeStreak[requestedHex] >= 2 {
			if caps.DowngradedUntil == nil {
				caps.DowngradedUntil = map[string]int64{}
			}
			caps.DowngradedUntil[requestedHex] = time.Now().Add(5 * time.Minute).Unix()
			logf("[models] 账号 #%d 连续 %d 次请求 %s 被上游降级为 %s，自动冷却该模型 5 分钟",
				acctID, caps.DowngradeStreak[requestedHex], requestedHex, upstreamModel)
		}
	} else {
		if caps.DowngradeStreak != nil {
			delete(caps.DowngradeStreak, requestedHex)
		}
		if caps.DowngradedUntil != nil {
			delete(caps.DowngradedUntil, requestedHex)
		}
	}
	acctCaps[acctID] = caps
	acctCapsMu.Unlock()
}

// GetOfficialModelsSnapshot 返回最近一次从 Google otAQ7b 同步的官方模型清单快照。
func GetOfficialModelsSnapshot() []OfficialModelItem {
	modelsMu.RLock()
	defer modelsMu.RUnlock()
	out := make([]OfficialModelItem, len(officialModels))
	copy(out, officialModels)
	return out
}

// OfficialModelItem 包含从 Google otAQ7b 返回的权威模型项
type OfficialModelItem struct {
	HexID    string `json:"hex_id"`
	Name     string `json:"name"`
	FullName string `json:"full_name"`
	Desc     string `json:"desc"`
	Mode     int    `json:"mode"`
	Locked   bool   `json:"locked"`
}

// sanitizeModelName 把 Google 官方返回的名称格式化成标准的 gemini-* 格式
func sanitizeModelName(desc, name string) string {
	s := strings.TrimSpace(desc)
	if s == "" {
		s = strings.TrimSpace(name)
	}
	s = strings.ToLower(s)
	// 替换空格为中划线：例如 "4 carbon" -> "gemini-4-carbon", "3.8 flash" -> "gemini-3.8-flash"
	s = strings.ReplaceAll(s, " ", "-")
	if !strings.HasPrefix(s, "gemini-") {
		s = "gemini-" + s
	}
	return s
}

// fetchModelsForAccount 向指定账号的 otAQ7b RPC 请求其模型列表。
func fetchModelsForAccount(acct CookieAccount) ([]OfficialModelItem, error) {
	cookie := acct.Cookie
	sapisid := extractSAPISID(cookie)
	if sapisid == "" {
		return nil, fmt.Errorf("账号 #%d 缺少 SAPISID", acct.ID)
	}

	proxyURL := proxyURLByID(acct.ProxyID)

	xsrf, err := getXSRF(cookie, proxyURL)
	if err != nil {
		return nil, fmt.Errorf("获取 XSRF 失败: %w", err)
	}

	freq, _ := json.Marshal([]interface{}{[]interface{}{[]interface{}{"otAQ7b", "[]", nil, "generic"}}})
	form := url.Values{}
	form.Set("f.req", string(freq))
	if xsrf != "" {
		form.Set("at", xsrf)
	}

	reqid := time.Now().UnixNano() % 1000000
	endpoint := fmt.Sprintf(
		"https://gemini.google.com/_/BardChatUi/data/batchexecute?rpcids=otAQ7b&bl=%s&hl=en&_reqid=%d&rt=c",
		currentBL(proxyURL), reqid,
	)

	headers := buildGeminiHeaders(cookie, sapisid, "")
	delete(headers, "x-goog-ext-525001261-jspb")

	status, _, body, err := uploadPost(endpoint, headers, []byte(form.Encode()), proxyURL)
	if err != nil {
		return nil, fmt.Errorf("请求 otAQ7b 失败: %w", err)
	}
	if status != 200 {
		return nil, fmt.Errorf("otAQ7b 返回 HTTP %d", status)
	}

	return parseOTAQ7bResponse(body)
}

// FetchOfficialModelsFromGoogle 向 gemini.google.com 的 otAQ7b RPC 实时请求官方最新模型列表，
// 并顺带探针更新池中各启用账号的能力标签（AutoOnly / Carbon / Neon）。
func FetchOfficialModelsFromGoogle() ([]OfficialModelItem, error) {
	accts := accountList()
	var bestItems []OfficialModelItem
	var lastErr error

	for _, a := range accts {
		if a.Status != "enabled" || a.Cookie == "" {
			continue
		}
		items, err := fetchModelsForAccount(a)
		if err != nil {
			lastErr = err
			continue
		}
		caps := saveAccountCapabilities(a.ID, items)
		if caps.AutoOnly {
			logf("[models] 账号 #%d (%s) 能力探针: Auto-only（仅限非思考 Hydrogen/Auto）", a.ID, a.Label)
		}
		if len(items) > len(bestItems) {
			bestItems = items
		}
	}

	if len(bestItems) > 0 {
		return bestItems, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("cookie 池中无可用账号，无法向 Google 探针官方模型")
}

// parseOTAQ7bResponse 解析 otAQ7b 原始响应并提取模型项
func parseOTAQ7bResponse(body []byte) ([]OfficialModelItem, error) {
	str := string(body)
	var targetInner string
	for _, line := range strings.Split(str, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, `[["wrb.fr"`) {
			var frames [][]interface{}
			if err := json.Unmarshal([]byte(line), &frames); err == nil && len(frames) > 0 {
				if len(frames[0]) > 2 {
					if innerStr, ok := frames[0][2].(string); ok {
						targetInner = innerStr
						break
					}
				}
			}
		}
	}

	if targetInner == "" {
		return nil, fmt.Errorf("otAQ7b 响应中未找到模型数据帧 (raw: %d bytes)", len(body))
	}

	var innerData []interface{}
	if err := json.Unmarshal([]byte(targetInner), &innerData); err != nil {
		return nil, fmt.Errorf("解析 innerData 失败: %w", err)
	}

	if len(innerData) <= 15 {
		return nil, fmt.Errorf("innerData 长度不足 16，未包含模型清单")
	}

	modelsList, ok := innerData[15].([]interface{})
	if !ok {
		return nil, fmt.Errorf("innerData[15] 不是数组格式")
	}

	var items []OfficialModelItem
	for _, m := range modelsList {
		arr, ok := m.([]interface{})
		if !ok || len(arr) < 2 {
			continue
		}

		hexID, _ := arr[0].(string)
		name, _ := arr[1].(string)
		desc := ""
		if len(arr) > 2 {
			desc, _ = arr[2].(string)
		}
		mode := 1
		if len(arr) > 4 {
			if f, ok := arr[4].(float64); ok {
				mode = int(f)
			}
		}
		locked := false
		if len(arr) > 7 {
			locked, _ = arr[7].(bool)
		}
		fullName := ""
		if len(arr) > 11 {
			fullName, _ = arr[11].(string)
		}

		if hexID != "" && name != "" {
			items = append(items, OfficialModelItem{
				HexID:    hexID,
				Name:     name,
				FullName: fullName,
				Desc:     desc,
				Mode:     mode,
				Locked:   locked,
			})
		}
	}

	return items, nil
}

// SyncOfficialModels 从 Google 实时同步官方模型列表，并更新系统 Models 映射
func SyncOfficialModels() ([]string, error) {
	items, err := FetchOfficialModelsFromGoogle()
	if err != nil {
		return nil, err
	}

	modelsMu.Lock()
	defer modelsMu.Unlock()

	// 从默认内置模型基底出发，保证基础模型、媒体工具等永不丢失
	newModels := cloneDefaultModels()
	newHexNames := map[string]string{
		hexFlash36:         "3.6 Flash",
		"cf41b0e0dd7d53e5": "Auto",
	}
	newHexLocked := map[string]bool{}

	for _, item := range items {
		baseID := sanitizeModelName(item.Desc, item.Name)
		desc := item.Desc
		if desc == "" {
			desc = item.Name
		}

		newHexNames[item.HexID] = desc
		newHexLocked[item.HexID] = item.Locked

		baseMC := ModelConfig{
			HexID:    item.HexID,
			Mode:     item.Mode,
			Desc:     desc,
			Thinking: false,
		}
		newModels[baseID] = baseMC

		thinkingMC := ModelConfig{
			HexID:    item.HexID,
			Mode:     item.Mode,
			Desc:     desc + " with extended thinking",
			Thinking: true,
		}
		thinkingID := baseID + "-thinking"
		newModels[thinkingID] = thinkingMC

		// 针对已知官方 HexID 显式绑定标准别名，避免 Google UI 文案变动导致别名失效
		switch item.HexID {
		case hexFlash38:
			newModels["gemini-3.8-flash"] = baseMC
			newModels["gemini-3.8-flash-thinking"] = thinkingMC
			newModels["gemini-3.7-flash"] = baseMC
			newModels["gemini-3.7-flash-thinking"] = thinkingMC
		case hexPro31:
			newModels["gemini-3.1-pro"] = baseMC
			newModels["gemini-3.1-pro-thinking"] = thinkingMC
		case hexFlashLite:
			newModels["gemini-3.5-flash-lite"] = baseMC
			newModels["gemini-3.5-flash-lite-thinking"] = thinkingMC
			newModels["gemini-auto"] = baseMC
			newModels["gemini-auto-thinking"] = thinkingMC
		case hexArgon:
			newModels["gemini-4-argon"] = baseMC
			newModels["gemini-argon"] = baseMC
			newModels["gemini-4-argon-thinking"] = thinkingMC
			newModels["gemini-argon-thinking"] = thinkingMC
		}
	}

	// 补充通用别名映射
	if v, ok := newModels["gemini-4-carbon"]; ok {
		newModels["gemini-carbon"] = v
	}
	if v, ok := newModels["gemini-4-carbon-thinking"]; ok {
		newModels["gemini-carbon-thinking"] = v
	}

	Models = newModels
	officialHexNames = newHexNames
	officialHexLocked = newHexLocked
	officialModels = items
	var updatedNames []string
	for k := range Models {
		updatedNames = append(updatedNames, k)
	}
	logf("[models] 官方模型清单已实时同步更新 (共 %d 个模型): %v", len(updatedNames), updatedNames)
	return updatedNames, nil
}

// startModelAutoSync 定期（每 1 小时）在后台探查 Google 是否更新了官方模型
func startModelAutoSync() {
	go func() {
		// 启动后立即后台同步一次官方模型与账号能力
		if _, err := SyncOfficialModels(); err != nil {
			logf("[models] 首次启动模型自动同步跳过: %v", err)
		}

		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			if _, err := SyncOfficialModels(); err != nil {
				logf("[models] 定期模型自动同步检测: %v", err)
			}
		}
	}()
}

// handleAdminModelsRefresh 后台一键刷新官方模型 API: POST /admin/api/models/refresh
func handleAdminModelsRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}

	names, err := SyncOfficialModels()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, 200, map[string]interface{}{
		"ok":      true,
		"models":  names,
		"count":   len(names),
		"message": fmt.Sprintf("已成功从 Google 实时同步官方最新模型清单 (共 %d 个)", len(names)),
	})
}
