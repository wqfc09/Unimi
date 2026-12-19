package sse

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStreamWritesProxySafeHeadersAndEvents(t *testing.T) {
	recorder := httptest.NewRecorder()
	stream, err := Open(recorder, httptest.NewRequest(http.MethodGet, "/api/events", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(Event{ID: "7", Type: "work.state.changed", Data: []byte("{\"a\":1}\n{\"b\":2}")}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Comment("ping\nx"); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(Event{ID: "bad\nid"}); err == nil {
		t.Fatal("newline id accepted")
	}
	header := recorder.Header()
	if header.Get("Content-Type") != "text/event-stream; charset=utf-8" || header.Get("X-Accel-Buffering") != "no" || header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("headers = %v", header)
	}
	want := "id: 7\nevent: work.state.changed\ndata: {\"a\":1}\ndata: {\"b\":2}\n\n: ping x\n\n"
	if recorder.Body.String() != want {
		t.Fatalf("body = %q", recorder.Body.String())
	}
}

func TestLastEventIDPrefersHeader(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/api/events?last_event_id=3", nil)
	if LastEventID(request) != "3" {
		t.Fatal("query fallback ignored")
	}
	request.Header.Set("Last-Event-ID", "9")
	if LastEventID(request) != "9" {
		t.Fatal("header ignored")
	}
}
