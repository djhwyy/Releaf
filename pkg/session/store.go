// Package session 提供轻量会话持久化：事件流 JSONL 与上下文状态快照。
package session

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gofrs/flock"
)

// Store 把会话事件与上下文快照保存到本地目录。
type Store struct {
	dir        string
	mu         sync.Mutex
	eventFiles map[string]*os.File
}

// Open 打开或创建会话存储目录。
func Open(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("session 目录不能为空")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir, eventFiles: make(map[string]*os.File)}, nil
}

// Close 关闭已缓存的事件流文件句柄。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for id, f := range s.eventFiles {
		if err := f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(s.eventFiles, id)
	}
	return firstErr
}

// ValidateID ensures an ID names a single workspace and store entry.
func ValidateID(id string) error {
	if id == "" || id == "." || strings.TrimSpace(id) != id || strings.ContainsAny(id, "/\\\x00\r\n") || strings.Contains(id, "..") || !filepath.IsLocal(id) {
		return fmt.Errorf("非法 session id: %q", id)
	}
	return nil
}

func (s *Store) eventPath(id string) string { return filepath.Join(s.dir, id+".jsonl") }
func (s *Store) statePath(id string) string { return filepath.Join(s.dir, id+".state.json") }

// BlobDir 返回会话用于存放超大快照正文的外置 blob 目录路径。
func (s *Store) BlobDir(id string) (string, error) {
	if err := ValidateID(id); err != nil {
		return "", err
	}
	return filepath.Join(s.dir, id+".blobs"), nil
}

// TryAcquire 持有同一存储目录、同一 ID 的独占锁，直到 Close 或进程退出。
// 锁文件不删除，以免并发打开旧文件和新文件时出现两把不同的锁。
func (s *Store) TryAcquire(id string) (io.Closer, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(s.dir, id+".lock"), flock.SetPermissions(0o600))
	ok, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("获取会话 %q 的锁失败：%w", id, err)
	}
	if !ok {
		return nil, fmt.Errorf("会话 %q 正在使用中；请等待原任务退出，或指定其他 -session", id)
	}
	return lock, nil
}

// AppendEvent 追加一条 JSON 事件到会话轨迹文件。
func (s *Store) AppendEvent(id string, event any) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.eventFiles[id]
	if f == nil {
		f, err = os.OpenFile(s.eventPath(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		if s.eventFiles == nil {
			s.eventFiles = make(map[string]*os.File)
		}
		s.eventFiles[id] = f
	}
	_, err = f.Write(data)
	if err != nil {
		_ = f.Close()
		delete(s.eventFiles, id)
	}
	return err
}

// SaveState 原子写入上下文状态快照。
func (s *Store) SaveState(id string, data []byte) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp := s.statePath(id) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.statePath(id))
}

// LoadState 读取上下文状态快照；不存在时返回 ok=false。
func (s *Store) LoadState(id string) (data []byte, ok bool, err error) {
	if err := ValidateID(id); err != nil {
		return nil, false, err
	}
	data, err = os.ReadFile(s.statePath(id))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}
