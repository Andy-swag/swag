package swag

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type QuotaWindow struct {
	Label         string  `json:"label"`
	WindowMinutes int     `json:"window_minutes"`
	UsedPct       float64 `json:"used_percent"`
	RemainPct     float64 `json:"remain_percent"`
	ResetsAt      int64   `json:"resets_at,omitempty"`
}

type SubscriptionQuota struct {
	ID           string        `json:"id"`
	AccountKey   string        `json:"account_key,omitempty"`
	AccountLabel string        `json:"account_label,omitempty"`
	Machine      string        `json:"machine"`
	Machines     []string      `json:"machines,omitempty"`
	Kind         string        `json:"kind"` // codex | claude | agy
	Title        string        `json:"title"`
	Plan         string        `json:"plan,omitempty"`
	Status       string        `json:"status"` // ready | low | exhausted | idle
	QuotaNote    string        `json:"quota_note,omitempty"`
	Windows      []QuotaWindow `json:"windows,omitempty"`
	Models       []string      `json:"models,omitempty"`
	Credits      string        `json:"credits,omitempty"`
	Sessions7d   int           `json:"sessions_7d"`
	LastUsedAt   time.Time     `json:"last_used_at,omitempty"`
}

var localQuotaCache = struct {
	sync.Mutex
	at   time.Time
	list []SubscriptionQuota
}{}

func windowLabel(mins int) string {
	switch {
	case mins <= 0:
		return "窗口"
	case mins < 60:
		return strconv.Itoa(mins) + " 分钟"
	case mins < 1440:
		return strconv.Itoa(mins/60) + " 小时"
	default:
		return strconv.Itoa(mins/1440) + "D"
	}
}

func maskEmail(email string) string {
	at := strings.IndexByte(email, '@')
	if at <= 1 {
		return email
	}
	keep := min(3, at)
	return email[:keep] + "***" + email[at:]
}

func readCodexAccountMeta(home string) (acctKey, acctLabel string) {
	root := envOr("CODEX_HOME", filepath.Join(home, ".codex"))
	b, err := os.ReadFile(filepath.Join(root, "auth.json"))
	if err != nil {
		return "", ""
	}
	var d struct {
		Tokens struct {
			AccountID string `json:"account_id"`
			IDToken   string `json:"id_token"`
		} `json:"tokens"`
	}
	if json.Unmarshal(b, &d) != nil {
		return "", ""
	}
	if d.Tokens.AccountID != "" {
		acctKey = "codex:" + d.Tokens.AccountID
	}
	if parts := strings.Split(d.Tokens.IDToken, "."); len(parts) == 3 {
		if raw, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var claims struct {
				Email string `json:"email"`
			}
			if json.Unmarshal(raw, &claims) == nil && claims.Email != "" {
				acctLabel = maskEmail(claims.Email)
				if acctKey == "" {
					acctKey = "codex:" + claims.Email
				}
			}
		}
	}
	return acctKey, acctLabel
}

func parseCodexLatestQuota(home string) *SubscriptionQuota {
	root := envOr("CODEX_HOME", filepath.Join(home, ".codex"))
	type fileMod struct {
		path string
		mod  time.Time
	}
	cutoff := time.Now().AddDate(0, 0, -7)
	var list []fileMod
	sessions7d := 0
	walkCodexRolloutsRecent(root, cutoff, func(f string, mod time.Time) bool {
		sessions7d++
		if len(list) < 24 {
			list = append(list, fileMod{path: f, mod: mod})
		}
		return true
	})
	if len(list) == 0 {
		// Fallback when all rollouts are older than 7d: inspect the newest few.
		walkCodexRolloutsRecent(root, time.Time{}, func(f string, mod time.Time) bool {
			list = append(list, fileMod{path: f, mod: mod})
			return len(list) < 8
		})
	}
	if len(list) == 0 {
		return nil
	}
	sort.Slice(list, func(i, j int) bool { return list[i].mod.After(list[j].mod) })

	type rlWindow struct {
		UsedPercent   float64 `json:"used_percent"`
		WindowMinutes int     `json:"window_minutes"`
		ResetsAt      int64   `json:"resets_at"`
	}
	type rlPayload struct {
		LimitID   string    `json:"limit_id"`
		LimitName string    `json:"limit_name"`
		PlanType  string    `json:"plan_type"`
		Primary   *rlWindow `json:"primary"`
		Secondary *rlWindow `json:"secondary"`
		Credits   *struct {
			Balance string `json:"balance"`
		} `json:"credits"`
	}

	limitsByID := map[string]*rlPayload{}
	modelSet := map[string]bool{}
	var latestAt time.Time
	maxScan := min(len(list), 12)
	for _, fm := range list[:maxScan] {
		f, err := os.Open(fm.path)
		if err != nil {
			continue
		}
		fileLimits := map[string]*rlPayload{}
		r := bufio.NewReaderSize(f, 256<<10)
		for {
			line, rerr := r.ReadBytes('\n')
			if len(line) > 0 {
				s := string(line)
				if strings.Contains(s, `"turn_context"`) {
					var tc struct {
						Payload struct {
							Model string `json:"model"`
						} `json:"payload"`
					}
					if json.Unmarshal(line, &tc) == nil && tc.Payload.Model != "" {
						modelSet[tc.Payload.Model] = true
					}
				}
				if strings.Contains(s, `"rate_limits"`) {
					var ev struct {
						Payload struct {
							RateLimits *rlPayload `json:"rate_limits"`
						} `json:"payload"`
					}
					if json.Unmarshal(line, &ev) == nil && ev.Payload.RateLimits != nil &&
						(ev.Payload.RateLimits.Primary != nil || ev.Payload.RateLimits.Secondary != nil || ev.Payload.RateLimits.PlanType != "") {
						lid := ev.Payload.RateLimits.LimitID
						if lid == "" {
							lid = "codex"
						}
						fileLimits[lid] = ev.Payload.RateLimits
					}
				}
			}
			if rerr != nil {
				break
			}
		}
		f.Close()
		for lid, rl := range fileLimits {
			if _, exists := limitsByID[lid]; !exists {
				limitsByID[lid] = rl
				if latestAt.IsZero() {
					latestAt = fm.mod
				}
			}
		}
	}

	acctKey, acctLabel := readCodexAccountMeta(home)
	if acctKey == "" {
		acctKey = "codex:default"
	}
	var models []string
	for m := range modelSet {
		models = append(models, m)
	}
	sort.Strings(models)

	q := &SubscriptionQuota{
		AccountKey:   acctKey,
		AccountLabel: acctLabel,
		Kind:         "codex",
		Title:        "Codex · GPT 订阅",
		Status:       "ready",
		Models:       models,
		Sessions7d:   sessions7d,
		LastUsedAt:   list[0].mod,
	}
	if !latestAt.IsZero() {
		q.LastUsedAt = latestAt
	}

	lids := make([]string, 0, len(limitsByID))
	for k := range limitsByID {
		lids = append(lids, k)
	}
	sort.Strings(lids)
	for _, lid := range lids {
		rl := limitsByID[lid]
		if q.Plan == "" && rl.PlanType != "" {
			q.Plan = rl.PlanType
		}
		prefix := "GPT"
		if rl.LimitName != "" {
			prefix = rl.LimitName
		} else if lid != "codex" {
			prefix = lid
		}
		addWin := func(w *rlWindow) {
			if w == nil {
				return
			}
			rem := 100.0 - w.UsedPercent
			if rem < 0 {
				rem = 0
			}
			q.Windows = append(q.Windows, QuotaWindow{
				Label:         prefix + " " + windowLabel(w.WindowMinutes),
				WindowMinutes: w.WindowMinutes,
				UsedPct:       w.UsedPercent,
				RemainPct:     rem,
				ResetsAt:      w.ResetsAt,
			})
		}
		addWin(rl.Primary)
		addWin(rl.Secondary)
		if q.Credits == "" && rl.Credits != nil && strings.TrimSpace(rl.Credits.Balance) != "" {
			if v, err := strconv.ParseFloat(rl.Credits.Balance, 64); err == nil {
				q.Credits = strconv.FormatFloat(v, 'f', 0, 64)
			} else {
				q.Credits = rl.Credits.Balance
			}
		}
	}
	sort.Slice(q.Windows, func(i, j int) bool { return q.Windows[i].WindowMinutes < q.Windows[j].WindowMinutes })
	for _, w := range q.Windows {
		if w.RemainPct <= 1 {
			q.Status = "exhausted"
			break
		}
		if w.RemainPct < 20 && q.Status == "ready" {
			q.Status = "low"
		}
	}
	return q
}

func detectAgyFamilies(home string) []string {
	bin := findBin("agy", home)
	if bin == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "models").Output()
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var fams []string
	for _, line := range strings.Split(string(out), "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			continue
		}
		label := strings.TrimSpace(parts[1])
		if i := strings.IndexByte(label, '('); i > 0 {
			label = strings.TrimSpace(label[:i])
		}
		if label != "" && !seen[label] {
			seen[label] = true
			fams = append(fams, label)
		}
	}
	return fams
}

type proxyUsageSnapshot struct {
	RemainPct *float64
	Summary   string
}

var proxyUsageCache = struct {
	sync.Mutex
	at   time.Time
	snap *proxyUsageSnapshot
}{}

func parseProxyUsageOutput(out string) *proxyUsageSnapshot {
	var resets, basicDesc string
	var remPct *float64
	unlimitedAdv := false
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if idx := strings.Index(line, "resets "); idx >= 0 {
			rest := strings.TrimSuffix(strings.TrimSpace(line[idx+7:]), ")")
			if len(rest) >= 16 && rest[4] == '-' {
				rest = rest[5:16]
			}
			resets = rest + " 重置"
		}
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[0] == "basic" && fields[2] == "/" {
			used, err1 := strconv.ParseFloat(fields[1], 64)
			total, err2 := strconv.ParseFloat(fields[3], 64)
			if err1 == nil && err2 == nil && total > 0 {
				rem := 100.0 * (1.0 - used/total)
				if rem < 0 {
					rem = 0
				}
				remPct = &rem
				left := int(total - used)
				if left < 0 {
					left = 0
				}
				basicDesc = "basic " + strconv.Itoa(left) + "/" + strconv.Itoa(int(total))
			}
		}
		if len(fields) >= 3 && fields[0] == "advanced" && strings.Contains(line, "unlimited") {
			unlimitedAdv = true
		}
	}
	if remPct == nil && resets == "" {
		return nil
	}
	var parts []string
	if basicDesc != "" {
		parts = append(parts, basicDesc)
	}
	if unlimitedAdv {
		parts = append(parts, "advanced 不限")
	}
	if resets != "" {
		parts = append(parts, resets)
	}
	return &proxyUsageSnapshot{RemainPct: remPct, Summary: strings.Join(parts, " · ")}
}

func cachedProxyUsage(fresh bool) *proxyUsageSnapshot {
	cmdStr := strings.TrimSpace(os.Getenv("SWAG_PROXY_USAGE_CMD"))
	if cmdStr == "" {
		return nil
	}
	proxyUsageCache.Lock()
	if !fresh && time.Since(proxyUsageCache.at) < 60*time.Second && proxyUsageCache.snap != nil {
		cp := *proxyUsageCache.snap
		proxyUsageCache.Unlock()
		return &cp
	}
	proxyUsageCache.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/sh", "-c", cmdStr).Output()
	if err != nil {
		return nil
	}
	snap := parseProxyUsageOutput(string(out))
	if snap != nil {
		proxyUsageCache.Lock()
		proxyUsageCache.at = time.Now()
		proxyUsageCache.snap = snap
		proxyUsageCache.Unlock()
	}
	return snap
}

func scanLocalQuotas(home string) []SubscriptionQuota {
	var out []SubscriptionQuota
	if cq := parseCodexLatestQuota(home); cq != nil {
		out = append(out, *cq)
	}
	cutoff := time.Now().AddDate(0, 0, -7)
	if findBin("claude", home) != "" {
		claudeRoot := envOr("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
		files, _ := filepath.Glob(filepath.Join(claudeRoot, "projects", "*", "*.jsonl"))
		n := 0
		var last time.Time
		for _, f := range files {
			if fi, err := os.Stat(f); err == nil {
				if fi.ModTime().After(last) {
					last = fi.ModTime()
				}
				if !fi.ModTime().Before(cutoff) {
					n++
				}
			}
		}
		if n > 0 || isFile(filepath.Join(home, ".claude", ".credentials.json")) {
			out = append(out, SubscriptionQuota{
				AccountKey: "claude:local",
				Kind:       "claude",
				Title:      "Claude Code",
				Plan:       "CLI",
				Status:     "ready",
				QuotaNote:  "Claude CLI 未开放本地剩余百分比接口",
				Sessions7d: n,
				LastUsedAt: last,
			})
		}
	}
	if findBin("agy", home) != "" || agyDesktopServer() != nil {
		brain := filepath.Join(home, ".gemini", "antigravity", "brain")
		entries, _ := os.ReadDir(brain)
		n := 0
		var last time.Time
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if fi, err := e.Info(); err == nil {
				if fi.ModTime().After(last) {
					last = fi.ModTime()
				}
				if !fi.ModTime().Before(cutoff) {
					n++
				}
			}
		}
		wins, note := probeAgyQuota(home)
		status := "ready"
		for _, w := range wins {
			if w.RemainPct <= 0 {
				status = "exhausted"
				break
			}
			if w.RemainPct < 20 && status == "ready" {
				status = "low"
			}
		}
		if len(wins) == 0 && note == "" {
			note = "未获取到 Gemini 实时窗口余量（展示可用模型族）"
		}
		out = append(out, SubscriptionQuota{
			AccountKey: "agy:gemini",
			Kind:       "agy",
			Title:      "Antigravity · Gemini",
			Plan:       "Gemini",
			Status:     status,
			QuotaNote:  note,
			Windows:    wins,
			Models:     detectAgyFamilies(home),
			Sessions7d: n,
			LastUsedAt: last,
		})
	}
	out = append(out, probePluginQuotas(home)...)
	return out
}

func parseAgyUsageJSON(raw []byte) ([]QuotaWindow, string) {
	trimmed := strings.TrimSpace(string(raw))
	if idx := strings.IndexByte(trimmed, '{'); idx > 0 {
		trimmed = trimmed[idx:]
	}
	var env struct {
		Status  string `json:"status"`
		Error   string `json:"error"`
		Command *struct {
			Data *struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						Name              string   `json:"name"`
						Window            string   `json:"window"`
						RemainingFraction *float64 `json:"remaining_fraction"`
						ResetTime         string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if json.Unmarshal([]byte(trimmed), &env) != nil {
		return nil, ""
	}
	if env.Command == nil || env.Command.Data == nil {
		if env.Error != "" {
			return nil, clip(env.Error, 120)
		}
		return nil, ""
	}
	var out []QuotaWindow
	for _, g := range env.Command.Data.Groups {
		gname := strings.TrimSpace(g.Name)
		for _, b := range g.Buckets {
			if b.RemainingFraction == nil {
				continue
			}
			rem := *b.RemainingFraction * 100
			if rem < 0 {
				rem = 0
			}
			if rem > 100 {
				rem = 100
			}
			bname := strings.TrimSpace(b.Name)
			if bname == "" {
				bname = strings.TrimSpace(b.Window)
			}
			label := bname
			if gname != "" && bname != "" {
				label = gname + " · " + bname
			} else if gname != "" {
				label = gname
			}
			var resetsAt int64
			if b.ResetTime != "" {
				if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil {
					resetsAt = t.Unix()
				}
			}
			out = append(out, QuotaWindow{
				Label:     label,
				UsedPct:   100 - rem,
				RemainPct: rem,
				ResetsAt:  resetsAt,
			})
		}
	}
	return out, ""
}

func probeAgyDesktopQuota() []QuotaWindow {
	ls := agyDesktopServer()
	if ls == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+ls.addr+agyService+"GetUserStatus", strings.NewReader("{}"))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("X-Codeium-Csrf-Token", ls.csrf)
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 2500 * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	var body struct {
		UserStatus struct {
			CascadeModelConfigData struct {
				ClientModelConfigs []struct {
					Label     string `json:"label"`
					QuotaInfo struct {
						RemainingFraction *float64 `json:"remainingFraction"`
						ResetTime         string   `json:"resetTime"`
					} `json:"quotaInfo"`
				} `json:"clientModelConfigs"`
			} `json:"cascadeModelConfigData"`
		} `json:"userStatus"`
	}
	if json.NewDecoder(resp.Body).Decode(&body) != nil {
		return nil
	}
	type groupKey struct {
		family string
		reset  string
	}
	seen := map[groupKey]bool{}
	var out []QuotaWindow
	for _, m := range body.UserStatus.CascadeModelConfigData.ClientModelConfigs {
		if m.QuotaInfo.RemainingFraction == nil {
			continue
		}
		fam := "Gemini"
		low := strings.ToLower(m.Label)
		switch {
		case strings.Contains(low, "claude"):
			fam = "Claude"
		case strings.Contains(low, "gemini 4"):
			fam = "Gemini 4"
		case strings.Contains(low, "gemini"):
			fam = "Gemini"
		default:
			continue
		}
		gk := groupKey{family: fam, reset: m.QuotaInfo.ResetTime}
		if seen[gk] {
			continue
		}
		seen[gk] = true
		rem := *m.QuotaInfo.RemainingFraction * 100
		if rem < 0 {
			rem = 0
		}
		if rem > 100 {
			rem = 100
		}
		var resetsAt int64
		if m.QuotaInfo.ResetTime != "" {
			if t, err := time.Parse(time.RFC3339, m.QuotaInfo.ResetTime); err == nil {
				resetsAt = t.Unix()
			}
		}
		out = append(out, QuotaWindow{
			Label:     fam + " · 5h",
			UsedPct:   100 - rem,
			RemainPct: rem,
			ResetsAt:  resetsAt,
		})
	}
	return out
}

func probeAgyQuota(home string) ([]QuotaWindow, string) {
	if wins := probeAgyDesktopQuota(); len(wins) > 0 {
		return wins, ""
	}
	bin := findBin("agy", home)
	if bin == "" {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "-p", "/usage", "--output-format", "json").Output()
	if len(out) > 0 {
		wins, note := parseAgyUsageJSON(out)
		if len(wins) > 0 || note != "" {
			return wins, note
		}
	}
	if err != nil {
		return nil, ""
	}
	return nil, ""
}

func probePluginQuotas(home string) []SubscriptionQuota {
	var out []SubscriptionQuota
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 1500 * time.Millisecond}
	for _, p := range listAgentPlugins(home) {
		if !pluginBinaryAvailable(p) || p.QuotaURL == "" {
			continue
		}
		resp, err := client.Get(p.QuotaURL)
		if err != nil {
			continue
		}
		var body struct {
			State  string `json:"state"`
			Models []struct {
				Model                string   `json:"model"`
				State                string   `json:"state"`
				PercentUsed          *float64 `json:"percentUsed"`
				EffectiveUsedPercent *float64 `json:"effectiveUsedPercent"`
				ResetAt              string   `json:"resetAt"`
			} `json:"models"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if decErr != nil || resp.StatusCode != 200 {
			continue
		}
		var wins []QuotaWindow
		var modelNames []string
		noLimit := 0
		for _, m := range body.Models {
			if m.Model != "" {
				modelNames = append(modelNames, m.Model)
			}
			if m.State == "no_limit" {
				noLimit++
			}
			used := m.EffectiveUsedPercent
			if used == nil {
				used = m.PercentUsed
			}
			if used != nil {
				rem := 100 - *used
				if rem < 0 {
					rem = 0
				}
				if rem > 100 {
					rem = 100
				}
				var resetsAt int64
				if m.ResetAt != "" {
					if t, err := time.Parse(time.RFC3339, m.ResetAt); err == nil {
						resetsAt = t.Unix()
					}
				}
				wins = append(wins, QuotaWindow{
					Label:     m.Model,
					UsedPct:   *used,
					RemainPct: rem,
					ResetsAt:  resetsAt,
				})
			}
		}
		note := ""
		if len(wins) == 0 {
			if noLimit > 0 {
				note = "当前通道无硬性周期上限（已就绪）"
			} else {
				note = "已在线（暂无周期用量记录）"
			}
		}
		status := "ready"
		for _, w := range wins {
			if w.RemainPct <= 0 {
				status = "exhausted"
				break
			}
			if w.RemainPct < 20 && status == "ready" {
				status = "low"
			}
		}
		out = append(out, SubscriptionQuota{
			AccountKey: "plugin:" + p.ID,
			Kind:       p.ID,
			Title:      p.Label,
			Plan:       "ACP",
			Status:     status,
			QuotaNote:  note,
			Windows:    wins,
			Models:     modelNames,
		})
	}
	return out
}

func (s *Server) localQuotasCached(fresh bool) []SubscriptionQuota {
	localQuotaCache.Lock()
	if !fresh && time.Since(localQuotaCache.at) < 60*time.Second && localQuotaCache.list != nil {
		cp := append([]SubscriptionQuota(nil), localQuotaCache.list...)
		localQuotaCache.Unlock()
		return cp
	}
	localQuotaCache.Unlock()
	list := scanLocalQuotas(s.home)
	localQuotaCache.Lock()
	localQuotaCache.at, localQuotaCache.list = time.Now(), list
	localQuotaCache.Unlock()
	return list
}

func (s *Server) nodeQuota(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"subscriptions": s.localQuotasCached(r.URL.Query().Has("fresh"))})
}

func mergeSubscriptionQuotas(raw []SubscriptionQuota) []SubscriptionQuota {
	byKey := map[string]*SubscriptionQuota{}
	var order []string
	for _, s := range raw {
		key := s.AccountKey
		if key == "" {
			key = s.Kind + ":" + s.Machine
		}
		cur, ok := byKey[key]
		if !ok {
			cp := s
			cp.ID = key
			cp.Machines = []string{s.Machine}
			byKey[key] = &cp
			order = append(order, key)
			continue
		}
		if s.Machine != "" && !contains(cur.Machines, s.Machine) {
			cur.Machines = append(cur.Machines, s.Machine)
		}
		cur.Sessions7d += s.Sessions7d
		if cur.AccountLabel == "" && s.AccountLabel != "" {
			cur.AccountLabel = s.AccountLabel
		}
		if cur.Plan == "" && s.Plan != "" {
			cur.Plan = s.Plan
		}
		for _, m := range s.Models {
			if !contains(cur.Models, m) {
				cur.Models = append(cur.Models, m)
			}
		}
		sort.Strings(cur.Models)
		if s.LastUsedAt.After(cur.LastUsedAt) {
			cur.LastUsedAt = s.LastUsedAt
			if len(s.Windows) > 0 {
				cur.Windows = s.Windows
				cur.Status = s.Status
				cur.QuotaNote = ""
			}
			if s.Credits != "" {
				cur.Credits = s.Credits
			}
		} else if len(cur.Windows) == 0 && len(s.Windows) > 0 {
			cur.Windows = s.Windows
			cur.Status = s.Status
			cur.QuotaNote = ""
		}
		if cur.Credits == "" && s.Credits != "" {
			cur.Credits = s.Credits
		}
	}
	out := make([]SubscriptionQuota, 0, len(order))
	for _, k := range order {
		sort.Strings(byKey[k].Machines)
		out = append(out, *byKey[k])
	}
	sort.Slice(out, func(i, j int) bool {
		rank := map[string]int{"codex": 0, "agy": 1, "claude": 2}
		if rank[out[i].Kind] != rank[out[j].Kind] {
			return rank[out[i].Kind] < rank[out[j].Kind]
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *Server) superQuota(w http.ResponseWriter, r *http.Request) {
	fresh := r.URL.Query().Has("fresh")
	machines := s.herdr.Machines()
	type mres struct {
		subs []SubscriptionQuota
	}
	ch := make(chan mres, len(machines))
	for _, m := range machines {
		go func(m Machine) {
			if m.Local {
				subs := s.localQuotasCached(fresh)
				for i := range subs {
					subs[i].Machine = m.Name
				}
				ch <- mres{subs: subs}
				return
			}
			if !m.Online {
				ch <- mres{}
				return
			}
			q := "/api/node/quota"
			if fresh {
				q += "?fresh=1"
			}
			var res struct {
				Subscriptions []SubscriptionQuota `json:"subscriptions"`
			}
			cctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			err := s.nodeJSON(cctx, m.ID, "GET", q, nil, &res)
			cancel()
			if err != nil {
				ch <- mres{}
				return
			}
			for i := range res.Subscriptions {
				res.Subscriptions[i].Machine = m.Name
			}
			ch <- mres{subs: res.Subscriptions}
		}(m)
	}
	var all []SubscriptionQuota
	for range machines {
		all = append(all, (<-ch).subs...)
	}
	poolView := maskPoolConfig(loadPoolConfig())
	if snap := cachedProxyUsage(fresh); snap != nil {
		if provs, ok := poolView["providers"].([]map[string]any); ok {
			for _, p := range provs {
				if base, _ := p["base_url"].(string); strings.Contains(base, "127.0.0.1") || strings.Contains(base, "localhost") {
					if rt, ok := p["runtime"].(ProviderRuntime); ok && rt.QuotaPct == nil {
						rt.QuotaPct = snap.RemainPct
						rt.QuotaReset = snap.Summary
						p["runtime"] = rt
					}
				}
			}
		}
	}
	writeJSON(w, 200, map[string]any{
		"subscriptions": mergeSubscriptionQuotas(all),
		"pool":          poolView,
	})
}
