// Package sse 是服务端推送的 text/event-stream 帧格式（0097 决定 3、6）。
//
// 经 nginx 与 Cloudflare 时须逐条到达：响应带 X-Accel-Buffering: no 与
// Cache-Control: no-cache，每条消息后立即 Flush；心跳为每 15 秒一行注释。
package sse

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Heartbeat 小于路径上最短的空闲超时（0097 决定 6）。
const Heartbeat = 15 * time.Second

// Stream 是一条已打开的事件流；Send 与 Comment 可并发调用。
type Stream struct {
	mu         sync.Mutex
	w          http.ResponseWriter
	controller *http.ResponseController
}

// Open 写出响应头并立即刷新，使中间代理尽早建立流。
func Open(w http.ResponseWriter, r *http.Request) (*Stream, error) {
	controller := http.NewResponseController(w)
	header := w.Header()
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-cache")
	header.Set("X-Accel-Buffering", "no")
	if r.ProtoMajor == 1 {
		header.Set("Connection", "keep-alive")
	}
	w.WriteHeader(http.StatusOK)
	if err := controller.Flush(); err != nil {
		return nil, err
	}
	return &Stream{w: w, controller: controller}, nil
}

// Event 是一条 SSE 消息；Data 多行时逐行加 data: 前缀。
type Event struct {
	ID    string
	Type  string
	Data  []byte
	Retry time.Duration
}

var errField = errors.New("sse field contains newline")

// Send 写出一条消息并刷新。
func (s *Stream) Send(event Event) error {
	if strings.ContainsAny(event.ID, "\r\n\x00") || strings.ContainsAny(event.Type, "\r\n") {
		return errField
	}
	var buffer bytes.Buffer
	if event.Retry > 0 {
		buffer.WriteString("retry: ")
		buffer.WriteString(itoa(event.Retry.Milliseconds()))
		buffer.WriteByte('\n')
	}
	if event.ID != "" {
		buffer.WriteString("id: ")
		buffer.WriteString(event.ID)
		buffer.WriteByte('\n')
	}
	if event.Type != "" {
		buffer.WriteString("event: ")
		buffer.WriteString(event.Type)
		buffer.WriteByte('\n')
	}
	for line := range bytes.SplitSeq(bytes.ReplaceAll(event.Data, []byte("\r\n"), []byte("\n")), []byte("\n")) {
		buffer.WriteString("data: ")
		buffer.Write(line)
		buffer.WriteByte('\n')
	}
	buffer.WriteByte('\n')
	return s.write(buffer.Bytes())
}

// Comment 写出一行注释，用于心跳。
func (s *Stream) Comment(text string) error {
	text = strings.NewReplacer("\r", " ", "\n", " ").Replace(text)
	return s.write([]byte(": " + text + "\n\n"))
}

func (s *Stream) write(data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.w.Write(data); err != nil {
		return err
	}
	return s.controller.Flush()
}

// LastEventID 读取浏览器续连时带回的游标；EventSource 无法设置请求头的首连
// 可用查询参数 last_event_id 代替。
func LastEventID(r *http.Request) string {
	if value := r.Header.Get("Last-Event-ID"); value != "" {
		return value
	}
	return r.URL.Query().Get("last_event_id")
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for v > 0 {
		i--
		digits[i] = byte('0' + v%10)
		v /= 10
	}
	return string(digits[i:])
}
