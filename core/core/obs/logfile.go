package obs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DailyLog 按UTC日期写JSONL，保存期分别为Info30天、Warn90天、Error180天。
// secrets 由宿主从已加载的凭据提供，原始值只驻留内存。
type DailyLog struct {
	mu        sync.Mutex
	dir       string
	secrets   [][]byte
	file      *os.File
	day       string
	retention [3]time.Duration
}

// OpenLog 创建日志目录；入口加载配置后再Prune，避免按默认期限误删日志。
func OpenLog(dir string, secrets []string) (*DailyLog, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	l := &DailyLog{dir: dir, retention: [3]time.Duration{30 * 24 * time.Hour, 90 * 24 * time.Hour, 180 * 24 * time.Hour}}
	for _, secret := range secrets {
		if secret != "" {
			b, _ := json.Marshal(secret)
			l.secrets = append(l.secrets, b[1:len(b)-1])
		}
	}
	return l, nil
}

// SetRetention 发布已经通过配置边界校验的保留期；下次日轮转使用新值。
func (l *DailyLog) SetRetention(info, warn, failure time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.retention = [3]time.Duration{info, warn, failure}
}

// Logger 使用标准slog JSON格式；敏感字段名在写出前替换。
func (l *DailyLog) Logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(l, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		switch strings.ToLower(a.Key) {
		case "authorization", "api_key", "token", "password", "secret", "credentials":
			a.Value = slog.StringValue("[redacted]")
		}
		return a
	}}))
}

// Write 只接受逐行JSON日志；已知秘密在完整编码后的行中替换。
func (l *DailyLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(b)
	for _, secret := range l.secrets {
		b = bytes.ReplaceAll(b, secret, []byte("[redacted]"))
	}
	day := time.Now().UTC().Format("2006-01-02")
	if l.file == nil || l.day != day {
		if l.file != nil {
			if err := l.file.Close(); err != nil {
				return 0, err
			}
			l.file = nil
		}
		if err := l.prune(time.Now().UTC()); err != nil {
			return 0, err
		}
		f, err := os.OpenFile(filepath.Join(l.dir, day+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return 0, err
		}
		l.file = f
		l.day = day
	}
	_, err := l.file.Write(b)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// Close 关闭当前日志文件。
func (l *DailyLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// Prune 在同一日志文件内按级别分别保留；坏行明确报错，避免静默丢失证据。
func (l *DailyLog) Prune(now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.prune(now)
}

func (l *DailyLog) prune(now time.Time) error {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		day, err := time.Parse("2006-01-02", strings.TrimSuffix(entry.Name(), ".jsonl"))
		if err != nil {
			continue
		}
		earliest := l.retention[0]
		for _, period := range l.retention[1:] {
			if period < earliest {
				earliest = period
			}
		}
		if !day.Before(now.UTC().Add(-earliest)) {
			continue
		}
		path := filepath.Join(l.dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var kept bytes.Buffer
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			var record struct {
				Time  time.Time `json:"time"`
				Level string    `json:"level"`
			}
			if err := json.Unmarshal(line, &record); err != nil {
				return fmt.Errorf("invalid log record in %s: %w", entry.Name(), err)
			}
			if record.Time.IsZero() {
				return fmt.Errorf("log record in %s lacks time", entry.Name())
			}
			period := l.retention[0]
			switch record.Level {
			case "WARN":
				period = l.retention[1]
			case "ERROR":
				period = l.retention[2]
			case "INFO", "DEBUG":
			default:
				return fmt.Errorf("unknown log level in %s", entry.Name())
			}
			if !record.Time.Before(now.Add(-period)) {
				kept.Write(line)
				kept.WriteByte('\n')
			}
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		if kept.Len() == len(data) {
			continue
		}
		if kept.Len() == 0 {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		f, err := os.CreateTemp(l.dir, ".retention-*")
		if err != nil {
			return err
		}
		tmp := f.Name()
		_, writeErr := f.Write(kept.Bytes())
		closeErr := f.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			removeErr := os.Remove(tmp)
			return errors.Join(err, removeErr)
		}
		if err := os.Rename(tmp, path); err != nil {
			return errors.Join(err, os.Remove(tmp))
		}
	}
	return nil
}
