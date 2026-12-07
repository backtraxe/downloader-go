// Package history 使用 bbolt 记录作品与文件的下载历史。
//
// 历史记录以稳定的站点作品 ID 为键，文件以角色（image:001、video:001 等）
// 关联，避免标题、作者昵称变化导致重复下载。默认存放在
// <data-dir>/history.db；文件系统不支持文件锁时改用 history.json 兜底。
// 两者都不进入 download/，也不会被 Telegram 当作产物。
package history

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	worksBucket   = []byte("works")
	authorsBucket = []byte("authors")
	// bbolt 同一进程内多句柄打开同一文件可能互相阻塞，串行化访问。
	dbMu sync.Mutex
)

// Store 是 history.db 的访问入口。文件系统不支持 bbolt 文件锁时，
// 自动改用同目录 history.json。
type Store struct {
	dataDir string
	path    string

	mu      sync.Mutex
	useJSON bool
	json    *jsonBackend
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
	Key      string `json:"key"`
	Site     string `json:"site"`
	WorkID   string `json:"work_id"`
	AuthorID string `json:"author_id,omitempty"`
	Author   string `json:"author,omitempty"`
	Title    string `json:"title,omitempty"`
	URLHash  string `json:"url_hash,omitempty"`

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

// AuthorRecord 记录用户主页批量下载的续传游标。
type AuthorRecord struct {
	Key       string    `json:"key"`
	Site      string    `json:"site"`
	AuthorID  string    `json:"author_id"`
	Cursor    string    `json:"cursor,omitempty"`
	HasMore   bool      `json:"has_more"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Open 返回 dataDir 对应的历史存储；数据库在首次写入时创建。
func Open(dataDir string) *Store {
	s := &Store{
		dataDir: dataDir,
		path:    filepath.Join(dataDir, "history.db"),
	}
	if _, err := os.Stat(s.jsonPath()); err == nil {
		s.useJSON = true
	}
	return s
}

func (s *Store) jsonPath() string {
	return filepath.Join(s.dataDir, "history.json")
}

func (s *Store) jsonBackend() *jsonBackend {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.json == nil {
		s.json = &jsonBackend{dataDir: s.dataDir, path: s.jsonPath()}
	}
	return s.json
}

func (s *Store) useJSONBackend() bool {
	s.mu.Lock()
	if s.useJSON {
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	if _, err := os.Stat(s.jsonPath()); err == nil {
		s.mu.Lock()
		s.useJSON = true
		s.mu.Unlock()
		return true
	}
	return false
}

// withFallback 优先使用 bbolt；遇到 ENOSYS（常见于共享存储不支持 flock）
// 时切换到 JSON 兜底并重试，避免历史功能在 Termux 上整体不可用。
func (s *Store) withFallback(op func(json *jsonBackend) error) error {
	if s.useJSONBackend() {
		return op(s.jsonBackend())
	}
	err := op(nil)
	if !errors.Is(err, syscall.ENOSYS) {
		return err
	}
	backend := s.jsonBackend()
	s.mu.Lock()
	s.useJSON = true
	s.mu.Unlock()
	if ensureErr := backend.Ensure(); ensureErr != nil {
		slog.Warn("创建 JSON 历史兜底文件失败", "path", backend.path, "error", ensureErr)
	}
	slog.Warn("history.db 文件锁不可用，已改用 history.json", "dir", s.dataDir)
	return op(backend)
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
	var rec WorkRecord
	var found bool
	err := s.withFallback(func(j *jsonBackend) error {
		if j != nil {
			var err error
			rec, found, err = j.Get(key)
			return err
		}
		var err error
		rec, found, err = s.getBolt(key)
		return err
	})
	return rec, found, err
}

// getBolt 读取作品记录（bbolt）。
// Get 读取作品记录。
func (s *Store) getBolt(key string) (WorkRecord, bool, error) {
	if key == "" {
		return WorkRecord{}, false, nil
	}
	dbMu.Lock()
	defer dbMu.Unlock()

	if _, err := os.Stat(s.path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return WorkRecord{}, false, nil
		}
		return WorkRecord{}, false, err
	}
	db, err := bolt.Open(s.path, 0o600, &bolt.Options{
		ReadOnly: true,
		Timeout:  2 * time.Second,
	})
	if err != nil {
		return WorkRecord{}, false, err
	}
	defer db.Close()

	var rec WorkRecord
	found := false
	err = db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(worksBucket)
		if bucket == nil {
			return nil
		}
		value := bucket.Get([]byte(key))
		if value == nil {
			return nil
		}
		found = true
		return json.Unmarshal(value, &rec)
	})
	if err != nil {
		return WorkRecord{}, false, err
	}
	if !found {
		return WorkRecord{}, false, nil
	}
	if rec.Key == "" {
		rec.Key = key
	}
	return rec, true, nil
}

// Update 在一个事务内读取、修改并写回作品记录。
func (s *Store) Update(key string, fn func(*WorkRecord)) error {
	return s.withFallback(func(j *jsonBackend) error {
		if j != nil {
			return j.Update(key, fn)
		}
		return s.updateBolt(key, fn)
	})
}

// updateBolt 在 bbolt 事务内更新作品记录。
// Update 在一个事务内读取、修改并写回作品记录。
func (s *Store) updateBolt(key string, fn func(*WorkRecord)) error {
	if key == "" {
		return errors.New("history: empty work key")
	}
	dbMu.Lock()
	defer dbMu.Unlock()

	if err := os.MkdirAll(s.dataDir, 0o700); err != nil {
		return err
	}
	db, err := bolt.Open(s.path, 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return err
	}
	defer db.Close()

	return db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(worksBucket)
		if err != nil {
			return err
		}
		rec := WorkRecord{Key: key, FirstSeenAt: time.Now().UTC()}
		if value := bucket.Get([]byte(key)); value != nil {
			if err := json.Unmarshal(value, &rec); err != nil {
				return err
			}
			if rec.Key == "" {
				rec.Key = key
			}
		}
		if rec.Files == nil {
			rec.Files = make(map[string]FileRecord)
		}
		fn(&rec)
		data, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return bucket.Put([]byte(key), data)
	})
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
		path = filepath.Join(s.dataDir, filepath.FromSlash(path))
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
	rel, err := filepath.Rel(s.dataDir, path)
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
	var rec AuthorRecord
	var found bool
	err := s.withFallback(func(j *jsonBackend) error {
		if j != nil {
			var err error
			rec, found, err = j.GetAuthor(key)
			return err
		}
		var err error
		rec, found, err = s.getAuthorBolt(key)
		return err
	})
	return rec, found, err
}

// getAuthorBolt 读取用户主页续传记录（bbolt）。
func (s *Store) getAuthorBolt(key string) (AuthorRecord, bool, error) {
	if key == "" {
		return AuthorRecord{}, false, nil
	}
	dbMu.Lock()
	defer dbMu.Unlock()

	if _, err := os.Stat(s.path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return AuthorRecord{}, false, nil
		}
		return AuthorRecord{}, false, err
	}
	db, err := bolt.Open(s.path, 0o600, &bolt.Options{ReadOnly: true, Timeout: 2 * time.Second})
	if err != nil {
		return AuthorRecord{}, false, err
	}
	defer db.Close()

	var rec AuthorRecord
	found := false
	err = db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(authorsBucket)
		if bucket == nil {
			return nil
		}
		value := bucket.Get([]byte(key))
		if value == nil {
			return nil
		}
		found = true
		return json.Unmarshal(value, &rec)
	})
	if err != nil {
		return AuthorRecord{}, false, err
	}
	if !found {
		return AuthorRecord{}, false, nil
	}
	if rec.Key == "" {
		rec.Key = key
	}
	return rec, true, nil
}

// SaveAuthor 写入用户主页续传记录。
func (s *Store) SaveAuthor(rec AuthorRecord) error {
	return s.withFallback(func(j *jsonBackend) error {
		if j != nil {
			return j.SaveAuthor(rec)
		}
		return s.saveAuthorBolt(rec)
	})
}

// saveAuthorBolt 写入用户主页续传记录（bbolt）。
func (s *Store) saveAuthorBolt(rec AuthorRecord) error {

	if rec.Key == "" {
		return errors.New("history: empty author key")
	}
	rec.UpdatedAt = time.Now().UTC()
	dbMu.Lock()
	defer dbMu.Unlock()

	if err := os.MkdirAll(s.dataDir, 0o700); err != nil {
		return err
	}
	db, err := bolt.Open(s.path, 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return err
	}
	defer db.Close()

	return db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(authorsBucket)
		if err != nil {
			return err
		}
		data, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return bucket.Put([]byte(rec.Key), data)
	})
}

// ListWorks 按 key 顺序列出作品记录，limit <= 0 时默认 50 条。
func (s *Store) ListWorks(limit int) ([]WorkRecord, error) {
	var records []WorkRecord
	err := s.withFallback(func(j *jsonBackend) error {
		if j != nil {
			var err error
			records, err = j.ListWorks(limit)
			return err
		}
		var err error
		records, err = s.listWorksBolt(limit)
		return err
	})
	return records, err
}

// listWorksBolt 按 key 顺序列出作品记录（bbolt）。
func (s *Store) listWorksBolt(limit int) ([]WorkRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	dbMu.Lock()
	defer dbMu.Unlock()

	if _, err := os.Stat(s.path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	db, err := bolt.Open(s.path, 0o600, &bolt.Options{ReadOnly: true, Timeout: 2 * time.Second})
	if err != nil {
		return nil, err
	}
	defer db.Close()

	var records []WorkRecord
	err = db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(worksBucket)
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(_, value []byte) error {
			if len(records) >= limit {
				return errStopIteration
			}
			var rec WorkRecord
			if err := json.Unmarshal(value, &rec); err != nil {
				return err
			}
			records = append(records, rec)
			return nil
		})
	})
	if err != nil && !errors.Is(err, errStopIteration) {
		return nil, err
	}
	return records, nil
}

var errStopIteration = errors.New("history: stop iteration")

// DeleteWork 删除作品记录。
func (s *Store) DeleteWork(key string) error {
	_, err := s.DeleteWorkFound(key)
	return err
}

// DeleteWorkFound 删除作品记录并报告是否存在。
func (s *Store) DeleteWorkFound(key string) (bool, error) {
	found := false
	err := s.withFallback(func(j *jsonBackend) error {
		if j != nil {
			var err error
			found, err = j.DeleteWork(key)
			return err
		}
		var err error
		found, err = s.deleteBolt(worksBucket, key)
		return err
	})
	return found, err
}

// DeleteAuthor 删除用户主页续传记录。
func (s *Store) DeleteAuthor(key string) error {
	_, err := s.DeleteAuthorFound(key)
	return err
}

// DeleteAuthorFound 删除用户主页续传记录并报告是否存在。
func (s *Store) DeleteAuthorFound(key string) (bool, error) {
	found := false
	err := s.withFallback(func(j *jsonBackend) error {
		if j != nil {
			var err error
			found, err = j.DeleteAuthor(key)
			return err
		}
		var err error
		found, err = s.deleteBolt(authorsBucket, key)
		return err
	})
	return found, err
}

func (s *Store) deleteBolt(bucketName []byte, key string) (bool, error) {
	if key == "" {
		return false, errors.New("history: empty key")
	}
	dbMu.Lock()
	defer dbMu.Unlock()

	if _, err := os.Stat(s.path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	db, err := bolt.Open(s.path, 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return false, err
	}
	defer db.Close()

	found := false
	err = db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(bucketName)
		if bucket == nil || bucket.Get([]byte(key)) == nil {
			return nil
		}
		found = true
		return bucket.Delete([]byte(key))
	})
	return found, err
}
