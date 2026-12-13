package cookies

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Entry 是带域信息的 Cookie。Domain 为空时表示调用方没有提供域信息，
// 会在按 host 选取时作为最低优先级兜底。
type Entry struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
}

type entriesFile struct {
	Entries []Entry `json:"entries"`
}

// EntriesPath 返回带域信息的小红书 Cookie sidecar 路径。
func EntriesPath(dataDir, site string) string {
	return filepath.Join(dataDir, "cookies", site+".cookies.json")
}

// WriteEntries 写入带域信息的 Cookie sidecar，权限固定 0600。
func WriteEntries(dataDir, site string, entries []Entry) (string, error) {
	path := EntriesPath(dataDir, site)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("创建 Cookie 目录: %w", err)
	}
	data, err := json.Marshal(entriesFile{Entries: entries})
	if err != nil {
		return "", fmt.Errorf("编码 Cookie sidecar: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("写入 Cookie sidecar %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", fmt.Errorf("设置 Cookie sidecar 权限 %s: %w", path, err)
	}
	return path, nil
}

// RemoveEntries 删除 sidecar；文件不存在时不报错。
func RemoveEntries(dataDir, site string) error {
	err := os.Remove(EntriesPath(dataDir, site))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// LoadEntries 读取带域信息的 Cookie sidecar。
func LoadEntries(dataDir, site string) ([]Entry, error) {
	data, err := os.ReadFile(EntriesPath(dataDir, site))
	if err != nil {
		return nil, err
	}
	var file entriesFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	return file.Entries, nil
}

// HeaderForHost 按目标 host 选取 Cookie，生成请求头。
//
// 同名 Cookie 优先使用精确 host-only 域，其次是最长后缀域；域信息为空的
// 条目只作兜底。acw_tc 等按 host 隔离的 Cookie 因此不会串域。
func HeaderForHost(entries []Entry, host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return ""
	}
	type selection struct {
		value string
		score int
	}
	selected := make(map[string]selection)
	order := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			continue
		}
		score := domainMatchScore(host, entry.Domain)
		if score < 0 {
			continue
		}
		current, exists := selected[name]
		if !exists {
			order = append(order, name)
			selected[name] = selection{value: entry.Value, score: score}
			continue
		}
		if score > current.score {
			selected[name] = selection{value: entry.Value, score: score}
		}
	}
	parts := make([]string, 0, len(order))
	for _, name := range order {
		parts = append(parts, name+"="+selected[name].value)
	}
	return strings.Join(parts, "; ")
}

// domainMatchScore 返回 host 与 Cookie 域的匹配优先级；不匹配返回 -1。
// 精确 host-only 域优先于后缀域，后缀越长优先级越高，空域仅作兜底。
func domainMatchScore(host, domain string) int {
	host = strings.ToLower(strings.TrimSpace(host))
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return 0
	}
	if strings.HasPrefix(domain, ".") {
		if host == domain[1:] {
			return len(domain)
		}
		if strings.HasSuffix(host, domain) {
			return len(domain)
		}
		return -1
	}
	if host == domain {
		return len(domain) + 1
	}
	return -1
}

// entriesFromJSON 过滤并转换带域信息的 JSON Cookie 条目。
func entriesFromJSON(entries []jsonEntry, domainSuffixes []string) []Entry {
	out := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Name)
		if name == "" || !domainMatches(entry.Domain, domainSuffixes) {
			continue
		}
		out = append(out, Entry{
			Name:   name,
			Value:  strings.TrimSpace(entry.Value),
			Domain: strings.TrimSpace(entry.Domain),
		})
	}
	return out
}
