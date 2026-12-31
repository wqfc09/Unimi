package artifact

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	jpegcodec "image/jpeg"
	"sync"
	"time"
)

const (
	maxImage = 2 << 20
	maxBytes = 32 << 20
	maxItems = 256
	ttl      = 5 * time.Minute
)

type entry struct {
	data []byte
	life context.Context
}

type Store struct {
	mu    sync.Mutex
	items map[string]entry
	size  int
}

func New() *Store {
	return &Store{items: make(map[string]entry)}
}

// Put 按本次授权的生命周期保存截图。调用方暂停绑定时取消授权。
func (s *Store) Put(lifetime context.Context, jpeg []byte) (string, error) {
	if len(jpeg) > maxImage {
		return "", errors.New("screenshot exceeds 2 MiB")
	}
	if _, err := jpegcodec.DecodeConfig(bytes.NewReader(jpeg)); err != nil {
		return "", errors.New("invalid JPEG screenshot")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := lifetime.Err(); err != nil {
		return "", err
	}
	// 撤销回调可能还在等待锁，满载时先归还已失效的配额。
	if len(s.items) >= maxItems || s.size+len(jpeg) > maxBytes {
		for key, item := range s.items {
			if item.life.Err() != nil {
				s.remove(key)
			}
		}
		if len(s.items) >= maxItems || s.size+len(jpeg) > maxBytes {
			return "", errors.New("screenshot store full")
		}
	}
	token := rand.Text()
	life, cancel := context.WithTimeout(lifetime, ttl)
	s.items[token] = entry{data: bytes.Clone(jpeg), life: life}
	s.size += len(jpeg)
	context.AfterFunc(life, func() {
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.remove(token)
	})
	return token, nil
}

func (s *Store) remove(token string) {
	s.size -= len(s.items[token].data)
	delete(s.items, token)
}

type Reader struct {
	data *bytes.Reader
	life context.Context
}

func (r *Reader) Len() int { return r.data.Len() }

// 每块读取前检查授权，避免一次复制整张截图。
func (r *Reader) Read(p []byte) (int, error) {
	if err := r.life.Err(); err != nil {
		return 0, err
	}
	return r.data.Read(p[:min(len(p), 32<<10)])
}

// Open 在清理回调尚未执行时也拒绝已撤销的链接。
func (s *Store) Open(token string) (*Reader, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[token]
	if !ok || item.life.Err() != nil {
		return nil, false
	}
	return &Reader{data: bytes.NewReader(item.data), life: item.life}, true
}
