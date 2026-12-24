// Package session 提供轻量会话持久化：事件流 JSONL 与上下文状态快照。
package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Store 把会话事件与上下文快照保存到本地目录。
type Store struct {
	dir string
	mu  sync.Mutex
}

// Open 打开或创建会话存储目录。
func Open(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("session 目录不能为空")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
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
	f, err := os.OpenFile(s.eventPath(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data)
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
