package ops

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"

	"wb2api/internal/realm"
	"wb2api/internal/upstream/custom"
)

// ParseTextLines parses plain-text line-oriented account imports such as
// "https://host----sk-xxxx" (with optional third field "----remark"). When
// forcedRealm is a custom channel with a default base URL, bare API key lines
// are also accepted.
func ParseTextLines(raw []byte, forcedRealm string) ([]Row, bool) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")))
	if len(trimmed) == 0 {
		return nil, false
	}
	// JSON documents start with '{' or '['.
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return nil, false
	}
	forced := strings.ToLower(strings.TrimSpace(forcedRealm))
	customInfo, isCustom := realm.CustomChannel(forced)
	hasDelim := bytes.Contains(trimmed, []byte("----"))
	if !hasDelim && !isCustom {
		return nil, false
	}
	rows := make([]Row, 0, 64)
	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if strings.Contains(line, "----") {
			parts := strings.Split(line, "----")
			baseURL := strings.TrimSpace(parts[0])
			key := ""
			if len(parts) >= 2 {
				key = strings.TrimSpace(parts[1])
			}
			row := Row{
				"base_url":    baseURL,
				"accessToken": key,
				"source":      "custom-import",
			}
			if forced != "" {
				row["realm"] = forced
			}
			if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
				row["note"] = strings.TrimSpace(parts[2])
			}
			rows = append(rows, row)
			continue
		}
		if isCustom {
			row := Row{
				"base_url":    customInfo.DefaultBaseURL,
				"accessToken": line,
				"realm":       forced,
				"source":      "custom-import",
			}
			rows = append(rows, row)
		}
	}
	return rows, len(rows) > 0
}

func isCustomRow(row Row) bool {
	if r := strings.ToLower(strings.TrimSpace(str(row["realm"]))); realm.IsCustom(r) {
		return true
	}
	if asRow(row[custom.ExtraKey]) != nil {
		return true
	}
	return false
}

func normaliseCustomRow(row Row, forced string) (Row, error) {
	chID := strings.ToLower(strings.TrimSpace(forced))
	if chID == "" {
		chID = strings.ToLower(strings.TrimSpace(str(row["realm"])))
	}
	info, ok := realm.CustomChannel(chID)
	if !ok {
		return nil, fmt.Errorf("未找到自定义渠道 %q，请先创建并选择自定义渠道", chID)
	}
	extra := asRow(row["extra"])
	cfields := asRow(row[custom.ExtraKey])
	if cfields == nil {
		cfields = asRow(extra[custom.ExtraKey])
	}
	key := custom.StripBearer(str(firstStr(
		firstStr(row["accessToken"], row["access_token"]),
		firstStr(row["key"], firstStr(row["apiKey"], row["api_key"])),
	)))
	if key == "" {
		return nil, fmt.Errorf("缺少 API Key")
	}
	rawURL := str(firstStr(
		firstStr(row["base_url"], row["baseUrl"]),
		firstStr(row["url"], firstStr(cfields["base_url"], row["domain"])),
	))
	if rawURL == "" {
		rawURL = info.DefaultBaseURL
	}
	baseURL, err := custom.NormalizeBaseURL(rawURL)
	if err != nil {
		return nil, err
	}
	uid := str(row["uid"])
	if uid == "" {
		uid = custom.UID(chID, baseURL, key)
	}
	nick := str(firstStr(row["nickname"], row["name"]))
	if nick == "" {
		nick = custom.KeyLabel(key)
	}
	source := str(row["source"])
	if source == "" {
		source = "custom-import"
	}
	out := Row{
		"uid":          uid,
		"nickname":     nick,
		"domain":       baseURL,
		"realm":        chID,
		"platform":     "custom",
		"accessToken":  key,
		"refreshToken": "",
		"expiresAt":    int64(0),
		"source":       source,
		"enabled":      true,
		"tasksEnabled": false,
		custom.ExtraKey: map[string]any{
			"base_url": baseURL,
		},
	}
	for _, k := range []string{"note", "weight", "maxInflight", "proxySlot", "proxy", "disabledModels"} {
		if v, exists := row[k]; exists && v != nil && v != "" {
			out[k] = v
		}
	}
	if v, exists := row["max_inflight"]; exists && out["maxInflight"] == nil {
		out["maxInflight"] = v
	}
	return out, nil
}
