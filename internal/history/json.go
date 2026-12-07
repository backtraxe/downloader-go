package history

import (
	"encoding/json"
	"errors"
	"os"
	"sort"
	"sync"
	"time"
)

// jsonState 是 history.json 的顶层结构。
type jsonState struct {
	Works   map[string]WorkRecord   `json:"works,omitempty"`
	Authors map[string]AuthorRecord `json:"authors,omitempty"`
}

// jsonBackend 在文件系统不支持 bbolt flock 时提供历史存储。
//
// 典型场景是 Termux 共享存储/FUSE：flock 返回 ENOSYS。这里用整文件
// JSON + 原子替换规避文件锁；进程内串行化，跨进程按最后写入生效。
type jsonBackend struct {
	dataDir string
	path    string
}

var jsonMu sync.Mutex

func (j *jsonBackend) load() (jsonState, error) {
	state := jsonState{
		Works:   make(map[string]WorkRecord),
		Authors: make(map[string]AuthorRecord),
	}
	data, err := os.ReadFile(j.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return state, nil
		}
		return state, err
	}
	if len(data) == 0 {
		return state, nil
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return jsonState{}, err
	}
	if state.Works == nil {
		state.Works = make(map[string]WorkRecord)
	}
	if state.Authors == nil {
		state.Authors = make(map[string]AuthorRecord)
	}
	return state, nil
}

func (j *jsonBackend) save(state jsonState) error {
	if err := os.MkdirAll(j.dataDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(j.dataDir, ".history-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, j.path)
}

// Ensure 创建空 history.json，作为该数据目录已启用 JSON 兜底的标记。
func (j *jsonBackend) Ensure() error {
	jsonMu.Lock()
	defer jsonMu.Unlock()
	if _, err := os.Stat(j.path); err == nil {
		return nil
	}
	return j.save(jsonState{
		Works:   make(map[string]WorkRecord),
		Authors: make(map[string]AuthorRecord),
	})
}

func (j *jsonBackend) Get(key string) (WorkRecord, bool, error) {
	if key == "" {
		return WorkRecord{}, false, nil
	}
	jsonMu.Lock()
	defer jsonMu.Unlock()
	state, err := j.load()
	if err != nil {
		return WorkRecord{}, false, err
	}
	rec, ok := state.Works[key]
	if !ok {
		return WorkRecord{}, false, nil
	}
	if rec.Key == "" {
		rec.Key = key
	}
	return rec, true, nil
}

func (j *jsonBackend) Update(key string, fn func(*WorkRecord)) error {
	if key == "" {
		return errors.New("history: empty work key")
	}
	jsonMu.Lock()
	defer jsonMu.Unlock()
	state, err := j.load()
	if err != nil {
		return err
	}
	rec, ok := state.Works[key]
	if !ok {
		rec = WorkRecord{Key: key, FirstSeenAt: time.Now().UTC()}
	}
	if rec.Key == "" {
		rec.Key = key
	}
	if rec.Files == nil {
		rec.Files = make(map[string]FileRecord)
	}
	fn(&rec)
	state.Works[key] = rec
	return j.save(state)
}

func (j *jsonBackend) GetAuthor(key string) (AuthorRecord, bool, error) {
	if key == "" {
		return AuthorRecord{}, false, nil
	}
	jsonMu.Lock()
	defer jsonMu.Unlock()
	state, err := j.load()
	if err != nil {
		return AuthorRecord{}, false, err
	}
	rec, ok := state.Authors[key]
	if !ok {
		return AuthorRecord{}, false, nil
	}
	if rec.Key == "" {
		rec.Key = key
	}
	return rec, true, nil
}

func (j *jsonBackend) SaveAuthor(rec AuthorRecord) error {
	if rec.Key == "" {
		return errors.New("history: empty author key")
	}
	rec.UpdatedAt = time.Now().UTC()
	jsonMu.Lock()
	defer jsonMu.Unlock()
	state, err := j.load()
	if err != nil {
		return err
	}
	state.Authors[rec.Key] = rec
	return j.save(state)
}

func (j *jsonBackend) ListWorks(limit int) ([]WorkRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	jsonMu.Lock()
	defer jsonMu.Unlock()
	state, err := j.load()
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(state.Works))
	for key := range state.Works {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > limit {
		keys = keys[:limit]
	}
	records := make([]WorkRecord, 0, len(keys))
	for _, key := range keys {
		rec := state.Works[key]
		if rec.Key == "" {
			rec.Key = key
		}
		records = append(records, rec)
	}
	return records, nil
}

func (j *jsonBackend) DeleteWork(key string) (bool, error) {
	return j.delete(key, false)
}

func (j *jsonBackend) DeleteAuthor(key string) (bool, error) {
	return j.delete(key, true)
}

func (j *jsonBackend) delete(key string, author bool) (bool, error) {
	if key == "" {
		return false, errors.New("history: empty key")
	}
	jsonMu.Lock()
	defer jsonMu.Unlock()
	state, err := j.load()
	if err != nil {
		return false, err
	}
	found := false
	if author {
		if _, ok := state.Authors[key]; ok {
			delete(state.Authors, key)
			found = true
		}
	} else {
		if _, ok := state.Works[key]; ok {
			delete(state.Works, key)
			found = true
		}
	}
	if !found {
		return false, nil
	}
	return true, j.save(state)
}
