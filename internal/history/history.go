// Package history 使用 JSON 记录作品与文件的下载历史。
//
// 历史记录以稳定的站点作品 ID 为键，文件以角色（image:001、video:001 等）
// 关联，避免标题、作者昵称变化导致重复下载。数据存放在
// <data-dir>/history.json，不进入 download/，也不会被 Telegram 当作产物。
// 单进程内串行写入，跨进程按最后写入生效。
package history

import (
	"os"
	"path/filepath"
	"time"
)

// Store 是 history.json 的访问入口。
type Store struct {
	json *jsonBackend
}

// FileRecord 描述一个已下载文件。Path 相对 dataDir，使用 slash 分隔。
type FileRecord struct {
	Role      string    `json:"role"`
	Path      string    `json:"path"`
	Size      int64     `json:"size"`
	UpdatedAt time.Time `json:"updated_at"`
}

// WorkRecord 是一部作品的历史记录。
type WorkRecord struct {
	Key          string `json:"key"`
	Site         string `json:"site"`
	WorkID       string `json:"work_id"`
	AuthorID     string `json:"author_id,omitempty"`
	Author       string `json:"author,omitempty"`
	AuthorHandle string `json:"author_handle,omitempty"`
	Title        string `json:"title,omitempty"`
	CaptionText  string `json:"caption_text,omitempty"`
	URLHash      string `json:"url_hash,omitempty"`

	Files         map[string]FileRecord `json:"files,omitempty"`
	LastStatus    string                `json:"last_status,omitempty"`
	LastError     string                `json:"last_error,omitempty"`
	Attempts      int                   `json:"attempts,omitempty"`
	FirstSeenAt   time.Time             `json:"first_seen_at"`
	LastAttemptAt time.Time             `json:"last_attempt_at"`
	LastSuccessAt time.Time             `json:"last_success_at,omitempty"`
	// Complete 表示该作品已完整处理；批量快路径仅命中完整作品。
	Complete bool `json:"complete,omitempty"`
}

// AuthorHandleCacheVersion 是平台号解析规则的缓存版本；解析逻辑变化时递增，
// 让旧版本缓存的平台号自动失效并重新获取。
const AuthorHandleCacheVersion = 2

// AuthorRecord 记录用户主页批量下载的续传游标与平台号缓存。
type AuthorRecord struct {
	Key                 string    `json:"key"`
	Site                string    `json:"site"`
	AuthorID            string    `json:"author_id"`
	AuthorHandle        string    `json:"author_handle,omitempty"`
	AuthorHandleVersion int       `json:"author_handle_version,omitempty"`
	Cursor              string    `json:"cursor,omitempty"`
	HasMore             bool      `json:"has_more"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Open 返回 dataDir 对应的历史存储；文件在首次写入时创建。
func Open(dataDir string) *Store {
	return &Store{json: &jsonBackend{
		dataDir: dataDir,
		path:    filepath.Join(dataDir, "history.json"),
	}}
}

// WorkKey 生成作品去重键。作品 ID 在平台内全局唯一，作者 ID 存入记录
// 但不参与键，避免作者 ID 缺失/补全时产生两套历史。
func WorkKey(site, _, workID string) string {
	if site == "" || workID == "" {
		return ""
	}
	return site + ":" + workID
}

// AuthorKey 生成用户主页续传记录键。
func AuthorKey(site, authorID string) string {
	if authorID == "" {
		return ""
	}
	return site + ":" + authorID
}

// Get 读取作品记录。
func (s *Store) Get(key string) (WorkRecord, bool, error) {
	return s.json.Get(key)
}

// Update 在一个事务内读取、修改并写回作品记录。
func (s *Store) Update(key string, fn func(*WorkRecord)) error {
	return s.json.Update(key, fn)
}

// ExistingFile 返回角色对应的已下载文件；记录存在且磁盘文件仍在时命中。
// 文件大小只用于记录，不参与命中判断：历史命中即跳过，只有文件缺失才重下。
func (s *Store) ExistingFile(key, role string) (string, bool, error) {
	rec, found, err := s.Get(key)
	if err != nil || !found {
		return "", false, err
	}
	file, ok := rec.Files[role]
	if !ok || file.Path == "" {
		return "", false, nil
	}
	path := file.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.json.dataDir, filepath.FromSlash(path))
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return "", false, nil
	}
	return path, true, nil
}

// ExistingWork 返回完整且文件齐全的作品；Complete=false（曾部分失败）或
// 任一文件缺失时不命中，让调用方走正常下载流程补齐。
func (s *Store) ExistingWork(key string) (WorkRecord, bool, error) {
	rec, found, err := s.Get(key)
	if err != nil || !found {
		return rec, false, err
	}
	if !rec.Complete {
		return rec, false, nil
	}
	for role := range rec.Files {
		_, ok, err := s.ExistingFile(key, role)
		if err != nil {
			return rec, false, err
		}
		if !ok {
			return rec, false, nil
		}
	}
	return rec, true, nil
}

// NewFileRecord 为刚落盘的文件构造记录。
func (s *Store) NewFileRecord(role, path string) (FileRecord, error) {
	info, err := os.Stat(path)
	if err != nil {
		return FileRecord{}, err
	}
	rel, err := filepath.Rel(s.json.dataDir, path)
	if err != nil {
		rel = path
	}
	return FileRecord{
		Role:      role,
		Path:      filepath.ToSlash(rel),
		Size:      info.Size(),
		UpdatedAt: time.Now().UTC(),
	}, nil
}

// GetAuthor 读取用户主页续传记录。
func (s *Store) GetAuthor(key string) (AuthorRecord, bool, error) {
	return s.json.GetAuthor(key)
}

// SaveAuthor 写入用户主页续传记录。
func (s *Store) SaveAuthor(rec AuthorRecord) error {
	return s.json.SaveAuthor(rec)
}

// ListWorks 按 key 顺序列出作品记录，limit <= 0 时默认 50 条。
func (s *Store) ListWorks(limit int) ([]WorkRecord, error) {
	return s.json.ListWorks(limit)
}

// DeleteWork 删除作品记录。
func (s *Store) DeleteWork(key string) error {
	_, err := s.DeleteWorkFound(key)
	return err
}

// DeleteWorkFound 删除作品记录并报告是否存在。
func (s *Store) DeleteWorkFound(key string) (bool, error) {
	return s.json.DeleteWork(key)
}

// DeleteAuthor 删除用户主页续传记录。
func (s *Store) DeleteAuthor(key string) error {
	_, err := s.DeleteAuthorFound(key)
	return err
}

// DeleteAuthorFound 删除用户主页续传记录并报告是否存在。
func (s *Store) DeleteAuthorFound(key string) (bool, error) {
	return s.json.DeleteAuthor(key)
}
