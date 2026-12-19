// Package stream 定义与协议无关的变更通知流（0097 决定 3）。
//
// 语义层只产出 Event；帧格式层负责翻译：浏览器得到 SSE，节点得到 WS。
// 通知只说明“什么变了”，不携带资源内容；消费方据此重新读取。
package stream

// Event 是一条变更通知。Cursor 不透明，只用于续连。
type Event struct {
	Cursor          string `json:"cursor"`
	Type            string `json:"type"`
	Node            string `json:"node,omitempty"`
	Resource        string `json:"resource,omitempty"`
	ResourceVersion string `json:"resource_version,omitempty"`
	Op              string `json:"op,omitempty"`
}

// Reset 通知消费方游标已失效，须重新读取摘要后再继续订阅。
const Reset = "stream.reset"

// Ready 是订阅建立后的第一条通知，Cursor 为当前位置。
const Ready = "stream.ready"
